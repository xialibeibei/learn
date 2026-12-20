// Package im 重推 worker 测试
//
// ==================== 测试说明 ====================
// 本文件验证重推 worker 的行为边界, 使用内存版假存储, 不需要任何外部依赖。
//
// 测试覆盖内容：
// 1. 已收到 Delivery ACK 的消息不再重推
// 2. 对方离线时不累加推送次数, 避免离线用户的重推额度被空转耗光
// 3. 推送次数用尽后停止重推, 但消息**不会被删除**, 仍能被 sync 拉到
// 4. 刚推过、还没到 ACK 超时的消息不会被立刻重推
// 5. 单轮扫描的统计口径(扫描数、推送数、离线数)
//
// 运行测试：go test -v ./internal/im/ -run Redeliver
// ==================================================
package im

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"time"
)

// newTestRedeliver 组装一个重推 worker。
//
// pusher 收的是接口而不是 *fakePusher, 这样端到端用例可以把**真实网关**塞进来,
// 单元用例则塞假推送器, 两边共用同一个构造函数。
func newTestRedeliver(t *testing.T, st *fakeStore, pusher Pusher, maxPush int) *Redeliver {
	t.Helper()

	r, err := NewRedeliver(st, pusher, RedeliverOptions{
		Interval:     time.Second,
		AckTimeout:   time.Millisecond, // 测试里不等待, 让所有记录立刻满足超时条件
		MaxPushCount: maxPush,
		BatchSize:    100,
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("创建重推 worker 失败: %v", err)
	}
	return r
}

// TestRedeliverSkipsAckedMessages 测试已送达消息不再重推
//
// 【功能点】验证 Delivery ACK 能真正止住重推
// 【测试流程】
// 1. 发两条消息给离线用户
// 2. 对其中一条上报 Delivery ACK
// 3. 让用户上线并跑一轮重推
// 4. 断言只有未 ACK 的那条被推出去
func TestRedeliverSkipsAckedMessages(t *testing.T) {
	svc, st, pusher := newTestService(t)
	ctx := context.Background()

	// 步骤 1
	first := send(t, svc, 1, 2, "c-1", "a")
	send(t, svc, 1, 2, "c-2", "b")

	// 步骤 2
	if _, err := svc.AckDelivery(ctx, 2, []int64{first.ReceiverSeq}); err != nil {
		t.Fatalf("ACK 失败: %v", err)
	}

	// 步骤 3
	pusher.setOnline(2, true)
	stats, err := newTestRedeliver(t, st, pusher, 3).RunOnce(ctx)
	if err != nil {
		t.Fatalf("重推失败: %v", err)
	}

	// 步骤 4
	if stats.Scanned != 1 || stats.Pushed != 1 {
		t.Fatalf("应当只重推未 ACK 的那一条, 实际 scanned=%d pushed=%d", stats.Scanned, stats.Pushed)
	}
}

// TestRedeliverDoesNotBurnQuotaWhenOffline 测试离线用户的重推额度
//
// 【功能点】验证对方离线时不累加推送次数
// 【测试流程】
// 1. 给离线用户发一条消息
// 2. 连续跑三轮重推(次数上限也是 3)
// 3. 断言三轮都判定为离线, 推送次数仍是 0
// 4. 让用户上线再跑一轮, 断言这次真的推出去了
func TestRedeliverDoesNotBurnQuotaWhenOffline(t *testing.T) {
	svc, st, pusher := newTestService(t)
	ctx := context.Background()
	worker := newTestRedeliver(t, st, pusher, 3)

	// 步骤 1
	sent := send(t, svc, 1, 2, "c-1", "a")

	// 步骤 2 & 3
	for i := 0; i < 3; i++ {
		stats, err := worker.RunOnce(ctx)
		if err != nil {
			t.Fatalf("重推失败: %v", err)
		}
		if stats.Offline != 1 || stats.Pushed != 0 {
			t.Fatalf("第 %d 轮: 对方离线时不该推出去, 实际 %+v", i+1, stats)
		}
	}
	if got := pushCountOf(st, 2, sent.ReceiverSeq); got != 0 {
		t.Fatalf("离线期间不应累加推送次数, 实际 %d", got)
	}

	// 步骤 4: 额度没被空转耗光, 用户一上线立刻能收到主动推送
	pusher.setOnline(2, true)
	stats, err := worker.RunOnce(ctx)
	if err != nil {
		t.Fatalf("重推失败: %v", err)
	}
	if stats.Pushed != 1 {
		t.Fatalf("用户上线后应当推出去, 实际 %+v", stats)
	}
}

// TestRedeliverStopsAtMaxPushButKeepsMessage 测试重推次数上限
//
// 【功能点】验证次数用尽后停止重推, 但消息仍然躺在收件箱里等 sync
// 【测试流程】
// 1. 用户在线但从不回 ACK, 反复跑重推直到次数用尽
// 2. 断言超过上限后不再扫描到这条消息
// 3. 断言这条消息依然能被 sync 拉到 —— 这是不丢消息的底线
func TestRedeliverStopsAtMaxPushButKeepsMessage(t *testing.T) {
	svc, st, pusher := newTestService(t)
	ctx := context.Background()
	const maxPush = 2
	worker := newTestRedeliver(t, st, pusher, maxPush)

	pusher.setOnline(2, true)
	send(t, svc, 1, 2, "c-1", "a")

	// 步骤 1: 发送时已经推过一次, 所以这里再推 maxPush-1 次就到顶了
	for i := 0; i < maxPush; i++ {
		if _, err := worker.RunOnce(ctx); err != nil {
			t.Fatalf("重推失败: %v", err)
		}
	}

	// 步骤 2
	stats, err := worker.RunOnce(ctx)
	if err != nil {
		t.Fatalf("重推失败: %v", err)
	}
	if stats.Scanned != 0 {
		t.Fatalf("次数用尽后不应再扫描到, 实际 scanned=%d", stats.Scanned)
	}

	// 步骤 3: 推不动了也绝不删除, 客户端主动来拉一定拿得到
	page, err := svc.Sync(ctx, 2, 0, 10)
	if err != nil {
		t.Fatalf("同步失败: %v", err)
	}
	if len(page.Items) != 1 {
		t.Fatalf("重推放弃的消息必须仍能被 sync 拉到, 实际 %d 条", len(page.Items))
	}
}

// TestRedeliverRespectsAckTimeout 测试 ACK 超时窗口
//
// 【功能点】验证刚推过的消息不会被立刻重推, 要给客户端留出回 ACK 的时间
// 【测试流程】
// 1. 用户在线时发一条消息, 此时已推送一次并记录了推送时间
// 2. 用一个很长的 ACK 超时跑重推
// 3. 断言这条消息没有被扫描到
func TestRedeliverRespectsAckTimeout(t *testing.T) {
	svc, st, pusher := newTestService(t)
	ctx := context.Background()

	// 步骤 1
	pusher.setOnline(2, true)
	send(t, svc, 1, 2, "c-1", "a")

	// 步骤 2: 超时设成一小时, 相当于「刚推完还没到重推时机」
	worker, err := NewRedeliver(st, pusher, RedeliverOptions{
		Interval: time.Second, AckTimeout: time.Hour, MaxPushCount: 3, BatchSize: 100,
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("创建重推 worker 失败: %v", err)
	}
	stats, err := worker.RunOnce(ctx)
	if err != nil {
		t.Fatalf("重推失败: %v", err)
	}

	// 步骤 3: 不留窗口的话, 推送和重推会同时到达, 白白翻倍推送量
	if stats.Scanned != 0 {
		t.Fatalf("未到 ACK 超时不应重推, 实际 scanned=%d", stats.Scanned)
	}
}
