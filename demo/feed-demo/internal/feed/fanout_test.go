// Package feed 扩散 worker 测试
//
// ==================== 测试说明 ====================
// 本文件用内存版存储验证写扩散的工程细节, 不依赖 Redis 与 MySQL。
// 全部通过 RunOnce 精确驱动, 不依赖后台协程的时序, 因此结果稳定可复现。
//
// 测试覆盖内容：
// 1. 分批扩散能覆盖全部粉丝
// 2. 只扩散给活跃粉丝（僵尸粉丝过滤）
// 3. 关掉过滤后所有粉丝都会收到
// 4. 中途失败后从断点续传, 且不产生重复内容
// 5. 重试次数耗尽后任务被判定为最终失败
// 6. 没有任务时不空转
// 7. 扩散执行器的构造参数校验
//
// 运行测试：go test -v ./internal/feed/... -run Fanout
// ==================================================
package feed

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"time"

	"feed-demo/internal/model"
)

// newTestFanout 创建一个由内存存储支撑的扩散执行器。
func newTestFanout(t *testing.T, tl *fakeTimeline, rel *fakeRelation, tasks *fakeTasks, opt FanoutOptions) *Fanout {
	t.Helper()

	if opt.Workers == 0 {
		opt.Workers = 1
	}
	if opt.PollInterval == 0 {
		opt.PollInterval = time.Millisecond
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	f, err := NewFanout(tl, rel, tasks, opt, logger)
	if err != nil {
		t.Fatalf("创建扩散执行器失败: %v", err)
	}
	return f
}

// makeFanIDs 生成一段连续的粉丝 id。
func makeFanIDs(from, count int64) []int64 {
	ids := make([]int64, 0, count)
	for i := int64(0); i < count; i++ {
		ids = append(ids, from+i)
	}
	return ids
}

// TestFanoutSpreadAllFans 测试分批扩散覆盖全部粉丝
//
// 【功能点】验证粉丝数远大于批大小时, 分批循环能完整覆盖
// 【测试流程】
// 1. 造 1000 个活跃粉丝, 批大小设为 300
// 2. 创建扩散任务并执行一次
// 3. 断言任务完成且已完成计数等于粉丝数
// 4. 抽查首尾粉丝的收件箱都收到了内容
func TestFanoutSpreadAllFans(t *testing.T) {
	ctx := context.Background()
	tl, rel, tasks := newFakeTimeline(), newFakeRelation(), newFakeTasks()

	// 步骤 1
	rel.addAuthor(1001, 1000)
	fans := makeFanIDs(1, 1000)
	rel.addFans(1001, fans, true)

	// 步骤 2
	if err := tasks.Create(ctx, 700, 1001); err != nil {
		t.Fatalf("创建任务失败: %v", err)
	}
	f := newTestFanout(t, tl, rel, tasks, FanoutOptions{BatchSize: 300, OnlyActiveFans: true})
	handled, err := f.RunOnce(ctx)
	if err != nil {
		t.Fatalf("扩散失败: %v", err)
	}
	if !handled {
		t.Fatal("应当处理了一条任务")
	}

	// 步骤 3
	task, err := tasks.GetByVideoID(ctx, 700)
	if err != nil {
		t.Fatalf("查询任务失败: %v", err)
	}
	if task.Status != model.TaskStatusDone {
		t.Fatalf("任务应为已完成, 实际状态 %d", task.Status)
	}
	if task.DoneCount != 1000 {
		t.Fatalf("应扩散 1000 个粉丝, 实际 %d 个", task.DoneCount)
	}

	// 步骤 4
	for _, uid := range []int64{1, 500, 1000} {
		got := tl.inboxOf(uid)
		if len(got) != 1 || got[0] != 700 {
			t.Fatalf("粉丝 %d 的收件箱应含视频 700, 实际 %v", uid, got)
		}
	}
}

// TestFanoutOnlyActiveFans 测试僵尸粉丝过滤
//
// 【功能点】验证开启过滤后, 不活跃粉丝不会被写入收件箱
// 【测试流程】
// 1. 造 10 个活跃粉丝和 10 个不活跃粉丝
// 2. 开启只扩散活跃粉丝, 执行扩散
// 3. 断言已完成计数只有活跃粉丝数
// 4. 断言不活跃粉丝的收件箱为空
func TestFanoutOnlyActiveFans(t *testing.T) {
	ctx := context.Background()
	tl, rel, tasks := newFakeTimeline(), newFakeRelation(), newFakeTasks()

	// 步骤 1
	rel.addAuthor(1001, 20)
	rel.addFans(1001, makeFanIDs(1, 10), true)
	rel.addFans(1001, makeFanIDs(11, 10), false)

	// 步骤 2
	if err := tasks.Create(ctx, 701, 1001); err != nil {
		t.Fatalf("创建任务失败: %v", err)
	}
	f := newTestFanout(t, tl, rel, tasks, FanoutOptions{BatchSize: 5, OnlyActiveFans: true})
	if _, err := f.RunOnce(ctx); err != nil {
		t.Fatalf("扩散失败: %v", err)
	}

	// 步骤 3
	task, err := tasks.GetByVideoID(ctx, 701)
	if err != nil {
		t.Fatalf("查询任务失败: %v", err)
	}
	if task.DoneCount != 10 {
		t.Fatalf("只应扩散 10 个活跃粉丝, 实际 %d 个", task.DoneCount)
	}

	// 步骤 4
	if got := tl.inboxOf(15); len(got) != 0 {
		t.Fatalf("不活跃粉丝的收件箱应为空, 实际 %v", got)
	}
}

// TestFanoutAllFansWhenFilterOff 测试关闭过滤后的行为
//
// 【功能点】验证关掉活跃过滤时所有粉丝都会收到, 用于对照浪费了多少写入
// 【测试流程】
// 1. 造 10 个活跃粉丝和 10 个不活跃粉丝
// 2. 关闭活跃过滤, 执行扩散
// 3. 断言 20 个粉丝全部被写入
func TestFanoutAllFansWhenFilterOff(t *testing.T) {
	ctx := context.Background()
	tl, rel, tasks := newFakeTimeline(), newFakeRelation(), newFakeTasks()

	// 步骤 1
	rel.addAuthor(1001, 20)
	rel.addFans(1001, makeFanIDs(1, 10), true)
	rel.addFans(1001, makeFanIDs(11, 10), false)

	// 步骤 2
	if err := tasks.Create(ctx, 702, 1001); err != nil {
		t.Fatalf("创建任务失败: %v", err)
	}
	f := newTestFanout(t, tl, rel, tasks, FanoutOptions{BatchSize: 7, OnlyActiveFans: false})
	if _, err := f.RunOnce(ctx); err != nil {
		t.Fatalf("扩散失败: %v", err)
	}

	// 步骤 3
	task, err := tasks.GetByVideoID(ctx, 702)
	if err != nil {
		t.Fatalf("查询任务失败: %v", err)
	}
	if task.DoneCount != 20 {
		t.Fatalf("应扩散全部 20 个粉丝, 实际 %d 个", task.DoneCount)
	}
	if got := tl.inboxOf(15); len(got) != 1 {
		t.Fatalf("不活跃粉丝也应收到, 实际 %v", got)
	}
}

// TestFanoutResumeFromCursor 测试断点续传
//
// 【功能点】验证扩散中途失败后, 重试会从断点继续而不是从头重来, 且不产生重复
// 【测试流程】
// 1. 造 10 个粉丝, 批大小 4, 让第 2 批写入失败
// 2. 执行扩散, 断言失败且任务退回待处理、断点已保存
// 3. 解除故障后再次执行
// 4. 断言最终全部粉丝都收到且每人只有一条
func TestFanoutResumeFromCursor(t *testing.T) {
	ctx := context.Background()
	tl, rel, tasks := newFakeTimeline(), newFakeRelation(), newFakeTasks()

	// 步骤 1
	rel.addAuthor(1001, 10)
	rel.addFans(1001, makeFanIDs(1, 10), true)
	tl.failBatchAfter = 2

	if err := tasks.Create(ctx, 703, 1001); err != nil {
		t.Fatalf("创建任务失败: %v", err)
	}
	f := newTestFanout(t, tl, rel, tasks, FanoutOptions{BatchSize: 4, OnlyActiveFans: true, MaxRetry: 3})

	// 步骤 2
	if _, err := f.RunOnce(ctx); err == nil {
		t.Fatal("第 2 批注入了故障, 本次扩散应当失败")
	}
	task, err := tasks.GetByVideoID(ctx, 703)
	if err != nil {
		t.Fatalf("查询任务失败: %v", err)
	}
	if task.Status != model.TaskStatusPending {
		t.Fatalf("重试未耗尽时任务应退回待处理, 实际状态 %d", task.Status)
	}
	if task.CursorID != 4 || task.DoneCount != 4 {
		t.Fatalf("断点应停在第 1 批末尾(cursor=4, done=4), 实际 cursor=%d done=%d", task.CursorID, task.DoneCount)
	}

	// 步骤 3
	tl.failBatchAfter = 0
	if _, err := f.RunOnce(ctx); err != nil {
		t.Fatalf("续跑应当成功: %v", err)
	}

	// 步骤 4
	task, err = tasks.GetByVideoID(ctx, 703)
	if err != nil {
		t.Fatalf("查询任务失败: %v", err)
	}
	if task.Status != model.TaskStatusDone {
		t.Fatalf("任务应为已完成, 实际状态 %d", task.Status)
	}
	if task.DoneCount != 10 {
		t.Fatalf("最终应扩散 10 个粉丝, 实际 %d 个", task.DoneCount)
	}
	for _, uid := range makeFanIDs(1, 10) {
		got := tl.inboxOf(uid)
		if len(got) != 1 || got[0] != 703 {
			t.Fatalf("粉丝 %d 的收件箱应恰好含一条视频 703, 实际 %v", uid, got)
		}
	}
}

// TestFanoutRetryExhausted 测试重试耗尽
//
// 【功能点】验证重试次数用完后任务被标记为最终失败, 而不是无限重试
// 【测试流程】
// 1. 造粉丝并注入必然失败的故障, maxRetry 设为 0
// 2. 执行一次扩散
// 3. 断言任务状态为失败
func TestFanoutRetryExhausted(t *testing.T) {
	ctx := context.Background()
	tl, rel, tasks := newFakeTimeline(), newFakeRelation(), newFakeTasks()

	// 步骤 1
	rel.addAuthor(1001, 3)
	rel.addFans(1001, makeFanIDs(1, 3), true)
	tl.failBatchAfter = 1
	if err := tasks.Create(ctx, 704, 1001); err != nil {
		t.Fatalf("创建任务失败: %v", err)
	}

	// 步骤 2
	f := newTestFanout(t, tl, rel, tasks, FanoutOptions{BatchSize: 10, OnlyActiveFans: true, MaxRetry: 0})
	if _, err := f.RunOnce(ctx); err == nil {
		t.Fatal("注入故障后应当失败")
	}

	// 步骤 3
	task, err := tasks.GetByVideoID(ctx, 704)
	if err != nil {
		t.Fatalf("查询任务失败: %v", err)
	}
	if task.Status != model.TaskStatusFailed {
		t.Fatalf("重试耗尽后任务应为失败, 实际状态 %d", task.Status)
	}
}

// TestFanoutNoTask 测试无任务时的行为
//
// 【功能点】验证没有待处理任务时不会误报错误
// 【测试流程】
// 1. 不创建任何任务
// 2. 执行一次
// 3. 断言未处理任务且无错误
func TestFanoutNoTask(t *testing.T) {
	ctx := context.Background()
	tl, rel, tasks := newFakeTimeline(), newFakeRelation(), newFakeTasks()
	f := newTestFanout(t, tl, rel, tasks, FanoutOptions{BatchSize: 10})

	handled, err := f.RunOnce(ctx)
	if err != nil {
		t.Fatalf("无任务时不应报错: %v", err)
	}
	if handled {
		t.Fatal("无任务时不应声称处理过任务")
	}
}

// TestNewFanoutValidation 测试构造参数校验
//
// 【功能点】验证非法配置在构造阶段就被拒绝, 而不是运行期才暴露
// 【测试流程】
// 1. 依赖为空
// 2. worker 数为 0
// 3. 批大小为 0
func TestNewFanoutValidation(t *testing.T) {
	tl, rel, tasks := newFakeTimeline(), newFakeRelation(), newFakeTasks()

	// 步骤 1
	if _, err := NewFanout(nil, rel, tasks, FanoutOptions{Workers: 1, BatchSize: 1, PollInterval: time.Second}, nil); err == nil {
		t.Fatal("依赖为空时应当创建失败")
	}

	// 步骤 2
	if _, err := NewFanout(tl, rel, tasks, FanoutOptions{Workers: 0, BatchSize: 1, PollInterval: time.Second}, nil); err == nil {
		t.Fatal("workers 为 0 时应当创建失败")
	}

	// 步骤 3
	if _, err := NewFanout(tl, rel, tasks, FanoutOptions{Workers: 1, BatchSize: 0, PollInterval: time.Second}, nil); err == nil {
		t.Fatal("batchSize 为 0 时应当创建失败")
	}
}
