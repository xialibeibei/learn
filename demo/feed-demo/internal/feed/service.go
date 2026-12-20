// Package feed 实现关注流的推拉结合分发。
//
// 对应文档 short-video-platform.md 第 1 节「发布新视频，如何及时推给订阅者」:
//   - §1.1 三种模型的本质区别   [Service.IsBigV] 的阈值就是那条推拉分界线
//   - §1.2 为什么必须是推拉结合  本包的总取舍, 见下面这段
//   - §1.5 发布链路             [Service.Publish] + [Service.Approve] + fanout.go
//   - §1.6 读取链路：两路归并    [Service.Timeline]
//   - §1.8 容易翻车的边界情况    下架靠读时过滤、新关注要回补, 分散在各方法里
//
// 核心取舍只有一句话:
//
//	粉丝数少的作者走写扩散(推), 发布时把视频 ID 写进每个粉丝的收件箱;
//	粉丝数多的大 V 不扩散(拉), 只写自己的发件箱, 由读取方在拉取时归并。
//
// 纯推模型死在大 V 上: 5000 万粉丝要求 30 秒送达, 等于 166 万 QPS 的写入尖峰。
// 纯拉模型死在读放大上: 关注 2000 人就要发 2000 次查询再归并。
// 推拉结合就是把这两个极端各自的代价都限制在可控范围内。
package feed

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"time"

	"feed-demo/internal/idgen"
	"feed-demo/internal/model"
	"feed-demo/internal/store"
)

// TimelineStore 是时间线存储需要提供的能力。
//
// 用接口而不是直接依赖 *store.Timeline, 是为了让服务层能用内存实现做单测,
// 不必为了跑一个归并逻辑就拉起一套 Redis。
type TimelineStore interface {
	PushOutbox(ctx context.Context, authorID, videoID int64) error
	PushInboxMulti(ctx context.Context, userID int64, videoIDs []int64) (int, error)
	RangeInbox(ctx context.Context, userID, cursor, limit int64) ([]int64, error)
	RangeOutboxBatch(ctx context.Context, authorIDs []int64, cursor, limit int64) (map[int64][]int64, error)
}

// RelationStore 是关系链存储需要提供的能力。
type RelationStore interface {
	GetAuthor(ctx context.Context, id int64) (*model.Author, error)
	ListBigVFollowees(ctx context.Context, userID, fansThreshold, limit int64) ([]int64, error)
	ListNormalFollowees(ctx context.Context, userID, fansThreshold, limit int64) ([]int64, error)
	Follow(ctx context.Context, followerID, followeeID int64) error
	Unfollow(ctx context.Context, followerID, followeeID int64) error
}

// SeenFilter 是已读去重能力, 可选。
//
// 做成可选依赖(而不是必需参数)是因为它属于体验优化: 没有它时间线照常工作,
// 只是用户会反复刷到同一批内容。任何一处实现故障都不该让时间线读不出来。
type SeenFilter interface {
	Filter(ctx context.Context, userID int64, videoIDs []int64) ([]int64, error)
	Mark(ctx context.Context, userID int64, videoIDs []int64) error
}

// VideoStore 是视频元数据存储需要提供的能力。
type VideoStore interface {
	Create(ctx context.Context, v *model.Video) error
	Approve(ctx context.Context, videoID int64) (*model.Video, error)
	Get(ctx context.Context, videoID int64) (*model.Video, error)
	ListByIDs(ctx context.Context, ids []int64) (map[int64]*model.Video, error)
	ListPublishedByAuthor(ctx context.Context, authorID, limit int64) ([]int64, error)
	UpdateStatus(ctx context.Context, videoID int64, status int) error
}

// TaskStore 是扩散任务存储需要提供的能力。
type TaskStore interface {
	Create(ctx context.Context, videoID, authorID int64) error
	GetByVideoID(ctx context.Context, videoID int64) (*model.FanoutTask, error)
}

// Options 是服务的可调参数, 全部来自配置, 不允许硬编码。
type Options struct {
	// BigVFansThreshold 是推拉分界线: 粉丝数 >= 该值的作者不做写扩散
	BigVFansThreshold int64
	// PageSize 是一页时间线的条数
	PageSize int64
	// MaxBigVPerRead 限制单次读取归并多少个大 V 的发件箱, 防止读放大失控
	MaxBigVPerRead int64
	// BackfillCount 是新关注时回补的历史条数
	BackfillCount int64
	// InboxMaxLen 是收件箱保留条数上限, 重建收件箱时按它截断
	InboxMaxLen int64
	// RebuildMaxAuthors 是重建收件箱时最多回源多少个作者的发件箱
	RebuildMaxAuthors int64
	// RebuildPerAuthor 是重建收件箱时每个作者取多少条
	RebuildPerAuthor int64
}

// Service 编排发布、审核、读取与关注四条链路。
type Service struct {
	timeline TimelineStore
	relation RelationStore
	videos   VideoStore
	tasks    TaskStore
	ids      *idgen.Generator
	opt      Options
	logger   *slog.Logger

	// seen 是可选的已读去重能力, 为 nil 时不做过滤
	seen SeenFilter
}

// EnableSeenFilter 开启已读去重。
//
// 单独用一个方法注入而不是塞进构造函数, 是为了让它保持「可插拔」:
// 没有 Redis 的测试环境、或者临时想关掉去重做对照实验时, 不装配即可。
func (s *Service) EnableSeenFilter(seen SeenFilter) error {
	if seen == nil {
		return errors.New("已读去重实现不能为空")
	}
	s.seen = seen
	return nil
}

// NewService 创建服务实例。
func NewService(
	timeline TimelineStore,
	relation RelationStore,
	videos VideoStore,
	tasks TaskStore,
	ids *idgen.Generator,
	opt Options,
	logger *slog.Logger,
) (*Service, error) {
	if timeline == nil || relation == nil || videos == nil || tasks == nil {
		return nil, errors.New("存储依赖不能为空")
	}
	if ids == nil {
		return nil, errors.New("ID 生成器不能为空")
	}
	if opt.PageSize <= 0 || opt.MaxBigVPerRead <= 0 {
		return nil, fmt.Errorf("分页参数非法: pageSize=%d maxBigVPerRead=%d", opt.PageSize, opt.MaxBigVPerRead)
	}
	if logger == nil {
		logger = slog.Default()
	}
	return &Service{
		timeline: timeline,
		relation: relation,
		videos:   videos,
		tasks:    tasks,
		ids:      ids,
		opt:      opt,
		logger:   logger,
	}, nil
}

// IsBigV 判断作者是否走读扩散。
//
// 这条阈值就是文档 §1.1 那张表里「推模型 / 拉模型 / 推拉结合」的分界线,
// 也是 §1.2 全节论证的落点: 纯推死在大 V 的写入尖峰上, 纯拉死在读放大上。
//
// 阈值可以在配置里改, 调到极大就退化成纯推模型, 调到 0 就退化成纯拉模型,
// 便于做对照实验(README 实验二、实验三)。
func (s *Service) IsBigV(fansCount int64) bool {
	return fansCount >= s.opt.BigVFansThreshold
}

// Publish 发布一条视频, 此时只落库, **不做任何分发**。
//
// 对应文档 §1.5 流程图的第一个节点「作者发布视频 -> 视频服务写 t_video」。
// 图里那条「审核通过」的边才触发扩散, 所以本方法到落库为止, 见下面最后一段。
//
// 完整流程:
//  1. 校验作者存在
//  2. 生成雪花 ID(它同时是时间线的排序 score)
//  3. 以「待审核」状态落库
//
// 分发动作刻意留到 Approve: 审核未通过的内容一旦扩散到几千万个收件箱,
// 撤回的代价远大于晚推几秒。
func (s *Service) Publish(ctx context.Context, authorID int64, title string) (*model.Video, error) {
	// 步骤 1
	if authorID <= 0 || title == "" {
		return nil, fmt.Errorf("%w: authorID=%d title=%q", ErrInvalidArgument, authorID, title)
	}
	if _, err := s.relation.GetAuthor(ctx, authorID); err != nil {
		if errors.Is(err, store.ErrAuthorNotFound) {
			return nil, ErrAuthorNotFound
		}
		return nil, err
	}

	// 步骤 2 与 3
	v := &model.Video{
		ID:         s.ids.Next(),
		AuthorID:   authorID,
		Title:      title,
		Status:     model.VideoStatusPending,
		Visibility: model.VisibilityPublic,
		CreatedAt:  time.Now(),
	}
	if err := s.videos.Create(ctx, v); err != nil {
		return nil, err
	}
	s.logger.Info("视频已发布, 等待审核",
		slog.Int64("videoId", v.ID), slog.Int64("authorId", authorID))
	return v, nil
}

// ApproveResult 描述审核通过后的分发决策, 便于外部直观看到走了哪条路。
type ApproveResult struct {
	Video *model.Video `json:"video"`
	// BigV 为 true 表示作者是大 V, 本次不做写扩散
	BigV bool `json:"bigV"`
	// FansCount 是作者当前粉丝数, 与阈值一起决定了 BigV
	FansCount int64 `json:"fansCount"`
	// FanoutTaskCreated 为 true 表示已创建扩散任务, 等待 worker 处理
	FanoutTaskCreated bool `json:"fanoutTaskCreated"`
}

// Approve 审核通过并触发分发。
//
// 对应文档 §1.5 流程图里「审核通过 -> 投递 MQ -> 扩散服务消费 -> 判断是不是大 V」
// 那几个节点, 也是该节表格第一行的硬性要求:
// **扩散动作要挂在审核通过事件上, 不是发布事件上**。
//
// 完整流程:
//  1. 条件更新把视频状态推进到「已发布」, 并发重复调用只有一次能成功
//  2. 无论作者是不是大 V, 都先写自己的发件箱(大 V 靠它被拉取, 普通作者靠它做回补)
//  3. 判定作者类型: 大 V 到此为止, 不做写扩散
//  4. 普通作者创建扩散任务, 交给 worker 异步分批处理
//
// 步骤 2 之所以放在创建任务之前, 是因为发件箱写入失败可以整体重试,
// 而任务一旦创建就会被 worker 领走, 此时发件箱缺失会让回补路径拿不到数据。
func (s *Service) Approve(ctx context.Context, videoID int64) (*ApproveResult, error) {
	if videoID <= 0 {
		return nil, fmt.Errorf("%w: videoID=%d", ErrInvalidArgument, videoID)
	}

	// 步骤 1
	v, err := s.videos.Approve(ctx, videoID)
	switch {
	case errors.Is(err, store.ErrVideoNotFound):
		return nil, ErrVideoNotFound
	case errors.Is(err, store.ErrVideoStatusConflict):
		return nil, ErrVideoStatusConflict
	case err != nil:
		return nil, err
	}

	// 步骤 2
	if err := s.timeline.PushOutbox(ctx, v.AuthorID, v.ID); err != nil {
		return nil, err
	}

	// 步骤 3
	author, err := s.relation.GetAuthor(ctx, v.AuthorID)
	if err != nil {
		return nil, err
	}
	result := &ApproveResult{Video: v, FansCount: author.FansCount, BigV: s.IsBigV(author.FansCount)}
	if result.BigV {
		s.logger.Info("大 V 发布, 跳过写扩散, 由读取方归并发件箱",
			slog.Int64("videoId", v.ID),
			slog.Int64("authorId", v.AuthorID),
			slog.Int64("fansCount", author.FansCount))
		return result, nil
	}

	// 步骤 4
	err = s.tasks.Create(ctx, v.ID, v.AuthorID)
	if err != nil && !errors.Is(err, store.ErrDuplicateTask) {
		return nil, err
	}
	result.FanoutTaskCreated = true
	s.logger.Info("已创建扩散任务",
		slog.Int64("videoId", v.ID),
		slog.Int64("authorId", v.AuthorID),
		slog.Int64("fansCount", author.FansCount))
	return result, nil
}

// TimelinePage 是一页关注流。
type TimelinePage struct {
	Items []model.FeedItem `json:"items"`
	// NextCursor 是下一页的游标, 0 表示没有更多。
	// 游标就是本页最后一条候选内容的视频 ID, 下一页取 ID 严格更小的内容。
	NextCursor int64 `json:"nextCursor"`
	// 下面几个字段是为了让推拉结合的效果可观测, 生产环境应打成指标而非返回给客户端
	FromInbox int `json:"fromInbox"`
	FromBigV  int `json:"fromBigV"`
	// Filtered 是因为下架/审核未过/私密而被读时过滤掉的条数
	Filtered int `json:"filtered"`
	// SeenFiltered 是因为用户近期已经刷到过而被去重掉的条数
	SeenFiltered int `json:"seenFiltered"`
}

// Timeline 读取用户的关注流, 这是推拉结合的归并点。
//
// 对应文档 §1.6「读取链路：两路归并」的整张时序图, 下面 7 个步骤是它的展开。
// 图里没画、但该节正文强调的两条也在这里:
//   - **翻页必须用游标, 不能用 offset**   步骤 4 确定游标
//   - 已读去重(近期曝光集合)              步骤 5 与步骤 7
//
// 另外步骤 6 的读时过滤是 §1.8 边界情况表的落点: 视频下架、审核打回、私密,
// 一律不去几千万个收件箱里删, 而是读的时候按元数据状态滤掉。
//
// 完整流程:
//  1. 读收件箱(推的那一路), 一次范围查询拿到普通作者的内容
//  2. 查「我关注的大 V」并批量读他们的发件箱(拉的那一路)
//  3. 归并去重: 按视频 ID 倒序排列, 同一视频以收件箱那份为准
//  4. 截断到一页, **在截断之后确定游标**
//  5. 剔除用户近期已经刷到过的内容
//  6. 批量回查元数据, 过滤掉已删除、审核未过、私密的内容
//  7. 记录本次曝光, 下次刷新时这些内容不再出现
//
// 步骤 4 与后面几步的顺序很关键: 所有过滤都必须发生在游标确定之后。
// 如果先过滤再取最后一条当游标, 被过滤掉的内容就会被永久跳过,
// 用户下拉时会莫名其妙地漏掉一段内容。
func (s *Service) Timeline(ctx context.Context, userID, cursor, limit int64) (*TimelinePage, error) {
	if userID <= 0 {
		return nil, fmt.Errorf("%w: userID=%d", ErrInvalidArgument, userID)
	}
	if limit <= 0 || limit > s.opt.PageSize {
		limit = s.opt.PageSize
	}

	// 步骤 1
	inboxIDs, err := s.timeline.RangeInbox(ctx, userID, cursor, limit)
	if err != nil {
		return nil, err
	}

	// 步骤 2
	bigVs, err := s.relation.ListBigVFollowees(ctx, userID, s.opt.BigVFansThreshold, s.opt.MaxBigVPerRead)
	if err != nil {
		return nil, err
	}
	bigVFeeds, err := s.timeline.RangeOutboxBatch(ctx, bigVs, cursor, limit)
	if err != nil {
		return nil, err
	}

	// 步骤 3
	candidates, anyPathFull := mergeCandidates(inboxIDs, bigVFeeds, limit)

	// 步骤 4
	page := &TimelinePage{}
	if int64(len(candidates)) > limit {
		candidates = candidates[:limit]
		anyPathFull = true
	}
	if len(candidates) > 0 && anyPathFull {
		page.NextCursor = candidates[len(candidates)-1].videoID
	}

	// 步骤 5
	unseen, seenFiltered := s.filterSeen(ctx, userID, candidates)
	page.SeenFiltered = seenFiltered

	// 步骤 6
	items, filtered, err := s.hydrate(ctx, unseen)
	if err != nil {
		return nil, err
	}
	page.Items = items
	page.Filtered = filtered
	for _, item := range items {
		if item.Source == model.SourceInbox {
			page.FromInbox++
		} else {
			page.FromBigV++
		}
	}

	// 步骤 7
	s.markSeen(ctx, userID, items)
	return page, nil
}

// filterSeen 剔除用户近期已经刷到过的内容, 返回剩余候选与被剔除的条数。
//
// 未启用去重或调用失败时原样返回: 这个能力失效只会让用户多看到重复内容,
// 不该让整个时间线读不出来。
func (s *Service) filterSeen(ctx context.Context, userID int64, candidates []candidate) ([]candidate, int) {
	if s.seen == nil || len(candidates) == 0 {
		return candidates, 0
	}

	ids := make([]int64, 0, len(candidates))
	for _, c := range candidates {
		ids = append(ids, c.videoID)
	}
	unseenIDs, err := s.seen.Filter(ctx, userID, ids)
	if err != nil {
		s.logger.Warn("已读去重失败, 本次不过滤",
			slog.Int64("userId", userID), slog.String("err", err.Error()))
		return candidates, 0
	}

	keep := make(map[int64]struct{}, len(unseenIDs))
	for _, id := range unseenIDs {
		keep[id] = struct{}{}
	}
	res := make([]candidate, 0, len(unseenIDs))
	for _, c := range candidates {
		if _, ok := keep[c.videoID]; ok {
			res = append(res, c)
		}
	}
	return res, len(candidates) - len(res)
}

// markSeen 记录本次真正返回给用户的内容。
//
// 只标记最终展示出来的条目, 不标记被状态过滤掉的:
// 一条视频今天下架、明天恢复, 用户理应还能刷到它。
func (s *Service) markSeen(ctx context.Context, userID int64, items []model.FeedItem) {
	if s.seen == nil || len(items) == 0 {
		return
	}

	ids := make([]int64, 0, len(items))
	for _, item := range items {
		ids = append(ids, item.VideoID)
	}
	if err := s.seen.Mark(ctx, userID, ids); err != nil {
		s.logger.Warn("记录曝光失败, 用户可能重复刷到这批内容",
			slog.Int64("userId", userID), slog.String("err", err.Error()))
	}
}

// candidate 是归并前的候选项, 只带 ID 和来源。
type candidate struct {
	videoID int64
	source  string
}

// mergeCandidates 归并两路时间线并去重, 返回按视频 ID 倒序排列的候选集。
//
// 第二个返回值表示是否有任意一路「读满了」——只要有一路读满, 就说明后面还有
// 内容, 需要给出下一页游标; 全部没读满则说明到底了。
//
// 去重是必需的, 而且是个真实存在的场景: 一个作者从普通用户涨成大 V 之后,
// 他早期的视频还留在粉丝的收件箱里, 而新的读取路径又会去拉他的发件箱,
// 同一条视频就会从两路同时出现。这里以收件箱那一份为准。
func mergeCandidates(inboxIDs []int64, bigVFeeds map[int64][]int64, limit int64) ([]candidate, bool) {
	seen := make(map[int64]struct{}, len(inboxIDs)*2)
	candidates := make([]candidate, 0, len(inboxIDs)*2)

	for _, id := range inboxIDs {
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		candidates = append(candidates, candidate{videoID: id, source: model.SourceInbox})
	}

	anyPathFull := int64(len(inboxIDs)) >= limit
	for _, ids := range bigVFeeds {
		if int64(len(ids)) >= limit {
			anyPathFull = true
		}
		for _, id := range ids {
			if _, ok := seen[id]; ok {
				continue
			}
			seen[id] = struct{}{}
			candidates = append(candidates, candidate{videoID: id, source: model.SourceBigV})
		}
	}

	// 雪花 ID 单调递增, 直接按 ID 倒序就是按发布时间倒序
	sort.Slice(candidates, func(i, j int) bool {
		return candidates[i].videoID > candidates[j].videoID
	})
	return candidates, anyPathFull
}

// hydrate 批量回查元数据并做读时过滤, 返回可展示的条目与被过滤的数量。
//
// 删除、下架、审核打回、私密一律在这里拦掉。
// 反过来做(去几千万个收件箱里逐条删除)成本高到不可接受, 而且删不干净。
func (s *Service) hydrate(ctx context.Context, candidates []candidate) ([]model.FeedItem, int, error) {
	items := make([]model.FeedItem, 0, len(candidates))
	if len(candidates) == 0 {
		return items, 0, nil
	}

	ids := make([]int64, 0, len(candidates))
	for _, c := range candidates {
		ids = append(ids, c.videoID)
	}
	metas, err := s.videos.ListByIDs(ctx, ids)
	if err != nil {
		return nil, 0, err
	}

	filtered := 0
	for _, c := range candidates {
		v := metas[c.videoID]
		if !v.Visible() {
			filtered++
			continue
		}
		items = append(items, model.FeedItem{
			VideoID:  v.ID,
			AuthorID: v.AuthorID,
			Title:    v.Title,
			PushedAt: idgen.TimeOf(v.ID),
			Source:   c.source,
		})
	}
	return items, filtered, nil
}

// FollowResult 描述关注操作的结果。
type FollowResult struct {
	// Backfilled 是本次回补进收件箱的历史内容条数
	Backfilled int `json:"backfilled"`
	// BigV 为 true 表示对方是大 V, 不需要回补(读取时会实时拉他的发件箱)
	BigV bool `json:"bigV"`
}

// Follow 关注某人, 并把对方最近的内容回补进我的收件箱。
//
// 对应文档 §1.8 边界情况表的「新关注」一行:
// 「关注瞬间把对方最近 20 条塞进我的收件箱(回补), 否则关注完刷不到任何内容」。
//
// 完整流程:
//  1. 建立关注关系(同时写关注表、粉丝表、粉丝数)
//  2. 对方是大 V 则直接返回: 读取时会实时归并他的发件箱, 回补纯属浪费
//  3. 普通作者则取他最近 N 条已发布内容, 一次性写入我的收件箱
//
// 没有步骤 3 的话, 用户关注完点进关注 Tab 是一片空白, 得等对方下次发视频
// 才有东西看 —— 这是写扩散模型必须补上的一课。
func (s *Service) Follow(ctx context.Context, followerID, followeeID int64) (*FollowResult, error) {
	if followerID <= 0 || followeeID <= 0 || followerID == followeeID {
		return nil, fmt.Errorf("%w: follower=%d followee=%d", ErrInvalidArgument, followerID, followeeID)
	}

	// 步骤 1
	author, err := s.relation.GetAuthor(ctx, followeeID)
	if err != nil {
		if errors.Is(err, store.ErrAuthorNotFound) {
			return nil, ErrAuthorNotFound
		}
		return nil, err
	}
	if err := s.relation.Follow(ctx, followerID, followeeID); err != nil {
		if errors.Is(err, store.ErrAlreadyFollowed) {
			return nil, ErrAlreadyFollowed
		}
		return nil, err
	}

	// 步骤 2
	// 注意用关注前的粉丝数判断即可: 差一个粉丝不会改变大 V 与否的结论
	if s.IsBigV(author.FansCount) {
		return &FollowResult{BigV: true}, nil
	}

	// 步骤 3
	if s.opt.BackfillCount <= 0 {
		return &FollowResult{}, nil
	}
	videoIDs, err := s.videos.ListPublishedByAuthor(ctx, followeeID, s.opt.BackfillCount)
	if err != nil {
		return nil, err
	}
	n, err := s.timeline.PushInboxMulti(ctx, followerID, videoIDs)
	if err != nil {
		// 回补失败不该让关注本身失败: 关系已经建立, 后续新内容照常扩散,
		// 只是历史内容暂时缺失, 属于可接受的降级
		s.logger.Warn("关注成功但历史内容回补失败",
			slog.Int64("follower", followerID),
			slog.Int64("followee", followeeID),
			slog.String("err", err.Error()))
		return &FollowResult{Backfilled: n}, nil
	}
	return &FollowResult{Backfilled: n}, nil
}

// RebuildResult 描述一次收件箱重建的结果。
type RebuildResult struct {
	// Authors 是本次回源了多少个普通作者的发件箱
	Authors int `json:"authors"`
	// Videos 是写回收件箱的内容条数
	Videos int `json:"videos"`
}

// RebuildInbox 用拉模型现场重建用户的收件箱。
//
// 两种场景都需要它:
//  1. 长期不活跃的用户不会被写扩散(见扩散时的活跃过滤), 回归登录时收件箱是空的
//  2. 收件箱是缓存型数据, 被 LRU 淘汰后需要重建
//
// 完整流程:
//  1. 取我关注的普通作者(大 V 不在此列, 读取时本来就会实时归并他们的发件箱)
//  2. 批量读这些作者的发件箱
//  3. 归并去重后按发布时间倒序, 截断到收件箱容量
//  4. 一次性写回我的收件箱
//
// 这就是「推拉结合」里那个常被忽略的第三态: 平时用推, 缺数据时临时切到拉,
// 补完再回到推。有了它, 扩散时才敢放心地跳过不活跃用户。
func (s *Service) RebuildInbox(ctx context.Context, userID int64) (*RebuildResult, error) {
	if userID <= 0 {
		return nil, fmt.Errorf("%w: userID=%d", ErrInvalidArgument, userID)
	}

	// 步骤 1
	authors, err := s.relation.ListNormalFollowees(ctx, userID, s.opt.BigVFansThreshold, s.opt.RebuildMaxAuthors)
	if err != nil {
		return nil, err
	}
	if len(authors) == 0 {
		return &RebuildResult{}, nil
	}

	// 步骤 2
	feeds, err := s.timeline.RangeOutboxBatch(ctx, authors, 0, s.opt.RebuildPerAuthor)
	if err != nil {
		return nil, err
	}

	// 步骤 3
	seen := make(map[int64]struct{})
	ids := make([]int64, 0, len(authors)*int(s.opt.RebuildPerAuthor))
	for _, list := range feeds {
		for _, id := range list {
			if _, ok := seen[id]; ok {
				continue
			}
			seen[id] = struct{}{}
			ids = append(ids, id)
		}
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] > ids[j] })
	if s.opt.InboxMaxLen > 0 && int64(len(ids)) > s.opt.InboxMaxLen {
		ids = ids[:s.opt.InboxMaxLen]
	}

	// 步骤 4
	n, err := s.timeline.PushInboxMulti(ctx, userID, ids)
	if err != nil {
		return nil, err
	}
	s.logger.Info("收件箱已重建",
		slog.Int64("userId", userID),
		slog.Int("authors", len(authors)),
		slog.Int("videos", n))
	return &RebuildResult{Authors: len(authors), Videos: n}, nil
}

// Unfollow 取消关注。
//
// 只删关系, 不清理收件箱里已经推过去的历史内容 —— 那样做的代价远大于收益。
// 需要严格过滤的场景(比如拉黑)应当在读取阶段处理。
func (s *Service) Unfollow(ctx context.Context, followerID, followeeID int64) error {
	if followerID <= 0 || followeeID <= 0 {
		return fmt.Errorf("%w: follower=%d followee=%d", ErrInvalidArgument, followerID, followeeID)
	}
	return s.relation.Unfollow(ctx, followerID, followeeID)
}

// TakeDown 下架视频, 用于演示「删除只改元数据, 靠读时过滤生效」。
//
// 对应文档 §1.8 边界情况表的第一行:
// 「视频被删除/下架 -> **不要**去几千万个收件箱里删, 读取时用视频状态过滤, 惰性清理」。
func (s *Service) TakeDown(ctx context.Context, videoID int64) error {
	if videoID <= 0 {
		return fmt.Errorf("%w: videoID=%d", ErrInvalidArgument, videoID)
	}
	if err := s.videos.UpdateStatus(ctx, videoID, model.VideoStatusDeleted); err != nil {
		if errors.Is(err, store.ErrVideoNotFound) {
			return ErrVideoNotFound
		}
		return err
	}
	s.logger.Info("视频已下架, 收件箱不做清理, 由读时过滤生效", slog.Int64("videoId", videoID))
	return nil
}

// FanoutProgress 查询某条视频的扩散进度, 用于观测「及时性」。
func (s *Service) FanoutProgress(ctx context.Context, videoID int64) (*model.FanoutTask, error) {
	t, err := s.tasks.GetByVideoID(ctx, videoID)
	if errors.Is(err, store.ErrTaskNotFound) {
		return nil, store.ErrTaskNotFound
	}
	return t, err
}

// GetVideo 查询单条视频, 供接口层展示。
func (s *Service) GetVideo(ctx context.Context, videoID int64) (*model.Video, error) {
	v, err := s.videos.Get(ctx, videoID)
	if errors.Is(err, store.ErrVideoNotFound) {
		return nil, ErrVideoNotFound
	}
	return v, err
}
