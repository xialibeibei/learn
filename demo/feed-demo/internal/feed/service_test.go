// Package feed 关注流服务测试
//
// ==================== 测试说明 ====================
// 本文件用内存版存储验证推拉结合的编排逻辑, 不依赖 Redis 与 MySQL。
//
// 测试覆盖内容：
// 1. 普通作者审核通过后创建扩散任务（走推）
// 2. 大 V 审核通过后跳过扩散（走拉）
// 3. 重复审核被状态机拦截
// 4. 时间线归并两路内容并按发布时间倒序
// 5. 同一视频同时出现在两路时的去重
// 6. 已下架内容的读时过滤, 且不影响翻页游标
// 7. 游标翻页不重不漏
// 8. 关注普通作者时回补历史内容
// 9. 关注大 V 时不回补
// 10. 发布时的入参与作者存在性校验
//
// 运行测试：go test -v ./internal/feed/...
// ==================================================
package feed

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"

	"feed-demo/internal/idgen"
	"feed-demo/internal/model"
)

// testEnv 把服务和它的内存依赖打包在一起, 方便测试里直接断言存储状态。
type testEnv struct {
	svc  *Service
	tl   *fakeTimeline
	rel  *fakeRelation
	vid  *fakeVideos
	task *fakeTasks
}

// newTestEnv 创建一套内存版的服务环境。
func newTestEnv(t *testing.T, opt Options) *testEnv {
	t.Helper()

	if opt.PageSize == 0 {
		opt.PageSize = 20
	}
	if opt.MaxBigVPerRead == 0 {
		opt.MaxBigVPerRead = 50
	}

	env := &testEnv{
		tl:   newFakeTimeline(),
		rel:  newFakeRelation(),
		vid:  newFakeVideos(),
		task: newFakeTasks(),
	}
	ids, err := idgen.New(1)
	if err != nil {
		t.Fatalf("创建 ID 生成器失败: %v", err)
	}
	// 测试里把日志丢弃, 避免刷屏
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	svc, err := NewService(env.tl, env.rel, env.vid, env.task, ids, opt, logger)
	if err != nil {
		t.Fatalf("创建服务失败: %v", err)
	}
	env.svc = svc
	return env
}

// seedVideo 直接往内存里塞一条指定状态的视频, 跳过发布流程。
func (e *testEnv) seedVideo(t *testing.T, videoID, authorID int64, status int) {
	t.Helper()

	err := e.vid.Create(context.Background(), &model.Video{
		ID: videoID, AuthorID: authorID, Title: "t", Status: status, Visibility: model.VisibilityPublic,
	})
	if err != nil {
		t.Fatalf("写入视频失败: %v", err)
	}
}

// TestApproveNormalAuthorCreatesFanoutTask 测试普通作者走写扩散
//
// 【功能点】验证粉丝数低于阈值的作者审核通过后会创建扩散任务
// 【测试流程】
// 1. 注册一个粉丝数远低于阈值的作者
// 2. 发布并审核通过
// 3. 断言未被判定为大 V, 且已创建扩散任务
// 4. 断言作者发件箱也写入了这条内容（回补路径依赖它）
func TestApproveNormalAuthorCreatesFanoutTask(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, Options{BigVFansThreshold: 10000})

	// 步骤 1
	env.rel.addAuthor(1001, 500)

	// 步骤 2
	v, err := env.svc.Publish(ctx, 1001, "普通作者的视频")
	if err != nil {
		t.Fatalf("发布失败: %v", err)
	}
	res, err := env.svc.Approve(ctx, v.ID)
	if err != nil {
		t.Fatalf("审核失败: %v", err)
	}

	// 步骤 3
	if res.BigV {
		t.Fatal("粉丝数 500 不应被判定为大 V")
	}
	if !res.FanoutTaskCreated {
		t.Fatal("普通作者应当创建扩散任务")
	}
	if _, err := env.task.GetByVideoID(ctx, v.ID); err != nil {
		t.Fatalf("扩散任务应当存在: %v", err)
	}

	// 步骤 4
	out, err := env.tl.RangeOutboxBatch(ctx, []int64{1001}, 0, 10)
	if err != nil {
		t.Fatalf("读取发件箱失败: %v", err)
	}
	if len(out[1001]) != 1 || out[1001][0] != v.ID {
		t.Fatalf("发件箱应包含刚发布的视频, 实际 %v", out[1001])
	}
}

// TestApproveBigVSkipsFanout 测试大 V 走读扩散
//
// 【功能点】验证粉丝数超过阈值的作者不做写扩散
// 【测试流程】
// 1. 注册一个粉丝数远超阈值的作者
// 2. 发布并审核通过
// 3. 断言被判定为大 V 且没有创建扩散任务
// 4. 断言发件箱仍然写入（读取方要靠它拉取）
func TestApproveBigVSkipsFanout(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, Options{BigVFansThreshold: 10000})

	// 步骤 1
	env.rel.addAuthor(2001, 20_000_000)

	// 步骤 2
	v, err := env.svc.Publish(ctx, 2001, "大 V 的视频")
	if err != nil {
		t.Fatalf("发布失败: %v", err)
	}
	res, err := env.svc.Approve(ctx, v.ID)
	if err != nil {
		t.Fatalf("审核失败: %v", err)
	}

	// 步骤 3
	if !res.BigV {
		t.Fatal("粉丝数 2000 万应被判定为大 V")
	}
	if res.FanoutTaskCreated {
		t.Fatal("大 V 不应创建扩散任务")
	}

	// 步骤 4
	out, err := env.tl.RangeOutboxBatch(ctx, []int64{2001}, 0, 10)
	if err != nil {
		t.Fatalf("读取发件箱失败: %v", err)
	}
	if len(out[2001]) != 1 {
		t.Fatalf("大 V 发件箱应包含刚发布的视频, 实际 %v", out[2001])
	}
}

// TestApproveTwiceConflict 测试重复审核
//
// 【功能点】验证带前置状态的条件更新能挡住重复审核, 避免任务被建两次
// 【测试流程】
// 1. 发布并审核通过
// 2. 再次审核同一条视频
// 3. 断言返回状态冲突错误
func TestApproveTwiceConflict(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, Options{BigVFansThreshold: 10000})
	env.rel.addAuthor(1001, 100)

	// 步骤 1
	v, err := env.svc.Publish(ctx, 1001, "视频")
	if err != nil {
		t.Fatalf("发布失败: %v", err)
	}
	if _, err := env.svc.Approve(ctx, v.ID); err != nil {
		t.Fatalf("首次审核应当成功: %v", err)
	}

	// 步骤 2 与 3
	if _, err := env.svc.Approve(ctx, v.ID); !errors.Is(err, ErrVideoStatusConflict) {
		t.Fatalf("重复审核应返回状态冲突, 实际 %v", err)
	}
}

// TestTimelineMergeTwoPaths 测试两路归并
//
// 【功能点】验证收件箱（推）与大 V 发件箱（拉）的内容被正确归并并倒序
// 【测试流程】
// 1. 收件箱放入普通作者的两条内容
// 2. 大 V 发件箱放入两条内容, 且时间穿插在前者之间
// 3. 拉取时间线
// 4. 断言整体按视频 ID 倒序, 且每条的来源标记正确
func TestTimelineMergeTwoPaths(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, Options{BigVFansThreshold: 10000, PageSize: 10, MaxBigVPerRead: 10})

	env.rel.addAuthor(1001, 100)
	env.rel.addAuthor(2001, 20_000_000)
	env.rel.addFans(2001, []int64{1}, true)

	// 步骤 1: 101 和 103 来自普通作者, 已经被扩散进收件箱
	for _, id := range []int64{101, 103} {
		env.seedVideo(t, id, 1001, model.VideoStatusPublished)
	}
	if _, err := env.tl.PushInboxMulti(ctx, 1, []int64{101, 103}); err != nil {
		t.Fatalf("写入收件箱失败: %v", err)
	}

	// 步骤 2: 102 和 104 来自大 V, 只在发件箱里
	for _, id := range []int64{102, 104} {
		env.seedVideo(t, id, 2001, model.VideoStatusPublished)
		if err := env.tl.PushOutbox(ctx, 2001, id); err != nil {
			t.Fatalf("写入发件箱失败: %v", err)
		}
	}

	// 步骤 3
	page, err := env.svc.Timeline(ctx, 1, 0, 10)
	if err != nil {
		t.Fatalf("拉取时间线失败: %v", err)
	}

	// 步骤 4
	wantIDs := []int64{104, 103, 102, 101}
	wantSrc := []string{model.SourceBigV, model.SourceInbox, model.SourceBigV, model.SourceInbox}
	if len(page.Items) != len(wantIDs) {
		t.Fatalf("应返回 %d 条, 实际 %d 条", len(wantIDs), len(page.Items))
	}
	for i, item := range page.Items {
		if item.VideoID != wantIDs[i] {
			t.Fatalf("第 %d 条应为 %d, 实际 %d", i, wantIDs[i], item.VideoID)
		}
		if item.Source != wantSrc[i] {
			t.Fatalf("第 %d 条来源应为 %s, 实际 %s", i, wantSrc[i], item.Source)
		}
	}
	if page.FromInbox != 2 || page.FromBigV != 2 {
		t.Fatalf("两路各应贡献 2 条, 实际 inbox=%d bigv=%d", page.FromInbox, page.FromBigV)
	}
}

// TestTimelineDedup 测试两路重叠时的去重
//
// 【功能点】验证作者从普通用户涨成大 V 后, 历史内容不会在时间线里出现两次
// 【测试流程】
// 1. 把同一条视频同时放进收件箱和该作者的发件箱
// 2. 把作者的粉丝数改到大 V 阈值以上
// 3. 拉取时间线
// 4. 断言只出现一次, 且来源以收件箱为准
func TestTimelineDedup(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, Options{BigVFansThreshold: 10000, PageSize: 10, MaxBigVPerRead: 10})

	// 步骤 1 与 2
	env.rel.addAuthor(3001, 20_000_000)
	env.rel.addFans(3001, []int64{1}, true)
	env.seedVideo(t, 201, 3001, model.VideoStatusPublished)
	if _, err := env.tl.PushInboxMulti(ctx, 1, []int64{201}); err != nil {
		t.Fatalf("写入收件箱失败: %v", err)
	}
	if err := env.tl.PushOutbox(ctx, 3001, 201); err != nil {
		t.Fatalf("写入发件箱失败: %v", err)
	}

	// 步骤 3
	page, err := env.svc.Timeline(ctx, 1, 0, 10)
	if err != nil {
		t.Fatalf("拉取时间线失败: %v", err)
	}

	// 步骤 4
	if len(page.Items) != 1 {
		t.Fatalf("同一条视频应只出现一次, 实际 %d 条", len(page.Items))
	}
	if page.Items[0].Source != model.SourceInbox {
		t.Fatalf("重叠时应以收件箱为准, 实际来源 %s", page.Items[0].Source)
	}
}

// TestTimelineFilterDeleted 测试读时过滤与游标的关系
//
// 【功能点】验证下架内容被过滤掉, 但游标仍按候选集推进, 不会漏读后续内容
// 【测试流程】
// 1. 收件箱放入 4 条内容, 其中第 2 新的一条被下架
// 2. 每页取 2 条
// 3. 断言首页只返回 1 条（另一条被过滤）
// 4. 断言游标指向候选集的第 2 条, 用它翻页能取到剩下的内容且不重复
func TestTimelineFilterDeleted(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, Options{BigVFansThreshold: 10000, PageSize: 2, MaxBigVPerRead: 10})
	env.rel.addAuthor(1001, 100)

	// 步骤 1
	for _, id := range []int64{301, 302, 303, 304} {
		env.seedVideo(t, id, 1001, model.VideoStatusPublished)
	}
	if _, err := env.tl.PushInboxMulti(ctx, 1, []int64{301, 302, 303, 304}); err != nil {
		t.Fatalf("写入收件箱失败: %v", err)
	}
	if err := env.svc.TakeDown(ctx, 303); err != nil {
		t.Fatalf("下架失败: %v", err)
	}

	// 步骤 2 与 3
	page, err := env.svc.Timeline(ctx, 1, 0, 2)
	if err != nil {
		t.Fatalf("拉取首页失败: %v", err)
	}
	if len(page.Items) != 1 || page.Items[0].VideoID != 304 {
		t.Fatalf("首页应只剩 304, 实际 %+v", page.Items)
	}
	if page.Filtered != 1 {
		t.Fatalf("应过滤掉 1 条, 实际 %d 条", page.Filtered)
	}

	// 步骤 4: 游标必须是候选集的第 2 条(303), 而不是过滤后的最后一条(304),
	// 否则用 304 当游标翻页会把 303 再取一次
	if page.NextCursor != 303 {
		t.Fatalf("游标应为候选集第 2 条 303, 实际 %d", page.NextCursor)
	}
	next, err := env.svc.Timeline(ctx, 1, page.NextCursor, 2)
	if err != nil {
		t.Fatalf("拉取第二页失败: %v", err)
	}
	if len(next.Items) != 2 || next.Items[0].VideoID != 302 || next.Items[1].VideoID != 301 {
		t.Fatalf("第二页应为 302、301, 实际 %+v", next.Items)
	}
}

// TestTimelineCursorPaging 测试游标翻页不重不漏
//
// 【功能点】验证连续翻页能完整、无重复地遍历时间线, 且到底时游标归零
// 【测试流程】
// 1. 收件箱放入 5 条内容
// 2. 每页 2 条, 循环翻到底
// 3. 断言总共取到 5 条且互不重复
// 4. 断言最后一页的游标为 0
func TestTimelineCursorPaging(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, Options{BigVFansThreshold: 10000, PageSize: 2, MaxBigVPerRead: 10})
	env.rel.addAuthor(1001, 100)

	// 步骤 1
	all := []int64{401, 402, 403, 404, 405}
	for _, id := range all {
		env.seedVideo(t, id, 1001, model.VideoStatusPublished)
	}
	if _, err := env.tl.PushInboxMulti(ctx, 1, all); err != nil {
		t.Fatalf("写入收件箱失败: %v", err)
	}

	// 步骤 2
	seen := make(map[int64]bool)
	var cursor int64
	for i := 0; i < 10; i++ {
		page, err := env.svc.Timeline(ctx, 1, cursor, 2)
		if err != nil {
			t.Fatalf("拉取第 %d 页失败: %v", i, err)
		}
		for _, item := range page.Items {
			if seen[item.VideoID] {
				t.Fatalf("视频 %d 被重复返回", item.VideoID)
			}
			seen[item.VideoID] = true
		}
		cursor = page.NextCursor
		if cursor == 0 {
			break
		}
	}

	// 步骤 3 与 4
	if len(seen) != len(all) {
		t.Fatalf("应取到 %d 条, 实际 %d 条", len(all), len(seen))
	}
	if cursor != 0 {
		t.Fatalf("翻到底后游标应为 0, 实际 %d", cursor)
	}
}

// TestFollowBackfillNormalAuthor 测试关注普通作者时的历史回补
//
// 【功能点】验证关注瞬间会把对方最近的内容塞进我的收件箱, 避免关注页空白
// 【测试流程】
// 1. 普通作者已有 3 条已发布内容
// 2. 用户关注他
// 3. 断言回补条数与收件箱内容
func TestFollowBackfillNormalAuthor(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, Options{BigVFansThreshold: 10000, BackfillCount: 20})

	// 步骤 1
	env.rel.addAuthor(1001, 100)
	for _, id := range []int64{501, 502, 503} {
		env.seedVideo(t, id, 1001, model.VideoStatusPublished)
	}

	// 步骤 2
	res, err := env.svc.Follow(ctx, 9, 1001)
	if err != nil {
		t.Fatalf("关注失败: %v", err)
	}

	// 步骤 3
	if res.BigV {
		t.Fatal("普通作者不应被标记为大 V")
	}
	if res.Backfilled != 3 {
		t.Fatalf("应回补 3 条, 实际 %d 条", res.Backfilled)
	}
	got := env.tl.inboxOf(9)
	if len(got) != 3 || got[0] != 503 {
		t.Fatalf("收件箱应含 3 条且最新为 503, 实际 %v", got)
	}
}

// TestFollowBigVNoBackfill 测试关注大 V 时不回补
//
// 【功能点】验证关注大 V 不写收件箱, 因为读取时会实时归并他的发件箱
// 【测试流程】
// 1. 大 V 已有内容
// 2. 用户关注他
// 3. 断言未回补且收件箱为空
func TestFollowBigVNoBackfill(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, Options{BigVFansThreshold: 10000, BackfillCount: 20})

	// 步骤 1
	env.rel.addAuthor(2001, 20_000_000)
	env.seedVideo(t, 601, 2001, model.VideoStatusPublished)

	// 步骤 2
	res, err := env.svc.Follow(ctx, 9, 2001)
	if err != nil {
		t.Fatalf("关注失败: %v", err)
	}

	// 步骤 3
	if !res.BigV {
		t.Fatal("应被标记为大 V")
	}
	if res.Backfilled != 0 {
		t.Fatalf("大 V 不应回补, 实际回补 %d 条", res.Backfilled)
	}
	if got := env.tl.inboxOf(9); len(got) != 0 {
		t.Fatalf("收件箱应为空, 实际 %v", got)
	}
}

// TestPublishValidation 测试发布时的入参与作者校验
//
// 【功能点】验证非法入参和不存在的作者会被拦截, 不会产生脏数据
// 【测试流程】
// 1. 用非法作者 id 发布
// 2. 用空标题发布
// 3. 用不存在的作者发布
func TestPublishValidation(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, Options{BigVFansThreshold: 10000})

	// 步骤 1
	if _, err := env.svc.Publish(ctx, 0, "标题"); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("作者 id 为 0 时应返回参数错误, 实际 %v", err)
	}

	// 步骤 2
	if _, err := env.svc.Publish(ctx, 1001, ""); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("标题为空时应返回参数错误, 实际 %v", err)
	}

	// 步骤 3
	if _, err := env.svc.Publish(ctx, 8888, "标题"); !errors.Is(err, ErrAuthorNotFound) {
		t.Fatalf("作者不存在时应返回作者不存在, 实际 %v", err)
	}
}
