// Package im 私信收发服务测试
//
// ==================== 测试说明 ====================
// 本文件验证私信业务编排层的核心语义, 使用内存版假存储, 不需要任何外部依赖。
//
// 测试覆盖内容：
// 1. 落库成功才回 Server ACK, 落库失败绝不回
// 2. 同一 clientMsgId 重发的幂等性(msgId 不变、不重复推送)
// 3. seq 按用户维度独立分配, 收发双方各有自己的 seq 空间
// 4. 入参校验(发给自己、缺幂等键、内容超长)
// 5. 推送失败不影响发送成功, 消息仍可被 sync 补回
// 6. sync 的分页与水位语义(空结果时水位不倒退)
// 7. Delivery ACK 的幂等性
// 8. 已读位点与未读数, 以及已读回执在两个 seq 空间之间的换算
// 9. 撤回: 原消息只改状态, 并发出带新 seq 的撤回通知
// 10. 只有真正推出去的消息才累加推送次数
//
// 运行测试：go test -v ./internal/im/
// ==================================================
package im

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"testing"

	"im-demo/internal/model"
)

// newTestService 组装一套内存版服务, 返回服务与它背后的假存储、假推送器。
func newTestService(t *testing.T) (*Service, *fakeStore, *fakePusher) {
	t.Helper()

	st := newFakeStore()
	pusher := newFakePusher()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	svc, err := NewService(st, st, st, pusher, &fakeIDs{}, Options{
		MaxContentLen:   10,
		SyncPageSize:    2,
		HistoryPageSize: 10,
	}, logger)
	if err != nil {
		t.Fatalf("创建服务失败: %v", err)
	}
	return svc, st, pusher
}

// send 是发送消息的测试辅助方法, 失败直接终止用例。
func send(t *testing.T, svc *Service, from, to int64, clientMsgID, content string) *SendResult {
	t.Helper()
	res, err := svc.Send(context.Background(), SendRequest{
		SenderID: from, ReceiverID: to, ClientMsgID: clientMsgID, Content: content,
	})
	if err != nil {
		t.Fatalf("发送失败: %v", err)
	}
	return res
}

// TestSendReturnsAckOnlyAfterPersist 测试 Server ACK 与持久化的先后关系
//
// 【功能点】验证「持久化成功才回 Server ACK」这条底线
// 【测试流程】
// 1. 正常发送, 确认返回了 msgId 与双方 seq
// 2. 注入落库失败, 确认返回错误而不是一个假的 ACK
func TestSendReturnsAckOnlyAfterPersist(t *testing.T) {
	svc, st, _ := newTestService(t)

	// 步骤 1
	res := send(t, svc, 1, 2, "c-1", "hi")
	if res.MsgID == 0 || res.SenderSeq == 0 || res.ReceiverSeq == 0 {
		t.Fatalf("Server ACK 内容不完整: %+v", res)
	}

	// 步骤 2: 落库失败时绝不能回 ACK, 否则发送方看到对勾而消息其实不存在
	st.saveErr = errors.New("数据库炸了")
	if _, err := svc.Send(context.Background(), SendRequest{
		SenderID: 1, ReceiverID: 2, ClientMsgID: "c-2", Content: "hi",
	}); err == nil {
		t.Fatal("落库失败时不应该返回成功")
	}
}

// TestSendIdempotentOnResend 测试超时重发的幂等
//
// 【功能点】验证同一 clientMsgId 重发不会产生第二条消息, 且返回首次的 msgId
// 【测试流程】
// 1. 发送一条消息, 记下 msgId 与 seq
// 2. 让接收方在线, 用同一个 clientMsgId 再发两次
// 3. 断言 msgId 与 seq 都没变, duplicated 为 true
// 4. 断言重发没有触发新的推送, 对方不会被同一条消息刷屏
func TestSendIdempotentOnResend(t *testing.T) {
	svc, _, pusher := newTestService(t)
	pusher.setOnline(2, true)

	// 步骤 1
	first := send(t, svc, 1, 2, "c-1", "在吗")
	if first.Duplicated {
		t.Fatal("首次发送不应被判为重复")
	}
	pushedAfterFirst := len(pusher.received(2))

	// 步骤 2 & 3
	for i := 0; i < 2; i++ {
		again := send(t, svc, 1, 2, "c-1", "在吗")
		if !again.Duplicated {
			t.Fatal("重发应当命中幂等")
		}
		if again.MsgID != first.MsgID {
			t.Fatalf("重发的 msgId 应与首次一致, 首次 %d 本次 %d", first.MsgID, again.MsgID)
		}
		if again.ReceiverSeq != first.ReceiverSeq {
			t.Fatalf("重发的 receiverSeq 应与首次一致, 首次 %d 本次 %d", first.ReceiverSeq, again.ReceiverSeq)
		}
	}

	// 步骤 4
	if got := len(pusher.received(2)); got != pushedAfterFirst {
		t.Fatalf("重发不应产生新推送, 首次后 %d 条, 现在 %d 条", pushedAfterFirst, got)
	}
}

// TestSeqIsPerUser 测试 seq 的用户维度语义
//
// 【功能点】验证同一条消息在收发双方收件箱里的 seq 互相独立
// 【测试流程】
// 1. 用户 2 先收到用户 3 的两条消息, 把自己的 seq 推到 2
// 2. 用户 1 再给用户 2 发一条
// 3. 断言这条消息在 1 那里是 seq=1, 在 2 那里是 seq=3
func TestSeqIsPerUser(t *testing.T) {
	svc, _, _ := newTestService(t)

	// 步骤 1
	send(t, svc, 3, 2, "c-a", "a")
	send(t, svc, 3, 2, "c-b", "b")

	// 步骤 2
	res := send(t, svc, 1, 2, "c-1", "hi")

	// 步骤 3: seq 是「这条消息在某个人收件箱中的位置」, 不是消息的全局编号。
	// 两个人的 seq 空间完全独立, 这也是已读回执必须做换算的原因。
	if res.SenderSeq != 1 {
		t.Fatalf("发送方 1 是第一次参与会话, senderSeq 应为 1, 实际 %d", res.SenderSeq)
	}
	if res.ReceiverSeq != 3 {
		t.Fatalf("接收方 2 已有 2 条, receiverSeq 应为 3, 实际 %d", res.ReceiverSeq)
	}
}

// TestSendValidation 测试发送入参校验
//
// 【功能点】验证非法入参被挡在落库之前, 且错误类型可区分
// 【测试流程】
// 1. 给自己发消息, 期望 ErrSendToSelf
// 2. 不带 clientMsgId, 期望 ErrInvalidArgument
// 3. 内容超长, 期望 ErrContentTooLong
// 4. 内容为空, 期望 ErrInvalidArgument
func TestSendValidation(t *testing.T) {
	svc, _, _ := newTestService(t)

	cases := []struct {
		name string
		req  SendRequest
		want error
	}{
		{"给自己发", SendRequest{SenderID: 1, ReceiverID: 1, ClientMsgID: "c", Content: "x"}, ErrSendToSelf},
		{"缺幂等键", SendRequest{SenderID: 1, ReceiverID: 2, Content: "x"}, ErrInvalidArgument},
		{"内容超长", SendRequest{SenderID: 1, ReceiverID: 2, ClientMsgID: "c", Content: strings.Repeat("字", 11)}, ErrContentTooLong},
		{"内容为空", SendRequest{SenderID: 1, ReceiverID: 2, ClientMsgID: "c"}, ErrInvalidArgument},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := svc.Send(context.Background(), tc.req)
			if !errors.Is(err, tc.want) {
				t.Fatalf("期望错误 %v, 实际 %v", tc.want, err)
			}
		})
	}
}

// TestPushFailureDoesNotFailSend 测试推送失败时的降级
//
// 【功能点】验证推送挂掉不影响发送成功, 消息仍然能被 sync 拉到
// 【测试流程】
// 1. 让推送器直接报错
// 2. 发送一条消息, 断言仍然返回 Server ACK
// 3. 接收方 sync, 断言消息一条不少
func TestPushFailureDoesNotFailSend(t *testing.T) {
	svc, _, pusher := newTestService(t)

	// 步骤 1: 推送是加速手段, 它挂了不该让发送失败
	pusher.err = errors.New("网关全挂了")

	// 步骤 2
	res := send(t, svc, 1, 2, "c-1", "hi")
	if res.MsgID == 0 {
		t.Fatal("推送失败不应影响发送成功")
	}
	if res.Push.Delivered() {
		t.Fatal("推送已报错, 不应认为送达")
	}

	// 步骤 3
	got, err := svc.Sync(context.Background(), 2, 0, 10)
	if err != nil {
		t.Fatalf("同步失败: %v", err)
	}
	if len(got.Items) != 1 {
		t.Fatalf("推送失败的消息应当能被 sync 补回, 实际拉到 %d 条", len(got.Items))
	}
}

// TestSyncPagingAndCursor 测试增量同步的分页与水位
//
// 【功能点】验证 hasMore 分页, 以及空结果时水位不倒退
// 【测试流程】
// 1. 发 5 条消息给同一个人
// 2. 用 limit=2 反复拉取, 断言每页有序、无重复、无遗漏
// 3. 拉完之后再拉一次, 断言返回空且 nextSeq 保持不变
func TestSyncPagingAndCursor(t *testing.T) {
	svc, _, _ := newTestService(t)
	for i := 0; i < 5; i++ {
		send(t, svc, 1, 2, "c-"+string(rune('a'+i)), "m")
	}

	// 步骤 2
	var cursor int64
	var seen []int64
	for {
		page, err := svc.Sync(context.Background(), 2, cursor, 2)
		if err != nil {
			t.Fatalf("同步失败: %v", err)
		}
		for _, it := range page.Items {
			seen = append(seen, it.Seq)
		}
		cursor = page.NextSeq
		if !page.HasMore {
			break
		}
	}
	if len(seen) != 5 {
		t.Fatalf("应当拉到 5 条, 实际 %d 条: %v", len(seen), seen)
	}
	for i := 1; i < len(seen); i++ {
		if seen[i] <= seen[i-1] {
			t.Fatalf("seq 必须严格递增, 实际 %v", seen)
		}
	}

	// 步骤 3: 没有新消息时水位必须原地不动, 否则客户端覆盖本地值就会跳过消息
	empty, err := svc.Sync(context.Background(), 2, cursor, 2)
	if err != nil {
		t.Fatalf("同步失败: %v", err)
	}
	if len(empty.Items) != 0 || empty.NextSeq != cursor {
		t.Fatalf("空结果时 nextSeq 应保持 %d, 实际 %d", cursor, empty.NextSeq)
	}
}

// TestAckDeliveryIsIdempotent 测试 Delivery ACK 的幂等
//
// 【功能点】验证重复 ACK 不会重复计数, 因为推送与 sync 必然重叠
// 【测试流程】
// 1. 发一条消息
// 2. 第一次 ACK, 断言推进了 1 条
// 3. 用同样的 seq 再 ACK 一次, 断言推进 0 条
func TestAckDeliveryIsIdempotent(t *testing.T) {
	svc, _, _ := newTestService(t)
	res := send(t, svc, 1, 2, "c-1", "hi")

	// 步骤 2
	n, err := svc.AckDelivery(context.Background(), 2, []int64{res.ReceiverSeq})
	if err != nil {
		t.Fatalf("ACK 失败: %v", err)
	}
	if n != 1 {
		t.Fatalf("首次 ACK 应推进 1 条, 实际 %d", n)
	}

	// 步骤 3: 重复 ACK 是常态而不是异常
	n, err = svc.AckDelivery(context.Background(), 2, []int64{res.ReceiverSeq})
	if err != nil {
		t.Fatalf("ACK 失败: %v", err)
	}
	if n != 0 {
		t.Fatalf("重复 ACK 应推进 0 条, 实际 %d", n)
	}
}

// TestReadSeqAndUnread 测试已读位点、未读数与已读回执
//
// 【功能点】验证未读数是算出来的, 以及已读回执在两个 seq 空间之间的换算
// 【测试流程】
// 1. 用户 3 先给用户 2 发一条, 把 2 的 seq 抬高, 制造两边 seq 不一致
// 2. 用户 1 给用户 2 连发两条
// 3. 断言用户 2 在该会话的未读数为 2
// 4. 用户 2 上报读完, 断言未读归零
// 5. 断言用户 1 那边看到的 peerReadSeq 是**用户 1 自己 seq 空间**里的值
func TestReadSeqAndUnread(t *testing.T) {
	svc, _, _ := newTestService(t)
	ctx := context.Background()
	conv := model.ConversationID(1, 2)

	// 步骤 1: 让用户 2 的 seq 领先, 这样两人的 seq 空间必然对不上
	send(t, svc, 3, 2, "c-x", "x")

	// 步骤 2
	send(t, svc, 1, 2, "c-1", "a")
	second := send(t, svc, 1, 2, "c-2", "b")

	// 步骤 3
	got, err := svc.ListConversations(ctx, 2, 10)
	if err != nil {
		t.Fatalf("拉会话失败: %v", err)
	}
	var unread int64 = -1
	for _, c := range got {
		if c.ConversationID == conv {
			unread = c.Unread
		}
	}
	// 用户 2 的 lastSeq 是 3、readSeq 是 0, 相减会得到 3;
	// 但本会话真正未读的只有 2 条, 中间那条是用户 3 发来的。
	// 这正是未读数必须现数而不能相减的原因。
	if unread != 2 {
		t.Fatalf("未读数应为 2, 实际 %d", unread)
	}

	// 步骤 4
	after, err := svc.AckRead(ctx, 2, conv, second.ReceiverSeq)
	if err != nil {
		t.Fatalf("上报已读失败: %v", err)
	}
	if after.Unread != 0 {
		t.Fatalf("读完之后未读数应为 0, 实际 %d", after.Unread)
	}

	// 步骤 5: 对方拿到的必须是换算后的值 —— 直接把我的 readSeq 抄过去毫无意义
	senderConv, err := svc.conversations.GetConversation(ctx, 1, conv)
	if err != nil {
		t.Fatalf("拉发送方会话失败: %v", err)
	}
	if senderConv.PeerReadSeq != second.SenderSeq {
		t.Fatalf("已读回执应换算成发送方自己的 seq %d, 实际 %d", second.SenderSeq, senderConv.PeerReadSeq)
	}
	if second.ReceiverSeq == second.SenderSeq {
		t.Fatal("本用例需要两边 seq 不同才有意义, 请检查前置数据")
	}
}

// TestRecallKeepsOriginalAndNotifies 测试撤回
//
// 【功能点】验证撤回只改状态不删除, 并发出一条带新 seq 的撤回通知
// 【测试流程】
// 1. 发一条消息
// 2. 发送者撤回它
// 3. 断言原消息仍在, 状态为已撤回
// 4. 断言接收方能通过 sync 拿到撤回通知, 且它的 seq 比原消息更大
func TestRecallKeepsOriginalAndNotifies(t *testing.T) {
	svc, st, _ := newTestService(t)
	ctx := context.Background()

	// 步骤 1 & 2
	sent := send(t, svc, 1, 2, "c-1", "说错话了")
	res, err := svc.Recall(ctx, 1, sent.MsgID)
	if err != nil {
		t.Fatalf("撤回失败: %v", err)
	}

	// 步骤 3: 物理删除的话, 已经离线的客户端永远不知道这条被撤回了
	original, err := st.GetMessage(ctx, sent.MsgID)
	if err != nil {
		t.Fatalf("原消息不应被删除: %v", err)
	}
	if !original.Recalled() {
		t.Fatal("原消息应被标记为已撤回")
	}

	// 步骤 4: 撤回通知靠新 seq 顺着增量通道到达每一端
	page, err := svc.Sync(ctx, 2, sent.ReceiverSeq, 10)
	if err != nil {
		t.Fatalf("同步失败: %v", err)
	}
	if len(page.Items) != 1 {
		t.Fatalf("应当只拉到撤回通知这一条, 实际 %d 条", len(page.Items))
	}
	notice := page.Items[0]
	if notice.Message.MsgID != res.NoticeMsgID || notice.Message.MsgType != model.MsgTypeRecall {
		t.Fatalf("拉到的应当是撤回通知, 实际 %+v", notice.Message)
	}
}

// TestOnlyRealPushCountsAsPushed 测试推送次数的累加时机
//
// 【功能点】验证对方离线时不累加推送次数, 避免离线用户的重推额度被空转耗光
// 【测试流程】
// 1. 接收方离线时发一条, 断言这条记录的推送次数仍为 0
// 2. 接收方在线时发一条, 断言推送次数变成 1
func TestOnlyRealPushCountsAsPushed(t *testing.T) {
	svc, st, pusher := newTestService(t)

	// 步骤 1
	offline := send(t, svc, 1, 2, "c-1", "hi")
	if got := pushCountOf(st, 2, offline.ReceiverSeq); got != 0 {
		t.Fatalf("对方离线时不应累加推送次数, 实际 %d", got)
	}

	// 步骤 2
	pusher.setOnline(2, true)
	online := send(t, svc, 1, 2, "c-2", "hi")
	if got := pushCountOf(st, 2, online.ReceiverSeq); got != 1 {
		t.Fatalf("真正推出去后推送次数应为 1, 实际 %d", got)
	}
}

// pushCountOf 读取假存储里某条收件箱记录的推送次数。
func pushCountOf(st *fakeStore, userID, seq int64) int {
	st.mu.Lock()
	defer st.mu.Unlock()
	for _, row := range st.inbox[userID] {
		if row.Seq == seq {
			return row.PushCount
		}
	}
	return -1
}
