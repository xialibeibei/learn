// Package feed 推拉结合端到端测试
//
// ==================== 测试说明 ====================
// 本文件把「发布 -> 审核 -> 扩散 -> 读取」整条链路串起来跑一遍。
// 与 service_test.go 的区别在于: 时间线用的是**真实的 store.Timeline**
// （跑在 miniredis 上, 执行真实 Lua 脚本）, 只有关系链和视频元数据是内存假实现。
// 因此它能覆盖到 Redis 交互与业务编排之间的接缝, 而仍然不需要任何外部依赖。
//
// 测试覆盖内容：
// 1. 普通作者发布后经扩散 worker 进入活跃粉丝的收件箱
// 2. 僵尸粉丝不会收到内容
// 3. 大 V 发布不产生扩散任务, 只进发件箱
// 4. 读取时两路归并, 且来源标记正确
// 5. 大 V 内容下架后被读时过滤掉, 收件箱无需改动
// 6. 收件箱长度上限在真实 Lua 脚本下生效
//
// 运行测试：go test -v ./internal/feed/... -run Integration
// ==================================================
package feed

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"

	"feed-demo/internal/idgen"
	"feed-demo/internal/store"
)

// integrationEnv 是端到端测试的运行环境。
type integrationEnv struct {
	svc    *Service
	fanout *Fanout
	tl     *store.Timeline
	rel    *fakeRelation
	vid    *fakeVideos
	task   *fakeTasks
}

// newIntegrationEnv 用真实时间线 + 内存关系链装配一套完整链路。
//
// inboxMaxLen 单独暴露出来, 是为了让长度裁剪的用例能用一个很小的值来验证。
func newIntegrationEnv(t *testing.T, inboxMaxLen int64) *integrationEnv {
	t.Helper()

	mr := miniredis.RunT(t)
	cli := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = cli.Close() })

	tl, err := store.NewTimeline(cli, inboxMaxLen, 1000)
	if err != nil {
		t.Fatalf("创建时间线失败: %v", err)
	}

	env := &integrationEnv{
		tl:   tl,
		rel:  newFakeRelation(),
		vid:  newFakeVideos(),
		task: newFakeTasks(),
	}

	ids, err := idgen.New(1)
	if err != nil {
		t.Fatalf("创建 ID 生成器失败: %v", err)
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	env.svc, err = NewService(tl, env.rel, env.vid, env.task, ids, Options{
		BigVFansThreshold: 10000,
		PageSize:          20,
		MaxBigVPerRead:    50,
		BackfillCount:     20,
		InboxMaxLen:       inboxMaxLen,
		RebuildMaxAuthors: 100,
		RebuildPerAuthor:  20,
	}, logger)
	if err != nil {
		t.Fatalf("创建服务失败: %v", err)
	}

	env.fanout, err = NewFanout(tl, env.rel, env.task, FanoutOptions{
		Workers:        1,
		BatchSize:      2,
		PollInterval:   time.Millisecond,
		MaxRetry:       3,
		OnlyActiveFans: true,
	}, logger)
	if err != nil {
		t.Fatalf("创建扩散执行器失败: %v", err)
	}
	return env
}

// publishAndApprove 发布并审核一条视频, 返回视频 id 与分发决策。
func (e *integrationEnv) publishAndApprove(t *testing.T, authorID int64, title string) (int64, *ApproveResult) {
	t.Helper()

	ctx := context.Background()
	v, err := e.svc.Publish(ctx, authorID, title)
	if err != nil {
		t.Fatalf("发布失败: %v", err)
	}
	res, err := e.svc.Approve(ctx, v.ID)
	if err != nil {
		t.Fatalf("审核失败: %v", err)
	}
	return v.ID, res
}

// drainFanout 把队列里的扩散任务全部执行完。
func (e *integrationEnv) drainFanout(t *testing.T) {
	t.Helper()

	ctx := context.Background()
	for i := 0; i < 100; i++ {
		handled, err := e.fanout.RunOnce(ctx)
		if err != nil {
			t.Fatalf("扩散失败: %v", err)
		}
		if !handled {
			return
		}
	}
	t.Fatal("扩散任务始终处理不完, 可能存在死循环")
}

// TestIntegrationPushPullTogether 测试推拉结合的完整链路
//
// 【功能点】验证普通作者走推、大 V 走拉, 且读取时两路被正确归并
// 【测试流程】
// 1. 造一个普通作者(带活跃与僵尸粉丝)和一个大 V, 观众同时关注两者
// 2. 普通作者发布并审核, 跑完扩散
// 3. 断言活跃粉丝收到、僵尸粉丝没收到、扩散计数正确
// 4. 大 V 发布并审核, 断言没有扩散任务
// 5. 观众拉关注流, 断言两条内容都在且来源标记正确
// 6. 下架大 V 的内容后重新拉取, 断言被读时过滤掉
func TestIntegrationPushPullTogether(t *testing.T) {
	ctx := context.Background()
	env := newIntegrationEnv(t, 300)

	// 步骤 1
	env.rel.addAuthor(1001, 5000)       // 普通作者, 低于阈值
	env.rel.addAuthor(2001, 20_000_000) // 大 V, 远超阈值
	env.rel.addFans(1001, []int64{1, 2, 3}, true)
	env.rel.addFans(1001, []int64{101, 102}, false) // 僵尸粉丝
	env.rel.addFans(2001, []int64{1}, true)

	// 步骤 2
	normalVideo, normalRes := env.publishAndApprove(t, 1001, "普通作者的视频")
	if normalRes.BigV || !normalRes.FanoutTaskCreated {
		t.Fatalf("普通作者应走写扩散, 实际 %+v", normalRes)
	}
	env.drainFanout(t)

	// 步骤 3
	for _, uid := range []int64{1, 2, 3} {
		got, err := env.tl.RangeInbox(ctx, uid, 0, 10)
		if err != nil {
			t.Fatalf("读取用户 %d 收件箱失败: %v", uid, err)
		}
		if len(got) != 1 || got[0] != normalVideo {
			t.Fatalf("活跃粉丝 %d 应收到视频 %d, 实际 %v", uid, normalVideo, got)
		}
	}
	for _, uid := range []int64{101, 102} {
		got, err := env.tl.RangeInbox(ctx, uid, 0, 10)
		if err != nil {
			t.Fatalf("读取用户 %d 收件箱失败: %v", uid, err)
		}
		if len(got) != 0 {
			t.Fatalf("僵尸粉丝 %d 不应收到内容, 实际 %v", uid, got)
		}
	}
	task, err := env.task.GetByVideoID(ctx, normalVideo)
	if err != nil {
		t.Fatalf("查询扩散任务失败: %v", err)
	}
	if task.DoneCount != 3 {
		t.Fatalf("应只扩散 3 个活跃粉丝, 实际 %d 个", task.DoneCount)
	}

	// 步骤 4
	bigVVideo, bigVRes := env.publishAndApprove(t, 2001, "大 V 的视频")
	if !bigVRes.BigV || bigVRes.FanoutTaskCreated {
		t.Fatalf("大 V 应走读扩散, 实际 %+v", bigVRes)
	}
	if _, err := env.task.GetByVideoID(ctx, bigVVideo); err == nil {
		t.Fatal("大 V 的视频不应存在扩散任务")
	}

	// 步骤 5
	page, err := env.svc.Timeline(ctx, 1, 0, 10)
	if err != nil {
		t.Fatalf("拉取关注流失败: %v", err)
	}
	if len(page.Items) != 2 {
		t.Fatalf("关注流应有 2 条, 实际 %d 条: %+v", len(page.Items), page.Items)
	}
	// 大 V 的视频发布更晚, ID 更大, 应排在前面
	if page.Items[0].VideoID != bigVVideo || page.Items[0].Source != "bigv" {
		t.Fatalf("第 1 条应为大 V 的视频且来源为 bigv, 实际 %+v", page.Items[0])
	}
	if page.Items[1].VideoID != normalVideo || page.Items[1].Source != "inbox" {
		t.Fatalf("第 2 条应为普通作者的视频且来源为 inbox, 实际 %+v", page.Items[1])
	}
	if page.FromInbox != 1 || page.FromBigV != 1 {
		t.Fatalf("两路各应贡献 1 条, 实际 inbox=%d bigv=%d", page.FromInbox, page.FromBigV)
	}

	// 步骤 6
	if err := env.svc.TakeDown(ctx, bigVVideo); err != nil {
		t.Fatalf("下架失败: %v", err)
	}
	page, err = env.svc.Timeline(ctx, 1, 0, 10)
	if err != nil {
		t.Fatalf("下架后拉取关注流失败: %v", err)
	}
	if len(page.Items) != 1 || page.Items[0].VideoID != normalVideo {
		t.Fatalf("下架后应只剩普通作者的视频, 实际 %+v", page.Items)
	}
	if page.Filtered != 1 {
		t.Fatalf("应过滤掉 1 条, 实际 %d 条", page.Filtered)
	}
}

// TestIntegrationInactiveUserRebuild 测试不活跃用户回归时的收件箱重建
//
// 【功能点】验证被扩散跳过的僵尸粉丝, 回归时能靠拉模型现场补齐收件箱
// 【测试流程】
// 1. 造一个活跃粉丝和一个僵尸粉丝, 都关注同一个普通作者
// 2. 作者发布两条内容并跑完扩散
// 3. 断言僵尸粉丝的收件箱是空的（扩散时被跳过）
// 4. 对僵尸粉丝执行收件箱重建
// 5. 断言他的时间线恢复到和活跃粉丝一致
func TestIntegrationInactiveUserRebuild(t *testing.T) {
	ctx := context.Background()
	env := newIntegrationEnv(t, 300)

	// 步骤 1
	env.rel.addAuthor(1001, 5000)
	env.rel.addFans(1001, []int64{1}, true)    // 活跃粉丝
	env.rel.addFans(1001, []int64{201}, false) // 僵尸粉丝

	// 步骤 2
	first, _ := env.publishAndApprove(t, 1001, "第一条")
	env.drainFanout(t)
	second, _ := env.publishAndApprove(t, 1001, "第二条")
	env.drainFanout(t)

	// 步骤 3
	got, err := env.tl.RangeInbox(ctx, 201, 0, 10)
	if err != nil {
		t.Fatalf("读取收件箱失败: %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("僵尸粉丝的收件箱应为空, 实际 %v", got)
	}

	// 步骤 4
	res, err := env.svc.RebuildInbox(ctx, 201)
	if err != nil {
		t.Fatalf("重建失败: %v", err)
	}
	if res.Authors != 1 || res.Videos != 2 {
		t.Fatalf("应回源 1 个作者的 2 条内容, 实际 authors=%d videos=%d", res.Authors, res.Videos)
	}

	// 步骤 5
	page, err := env.svc.Timeline(ctx, 201, 0, 10)
	if err != nil {
		t.Fatalf("重建后拉取时间线失败: %v", err)
	}
	if len(page.Items) != 2 || page.Items[0].VideoID != second || page.Items[1].VideoID != first {
		t.Fatalf("重建后应能刷到两条内容且倒序, 实际 %+v", page.Items)
	}
}

// TestIntegrationInboxTrimUnderRealScript 测试真实脚本下的收件箱裁剪
//
// 【功能点】验证扩散写入时的长度裁剪确实生效, 收件箱不会无限膨胀成大 Key
// 【测试流程】
// 1. 把收件箱上限设为 2
// 2. 同一个作者连续发布并扩散 4 条视频
// 3. 断言粉丝的收件箱只保留最新的 2 条
func TestIntegrationInboxTrimUnderRealScript(t *testing.T) {
	ctx := context.Background()

	// 步骤 1
	env := newIntegrationEnv(t, 2)
	env.rel.addAuthor(1001, 100)
	env.rel.addFans(1001, []int64{1}, true)

	// 步骤 2
	published := make([]int64, 0, 4)
	for i := 0; i < 4; i++ {
		id, _ := env.publishAndApprove(t, 1001, "视频")
		published = append(published, id)
		env.drainFanout(t)
	}

	// 步骤 3
	got, err := env.tl.RangeInbox(ctx, 1, 0, 10)
	if err != nil {
		t.Fatalf("读取收件箱失败: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("收件箱应被裁剪到 2 条, 实际 %d 条", len(got))
	}
	if got[0] != published[3] || got[1] != published[2] {
		t.Fatalf("应保留最新的两条 %v, 实际 %v", published[2:], got)
	}
}
