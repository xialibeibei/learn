// Package feed 已读去重与收件箱重建测试
//
// ==================== 测试说明 ====================
// 本文件验证两个补齐的能力: 时间线的已读去重, 以及非活跃用户回归时的
// 收件箱现场重建。两者都用内存版存储驱动, 不依赖 Redis 与 MySQL。
//
// 测试覆盖内容：
// 1. 下拉刷新不再重复返回已经刷过的内容
// 2. 去重统计字段正确, 且不影响翻页游标
// 3. 去重服务故障时时间线照常返回（降级而非报错）
// 4. 只标记真正展示出来的内容, 被状态过滤掉的不算曝光
// 5. 未启用去重时行为不变
// 6. 收件箱重建能把关注的普通作者内容拉回来
// 7. 重建时跳过大 V（读取时本来就会实时归并）
// 8. 重建结果按收件箱容量截断
// 9. 没有关注任何人时重建不报错
//
// 运行测试：go test -v ./internal/feed/... -run "Seen|Rebuild"
// ==================================================
package feed

import (
	"context"
	"testing"

	"feed-demo/internal/model"
)

// TestSeenFilterAvoidsRepeat 测试下拉刷新不重复
//
// 【功能点】验证用户刷过的内容不会在下次刷新时再次出现
// 【测试流程】
// 1. 收件箱放入 3 条内容并开启去重
// 2. 第一次从头拉取, 断言 3 条都返回
// 3. 第二次仍从头拉取
// 4. 断言全部被去重掉, 且统计字段正确
func TestSeenFilterAvoidsRepeat(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, Options{BigVFansThreshold: 10000, PageSize: 10, MaxBigVPerRead: 10})
	seen := newFakeSeen()
	if err := env.svc.EnableSeenFilter(seen); err != nil {
		t.Fatalf("开启去重失败: %v", err)
	}

	// 步骤 1
	env.rel.addAuthor(1001, 100)
	ids := []int64{701, 702, 703}
	for _, id := range ids {
		env.seedVideo(t, id, 1001, model.VideoStatusPublished)
	}
	if _, err := env.tl.PushInboxMulti(ctx, 1, ids); err != nil {
		t.Fatalf("写入收件箱失败: %v", err)
	}

	// 步骤 2
	first, err := env.svc.Timeline(ctx, 1, 0, 10)
	if err != nil {
		t.Fatalf("首次拉取失败: %v", err)
	}
	if len(first.Items) != 3 {
		t.Fatalf("首次应返回 3 条, 实际 %d 条", len(first.Items))
	}
	if first.SeenFiltered != 0 {
		t.Fatalf("首次不该有去重, 实际去重 %d 条", first.SeenFiltered)
	}

	// 步骤 3 与 4
	second, err := env.svc.Timeline(ctx, 1, 0, 10)
	if err != nil {
		t.Fatalf("二次拉取失败: %v", err)
	}
	if len(second.Items) != 0 {
		t.Fatalf("二次应全部被去重, 实际返回 %d 条", len(second.Items))
	}
	if second.SeenFiltered != 3 {
		t.Fatalf("应去重 3 条, 实际 %d 条", second.SeenFiltered)
	}
}

// TestSeenFilterKeepsCursor 测试去重不影响翻页游标
//
// 【功能点】验证去重发生在游标确定之后, 不会导致内容被永久跳过
// 【测试流程】
// 1. 收件箱放入 4 条内容, 预先把第 2 新的一条标记为已读
// 2. 每页取 2 条
// 3. 断言首页只返回 1 条, 但游标仍指向候选集第 2 条
// 4. 用该游标翻页, 断言剩余内容完整取到
func TestSeenFilterKeepsCursor(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, Options{BigVFansThreshold: 10000, PageSize: 2, MaxBigVPerRead: 10})
	seen := newFakeSeen()
	if err := env.svc.EnableSeenFilter(seen); err != nil {
		t.Fatalf("开启去重失败: %v", err)
	}

	// 步骤 1
	env.rel.addAuthor(1001, 100)
	ids := []int64{711, 712, 713, 714}
	for _, id := range ids {
		env.seedVideo(t, id, 1001, model.VideoStatusPublished)
	}
	if _, err := env.tl.PushInboxMulti(ctx, 1, ids); err != nil {
		t.Fatalf("写入收件箱失败: %v", err)
	}
	if err := seen.Mark(ctx, 1, []int64{713}); err != nil {
		t.Fatalf("预标记失败: %v", err)
	}

	// 步骤 2 与 3
	page, err := env.svc.Timeline(ctx, 1, 0, 2)
	if err != nil {
		t.Fatalf("首页拉取失败: %v", err)
	}
	if len(page.Items) != 1 || page.Items[0].VideoID != 714 {
		t.Fatalf("首页应只剩 714, 实际 %+v", page.Items)
	}
	if page.NextCursor != 713 {
		t.Fatalf("游标应为候选集第 2 条 713, 实际 %d", page.NextCursor)
	}

	// 步骤 4
	next, err := env.svc.Timeline(ctx, 1, page.NextCursor, 2)
	if err != nil {
		t.Fatalf("第二页拉取失败: %v", err)
	}
	if len(next.Items) != 2 || next.Items[0].VideoID != 712 || next.Items[1].VideoID != 711 {
		t.Fatalf("第二页应为 712、711, 实际 %+v", next.Items)
	}
}

// TestSeenFilterDegradeOnError 测试去重故障时的降级
//
// 【功能点】验证去重服务故障只会让用户多看到重复内容, 不会让时间线读不出来
// 【测试流程】
// 1. 注入必然失败的去重实现
// 2. 拉取时间线
// 3. 断言内容照常返回, 去重计数为 0
func TestSeenFilterDegradeOnError(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, Options{BigVFansThreshold: 10000, PageSize: 10, MaxBigVPerRead: 10})
	seen := newFakeSeen()
	seen.failFilter = true
	if err := env.svc.EnableSeenFilter(seen); err != nil {
		t.Fatalf("开启去重失败: %v", err)
	}

	// 步骤 1 与 2
	env.rel.addAuthor(1001, 100)
	env.seedVideo(t, 721, 1001, model.VideoStatusPublished)
	if _, err := env.tl.PushInboxMulti(ctx, 1, []int64{721}); err != nil {
		t.Fatalf("写入收件箱失败: %v", err)
	}
	page, err := env.svc.Timeline(ctx, 1, 0, 10)
	if err != nil {
		t.Fatalf("去重故障时时间线不应报错: %v", err)
	}

	// 步骤 3
	if len(page.Items) != 1 {
		t.Fatalf("应照常返回 1 条, 实际 %d 条", len(page.Items))
	}
	if page.SeenFiltered != 0 {
		t.Fatalf("故障降级时去重计数应为 0, 实际 %d", page.SeenFiltered)
	}
}

// TestSeenOnlyMarksVisibleItems 测试只标记真正展示的内容
//
// 【功能点】验证被状态过滤掉的内容不算曝光, 恢复后用户还能刷到
// 【测试流程】
// 1. 收件箱放入 2 条, 其中 1 条已下架
// 2. 拉取一次时间线
// 3. 把下架的那条恢复为已发布
// 4. 再次拉取, 断言恢复的那条能被刷到
func TestSeenOnlyMarksVisibleItems(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, Options{BigVFansThreshold: 10000, PageSize: 10, MaxBigVPerRead: 10})
	seen := newFakeSeen()
	if err := env.svc.EnableSeenFilter(seen); err != nil {
		t.Fatalf("开启去重失败: %v", err)
	}

	// 步骤 1
	env.rel.addAuthor(1001, 100)
	env.seedVideo(t, 731, 1001, model.VideoStatusPublished)
	env.seedVideo(t, 732, 1001, model.VideoStatusDeleted)
	if _, err := env.tl.PushInboxMulti(ctx, 1, []int64{731, 732}); err != nil {
		t.Fatalf("写入收件箱失败: %v", err)
	}

	// 步骤 2
	if _, err := env.svc.Timeline(ctx, 1, 0, 10); err != nil {
		t.Fatalf("首次拉取失败: %v", err)
	}

	// 步骤 3
	if err := env.vid.UpdateStatus(ctx, 732, model.VideoStatusPublished); err != nil {
		t.Fatalf("恢复视频失败: %v", err)
	}

	// 步骤 4
	page, err := env.svc.Timeline(ctx, 1, 0, 10)
	if err != nil {
		t.Fatalf("二次拉取失败: %v", err)
	}
	if len(page.Items) != 1 || page.Items[0].VideoID != 732 {
		t.Fatalf("恢复后的 732 应能被刷到, 实际 %+v", page.Items)
	}
}

// TestSeenDisabledByDefault 测试未启用去重时的行为
//
// 【功能点】验证不装配去重时时间线行为与之前完全一致
// 【测试流程】
// 1. 不开启去重
// 2. 连续两次从头拉取
// 3. 断言两次都返回同样的内容
func TestSeenDisabledByDefault(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, Options{BigVFansThreshold: 10000, PageSize: 10, MaxBigVPerRead: 10})

	// 步骤 1
	env.rel.addAuthor(1001, 100)
	env.seedVideo(t, 741, 1001, model.VideoStatusPublished)
	if _, err := env.tl.PushInboxMulti(ctx, 1, []int64{741}); err != nil {
		t.Fatalf("写入收件箱失败: %v", err)
	}

	// 步骤 2 与 3
	for i := 0; i < 2; i++ {
		page, err := env.svc.Timeline(ctx, 1, 0, 10)
		if err != nil {
			t.Fatalf("第 %d 次拉取失败: %v", i+1, err)
		}
		if len(page.Items) != 1 {
			t.Fatalf("第 %d 次应返回 1 条, 实际 %d 条", i+1, len(page.Items))
		}
	}
}

// TestRebuildInboxFromOutboxes 测试收件箱现场重建
//
// 【功能点】验证不活跃用户回归时能把关注的普通作者内容拉回收件箱
// 【测试流程】
// 1. 用户关注两个普通作者, 但收件箱是空的（模拟扩散时被当作僵尸粉丝跳过）
// 2. 两个作者的发件箱各有内容
// 3. 执行重建
// 4. 断言收件箱按发布时间倒序补齐, 且能正常读出时间线
func TestRebuildInboxFromOutboxes(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, Options{
		BigVFansThreshold: 10000, PageSize: 10, MaxBigVPerRead: 10,
		InboxMaxLen: 300, RebuildMaxAuthors: 100, RebuildPerAuthor: 20,
	})

	// 步骤 1 与 2
	env.rel.addAuthor(1001, 100)
	env.rel.addAuthor(1002, 200)
	env.rel.addFans(1001, []int64{5}, false) // 不活跃粉丝, 扩散时被跳过
	env.rel.addFans(1002, []int64{5}, false)
	for _, item := range []struct{ author, video int64 }{
		{1001, 801}, {1001, 803}, {1002, 802}, {1002, 804},
	} {
		env.seedVideo(t, item.video, item.author, model.VideoStatusPublished)
		if err := env.tl.PushOutbox(ctx, item.author, item.video); err != nil {
			t.Fatalf("写入发件箱失败: %v", err)
		}
	}
	if got := env.tl.inboxOf(5); len(got) != 0 {
		t.Fatalf("重建前收件箱应为空, 实际 %v", got)
	}

	// 步骤 3
	res, err := env.svc.RebuildInbox(ctx, 5)
	if err != nil {
		t.Fatalf("重建失败: %v", err)
	}

	// 步骤 4
	if res.Authors != 2 || res.Videos != 4 {
		t.Fatalf("应回源 2 个作者共 4 条内容, 实际 authors=%d videos=%d", res.Authors, res.Videos)
	}
	page, err := env.svc.Timeline(ctx, 5, 0, 10)
	if err != nil {
		t.Fatalf("重建后拉取时间线失败: %v", err)
	}
	want := []int64{804, 803, 802, 801}
	if len(page.Items) != len(want) {
		t.Fatalf("应返回 %d 条, 实际 %d 条", len(want), len(page.Items))
	}
	for i, item := range page.Items {
		if item.VideoID != want[i] {
			t.Fatalf("第 %d 条应为 %d, 实际 %d", i, want[i], item.VideoID)
		}
	}
}

// TestRebuildInboxSkipsBigV 测试重建时跳过大 V
//
// 【功能点】验证大 V 的内容不会被写进收件箱, 因为读取时本来就会实时归并
// 【测试流程】
// 1. 用户同时关注一个普通作者和一个大 V, 两者发件箱都有内容
// 2. 执行重建
// 3. 断言只回源了普通作者, 收件箱里没有大 V 的内容
func TestRebuildInboxSkipsBigV(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, Options{
		BigVFansThreshold: 10000, PageSize: 10, MaxBigVPerRead: 10,
		InboxMaxLen: 300, RebuildMaxAuthors: 100, RebuildPerAuthor: 20,
	})

	// 步骤 1
	env.rel.addAuthor(1001, 100)
	env.rel.addAuthor(2001, 20_000_000)
	env.rel.addFans(1001, []int64{6}, false)
	env.rel.addFans(2001, []int64{6}, false)
	env.seedVideo(t, 811, 1001, model.VideoStatusPublished)
	env.seedVideo(t, 812, 2001, model.VideoStatusPublished)
	if err := env.tl.PushOutbox(ctx, 1001, 811); err != nil {
		t.Fatalf("写入发件箱失败: %v", err)
	}
	if err := env.tl.PushOutbox(ctx, 2001, 812); err != nil {
		t.Fatalf("写入发件箱失败: %v", err)
	}

	// 步骤 2
	res, err := env.svc.RebuildInbox(ctx, 6)
	if err != nil {
		t.Fatalf("重建失败: %v", err)
	}

	// 步骤 3
	if res.Authors != 1 || res.Videos != 1 {
		t.Fatalf("应只回源 1 个普通作者的 1 条内容, 实际 authors=%d videos=%d", res.Authors, res.Videos)
	}
	got := env.tl.inboxOf(6)
	if len(got) != 1 || got[0] != 811 {
		t.Fatalf("收件箱应只含普通作者的 811, 实际 %v", got)
	}
}

// TestRebuildInboxTruncatesToCapacity 测试重建结果按容量截断
//
// 【功能点】验证重建不会一次性把超过收件箱容量的内容全写进去
// 【测试流程】
// 1. 把收件箱容量设为 2, 作者发件箱里有 4 条内容
// 2. 执行重建
// 3. 断言只写回最新的 2 条
func TestRebuildInboxTruncatesToCapacity(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, Options{
		BigVFansThreshold: 10000, PageSize: 10, MaxBigVPerRead: 10,
		InboxMaxLen: 2, RebuildMaxAuthors: 100, RebuildPerAuthor: 20,
	})

	// 步骤 1
	env.rel.addAuthor(1001, 100)
	env.rel.addFans(1001, []int64{7}, false)
	for _, id := range []int64{821, 822, 823, 824} {
		env.seedVideo(t, id, 1001, model.VideoStatusPublished)
		if err := env.tl.PushOutbox(ctx, 1001, id); err != nil {
			t.Fatalf("写入发件箱失败: %v", err)
		}
	}

	// 步骤 2
	res, err := env.svc.RebuildInbox(ctx, 7)
	if err != nil {
		t.Fatalf("重建失败: %v", err)
	}

	// 步骤 3
	if res.Videos != 2 {
		t.Fatalf("应只写回 2 条, 实际 %d 条", res.Videos)
	}
	got := env.tl.inboxOf(7)
	if len(got) != 2 || got[0] != 824 || got[1] != 823 {
		t.Fatalf("应保留最新的 824、823, 实际 %v", got)
	}
}

// TestRebuildInboxWithoutFollowees 测试没有关注任何人的情况
//
// 【功能点】验证空关注列表时重建不报错、不做无谓的写入
// 【测试流程】
// 1. 用户没有关注任何人
// 2. 执行重建
// 3. 断言结果为空且无错误
func TestRebuildInboxWithoutFollowees(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, Options{
		BigVFansThreshold: 10000, PageSize: 10, MaxBigVPerRead: 10,
		InboxMaxLen: 300, RebuildMaxAuthors: 100, RebuildPerAuthor: 20,
	})

	res, err := env.svc.RebuildInbox(ctx, 99)
	if err != nil {
		t.Fatalf("空关注列表时不应报错: %v", err)
	}
	if res.Authors != 0 || res.Videos != 0 {
		t.Fatalf("结果应为空, 实际 authors=%d videos=%d", res.Authors, res.Videos)
	}
}
