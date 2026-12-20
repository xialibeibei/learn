// Package store 时间线存储测试
//
// ==================== 测试说明 ====================
// 本文件用 miniredis 起一个内存 Redis, 验证收件箱/发件箱这层 ZSET 操作。
// 不需要外部依赖, 直接 go test 即可运行, 且执行的是真实的 Lua 脚本。
//
// 测试覆盖内容：
// 1. 推入收件箱并按倒序读取
// 2. 收件箱长度上限裁剪（防大 Key 的硬约束）
// 3. 游标翻页的正确性（开区间, 不重不漏）
// 4. 重复推入同一视频的幂等性（ZADD 语义）
// 5. 批量扩散写入多个用户的收件箱
// 6. 单用户批量回补多条历史内容
// 7. 批量读取多个大 V 的发件箱
// 8. 非法入参的防御
//
// 运行测试：go test -v ./internal/store/...
// ==================================================
package store

import (
	"context"
	"testing"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

// newTestTimeline 创建一个基于 miniredis 的时间线实例。
//
// 返回的 Timeline 走的是和线上完全一致的代码路径（含 Lua 脚本），
// 只是把 Redis 换成了进程内实现。
func newTestTimeline(t *testing.T, inboxMax, outboxMax int64) *Timeline {
	t.Helper()

	mr := miniredis.RunT(t)
	cli := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = cli.Close() })

	tl, err := NewTimeline(cli, inboxMax, outboxMax)
	if err != nil {
		t.Fatalf("创建时间线失败: %v", err)
	}
	return tl
}

// TestPushAndRangeInbox 测试收件箱的写入与倒序读取
//
// 【功能点】验证推入收件箱后能按视频 ID 倒序读出
// 【测试流程】
// 1. 依次推入三条视频
// 2. 读取收件箱
// 3. 断言返回顺序为 ID 从大到小（等价于发布时间从新到旧）
func TestPushAndRangeInbox(t *testing.T) {
	ctx := context.Background()
	tl := newTestTimeline(t, 100, 100)

	// 步骤 1
	for _, id := range []int64{101, 102, 103} {
		if err := tl.PushInbox(ctx, 1, id); err != nil {
			t.Fatalf("推入收件箱失败: %v", err)
		}
	}

	// 步骤 2
	got, err := tl.RangeInbox(ctx, 1, 0, 10)
	if err != nil {
		t.Fatalf("读取收件箱失败: %v", err)
	}

	// 步骤 3
	want := []int64{103, 102, 101}
	assertIDs(t, want, got)
}

// TestInboxTrim 测试收件箱长度上限裁剪
//
// 【功能点】验证超过上限时会丢弃最旧的内容, 防止收件箱膨胀成大 Key
// 【测试流程】
// 1. 把上限设为 3, 连续推入 5 条
// 2. 查询收件箱长度
// 3. 断言长度被裁到 3, 且保留的是最新的 3 条
func TestInboxTrim(t *testing.T) {
	ctx := context.Background()
	tl := newTestTimeline(t, 3, 100)

	// 步骤 1
	for _, id := range []int64{1, 2, 3, 4, 5} {
		if err := tl.PushInbox(ctx, 7, id); err != nil {
			t.Fatalf("推入收件箱失败: %v", err)
		}
	}

	// 步骤 2
	n, err := tl.InboxLen(ctx, 7)
	if err != nil {
		t.Fatalf("查询收件箱长度失败: %v", err)
	}

	// 步骤 3
	if n != 3 {
		t.Fatalf("收件箱应被裁剪到 3 条, 实际 %d 条", n)
	}
	got, err := tl.RangeInbox(ctx, 7, 0, 10)
	if err != nil {
		t.Fatalf("读取收件箱失败: %v", err)
	}
	assertIDs(t, []int64{5, 4, 3}, got)
}

// TestRangeInboxByCursor 测试游标翻页
//
// 【功能点】验证游标是开区间, 翻页时既不重复也不遗漏
// 【测试流程】
// 1. 推入 5 条内容
// 2. 第一页取 2 条
// 3. 用第一页最后一条的 ID 当游标取第二页
// 4. 断言两页内容衔接且无重叠
func TestRangeInboxByCursor(t *testing.T) {
	ctx := context.Background()
	tl := newTestTimeline(t, 100, 100)

	// 步骤 1
	for _, id := range []int64{11, 12, 13, 14, 15} {
		if err := tl.PushInbox(ctx, 2, id); err != nil {
			t.Fatalf("推入收件箱失败: %v", err)
		}
	}

	// 步骤 2
	first, err := tl.RangeInbox(ctx, 2, 0, 2)
	if err != nil {
		t.Fatalf("读取第一页失败: %v", err)
	}
	assertIDs(t, []int64{15, 14}, first)

	// 步骤 3
	second, err := tl.RangeInbox(ctx, 2, first[len(first)-1], 2)
	if err != nil {
		t.Fatalf("读取第二页失败: %v", err)
	}

	// 步骤 4: 游标那条不能再出现
	assertIDs(t, []int64{13, 12}, second)
}

// TestPushInboxIdempotent 测试重复推入的幂等性
//
// 【功能点】验证扩散任务被重复消费或断点重跑时不会产生重复内容
// 【测试流程】
// 1. 同一条视频推入三次
// 2. 读取收件箱
// 3. 断言只有一条
func TestPushInboxIdempotent(t *testing.T) {
	ctx := context.Background()
	tl := newTestTimeline(t, 100, 100)

	// 步骤 1
	for i := 0; i < 3; i++ {
		if err := tl.PushInbox(ctx, 3, 999); err != nil {
			t.Fatalf("推入收件箱失败: %v", err)
		}
	}

	// 步骤 2 与 3
	got, err := tl.RangeInbox(ctx, 3, 0, 10)
	if err != nil {
		t.Fatalf("读取收件箱失败: %v", err)
	}
	assertIDs(t, []int64{999}, got)
}

// TestPushInboxBatch 测试批量扩散
//
// 【功能点】验证一条视频能被 pipeline 批量写入多个粉丝的收件箱
// 【测试流程】
// 1. 对 4 个用户批量推入同一条视频
// 2. 断言返回的成功条数
// 3. 逐个检查每个用户的收件箱都收到了
func TestPushInboxBatch(t *testing.T) {
	ctx := context.Background()
	tl := newTestTimeline(t, 100, 100)
	users := []int64{10, 11, 12, 13}

	// 步骤 1
	n, err := tl.PushInboxBatch(ctx, users, 555)
	if err != nil {
		t.Fatalf("批量扩散失败: %v", err)
	}

	// 步骤 2
	if n != len(users) {
		t.Fatalf("应成功写入 %d 个收件箱, 实际 %d 个", len(users), n)
	}

	// 步骤 3
	for _, uid := range users {
		got, err := tl.RangeInbox(ctx, uid, 0, 10)
		if err != nil {
			t.Fatalf("读取用户 %d 的收件箱失败: %v", uid, err)
		}
		assertIDs(t, []int64{555}, got)
	}
}

// TestPushInboxMulti 测试关注回补
//
// 【功能点】验证多条历史内容能一次性写进同一个用户的收件箱
// 【测试流程】
// 1. 给用户批量回补 3 条历史视频
// 2. 读取收件箱
// 3. 断言 3 条都在且倒序排列
func TestPushInboxMulti(t *testing.T) {
	ctx := context.Background()
	tl := newTestTimeline(t, 100, 100)

	// 步骤 1
	n, err := tl.PushInboxMulti(ctx, 20, []int64{31, 32, 33})
	if err != nil {
		t.Fatalf("回补失败: %v", err)
	}
	if n != 3 {
		t.Fatalf("应回补 3 条, 实际 %d 条", n)
	}

	// 步骤 2 与 3
	got, err := tl.RangeInbox(ctx, 20, 0, 10)
	if err != nil {
		t.Fatalf("读取收件箱失败: %v", err)
	}
	assertIDs(t, []int64{33, 32, 31}, got)
}

// TestRangeOutboxBatch 测试批量读取大 V 发件箱
//
// 【功能点】验证读扩散那一路能一次拿到多个大 V 的内容
// 【测试流程】
// 1. 给两个大 V 各写两条内容
// 2. 批量读取
// 3. 断言每个大 V 的内容都被正确归类且倒序
func TestRangeOutboxBatch(t *testing.T) {
	ctx := context.Background()
	tl := newTestTimeline(t, 100, 100)

	// 步骤 1
	for _, item := range []struct{ author, video int64 }{
		{2001, 41}, {2001, 42}, {2002, 51}, {2002, 52},
	} {
		if err := tl.PushOutbox(ctx, item.author, item.video); err != nil {
			t.Fatalf("写入发件箱失败: %v", err)
		}
	}

	// 步骤 2
	got, err := tl.RangeOutboxBatch(ctx, []int64{2001, 2002}, 0, 10)
	if err != nil {
		t.Fatalf("批量读取发件箱失败: %v", err)
	}

	// 步骤 3
	if len(got) != 2 {
		t.Fatalf("应返回 2 个作者的内容, 实际 %d 个", len(got))
	}
	assertIDs(t, []int64{42, 41}, got[2001])
	assertIDs(t, []int64{52, 51}, got[2002])
}

// TestTimelineInvalidArgs 测试非法入参防御
//
// 【功能点】验证非法参数会被拦在存储层之外, 而不是写出脏数据
// 【测试流程】
// 1. 用非法的长度上限创建时间线
// 2. 用非法的用户 id 推送
// 3. 用非法的 limit 读取
func TestTimelineInvalidArgs(t *testing.T) {
	ctx := context.Background()

	// 步骤 1
	mr := miniredis.RunT(t)
	cli := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	defer func() { _ = cli.Close() }()
	if _, err := NewTimeline(cli, 0, 100); err == nil {
		t.Fatal("收件箱上限为 0 时应当创建失败")
	}
	if _, err := NewTimeline(nil, 10, 10); err == nil {
		t.Fatal("redis 客户端为空时应当创建失败")
	}

	tl := newTestTimeline(t, 10, 10)

	// 步骤 2
	if err := tl.PushInbox(ctx, 0, 1); err == nil {
		t.Fatal("用户 id 为 0 时应当报错")
	}
	if err := tl.PushOutbox(ctx, 1, 0); err == nil {
		t.Fatal("视频 id 为 0 时应当报错")
	}

	// 步骤 3
	if _, err := tl.RangeInbox(ctx, 1, 0, 0); err == nil {
		t.Fatal("limit 为 0 时应当报错")
	}
}

// assertIDs 比较两个 ID 切片是否完全一致, 是测试中的通用断言辅助函数。
func assertIDs(t *testing.T, want, got []int64) {
	t.Helper()

	if len(want) != len(got) {
		t.Fatalf("数量不符: 期望 %v, 实际 %v", want, got)
	}
	for i := range want {
		if want[i] != got[i] {
			t.Fatalf("第 %d 项不符: 期望 %v, 实际 %v", i, want, got)
		}
	}
}
