package feed

import (
	"context"
	"errors"
	"sort"
	"sync"
	"time"

	"feed-demo/internal/model"
	"feed-demo/internal/store"
)

// 本文件提供 feed 包测试用的内存版存储实现。
//
// 用内存假实现而不是 miniredis + sqlmock, 是因为这一层要验证的是**编排逻辑**
// （推拉分层、归并去重、断点续传、失败重试），存储细节已经在 store 包的测试
// 里覆盖过了。假实现还能方便地注入失败, 这是真实存储很难做到的。

// fakeTimeline 是内存版时间线, 同时满足 TimelineStore 与 FanoutTimeline。
type fakeTimeline struct {
	mu     sync.Mutex
	inbox  map[int64][]int64
	outbox map[int64][]int64

	// failBatchAfter > 0 时, 第 failBatchAfter 次批量推送会失败, 用于测试断点续传
	failBatchAfter int
	batchCalls     int
}

// newFakeTimeline 创建内存时间线。
func newFakeTimeline() *fakeTimeline {
	return &fakeTimeline{
		inbox:  make(map[int64][]int64),
		outbox: make(map[int64][]int64),
	}
}

// PushOutbox 写入作者发件箱。
func (f *fakeTimeline) PushOutbox(_ context.Context, authorID, videoID int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.outbox[authorID] = appendUnique(f.outbox[authorID], videoID)
	return nil
}

// PushInboxMulti 把多条内容写入同一个用户的收件箱。
func (f *fakeTimeline) PushInboxMulti(_ context.Context, userID int64, videoIDs []int64) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, id := range videoIDs {
		f.inbox[userID] = appendUnique(f.inbox[userID], id)
	}
	return len(videoIDs), nil
}

// PushInboxBatch 把一条内容批量写入多个用户的收件箱。
func (f *fakeTimeline) PushInboxBatch(_ context.Context, userIDs []int64, videoID int64) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.batchCalls++
	if f.failBatchAfter > 0 && f.batchCalls == f.failBatchAfter {
		return 0, errors.New("模拟 Redis 写入失败")
	}
	for _, uid := range userIDs {
		f.inbox[uid] = appendUnique(f.inbox[uid], videoID)
	}
	return len(userIDs), nil
}

// RangeInbox 按游标倒序读取收件箱。
func (f *fakeTimeline) RangeInbox(_ context.Context, userID, cursor, limit int64) ([]int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return rangeDesc(f.inbox[userID], cursor, limit), nil
}

// RangeOutboxBatch 批量读取多个作者的发件箱。
func (f *fakeTimeline) RangeOutboxBatch(_ context.Context, authorIDs []int64, cursor, limit int64) (map[int64][]int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	res := make(map[int64][]int64, len(authorIDs))
	for _, aid := range authorIDs {
		if ids := rangeDesc(f.outbox[aid], cursor, limit); len(ids) > 0 {
			res[aid] = ids
		}
	}
	return res, nil
}

// inboxOf 返回某个用户收件箱的当前内容, 供断言使用。
func (f *fakeTimeline) inboxOf(userID int64) []int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return rangeDesc(f.inbox[userID], 0, 1000)
}

// appendUnique 追加一个不重复的 id, 模拟 ZADD 的幂等语义。
func appendUnique(list []int64, id int64) []int64 {
	for _, v := range list {
		if v == id {
			return list
		}
	}
	return append(list, id)
}

// rangeDesc 模拟 ZREVRANGEBYSCORE: 倒序返回严格小于 cursor 的前 limit 个 id。
func rangeDesc(list []int64, cursor, limit int64) []int64 {
	sorted := make([]int64, len(list))
	copy(sorted, list)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i] > sorted[j] })

	res := make([]int64, 0, limit)
	for _, id := range sorted {
		if cursor > 0 && id >= cursor {
			continue
		}
		res = append(res, id)
		if int64(len(res)) >= limit {
			break
		}
	}
	return res
}

// fanRow 是内存版粉丝表的一行。
type fanRow struct {
	followerID int64
	active     bool
}

// fakeRelation 是内存版关系链存储。
type fakeRelation struct {
	authors map[int64]*model.Author
	// fans 按 followerID 升序存放, 模拟主键游标翻页
	fans map[int64][]fanRow
	// follows 记录 follower -> followee 集合
	follows map[int64]map[int64]bool
}

// newFakeRelation 创建内存关系链。
func newFakeRelation() *fakeRelation {
	return &fakeRelation{
		authors: make(map[int64]*model.Author),
		fans:    make(map[int64][]fanRow),
		follows: make(map[int64]map[int64]bool),
	}
}

// addAuthor 注册一个作者。
func (f *fakeRelation) addAuthor(id int64, fansCount int64) {
	f.authors[id] = &model.Author{ID: id, Nickname: "u", FansCount: fansCount, Active: true}
}

// addFans 给作者批量添加粉丝, active 决定这批粉丝是否活跃。
func (f *fakeRelation) addFans(authorID int64, ids []int64, active bool) {
	for _, id := range ids {
		f.fans[authorID] = append(f.fans[authorID], fanRow{followerID: id, active: active})
		if f.follows[id] == nil {
			f.follows[id] = make(map[int64]bool)
		}
		f.follows[id][authorID] = true
	}
	sort.Slice(f.fans[authorID], func(i, j int) bool {
		return f.fans[authorID][i].followerID < f.fans[authorID][j].followerID
	})
}

// GetAuthor 查询作者。
func (f *fakeRelation) GetAuthor(_ context.Context, id int64) (*model.Author, error) {
	a, ok := f.authors[id]
	if !ok {
		return nil, store.ErrAuthorNotFound
	}
	return a, nil
}

// ListFansPage 按主键游标分页返回粉丝。
func (f *fakeRelation) ListFansPage(_ context.Context, authorID, afterID, limit int64, onlyActive bool) ([]int64, error) {
	res := make([]int64, 0, limit)
	for _, row := range f.fans[authorID] {
		if row.followerID <= afterID {
			continue
		}
		if onlyActive && !row.active {
			continue
		}
		res = append(res, row.followerID)
		if int64(len(res)) >= limit {
			break
		}
	}
	return res, nil
}

// ListBigVFollowees 返回我关注的、粉丝数超过阈值的作者。
func (f *fakeRelation) ListBigVFollowees(_ context.Context, userID, fansThreshold, limit int64) ([]int64, error) {
	res := make([]int64, 0, limit)
	for followee := range f.follows[userID] {
		a, ok := f.authors[followee]
		if ok && a.FansCount >= fansThreshold {
			res = append(res, followee)
		}
	}
	sort.Slice(res, func(i, j int) bool { return res[i] < res[j] })
	if int64(len(res)) > limit {
		res = res[:limit]
	}
	return res, nil
}

// ListNormalFollowees 返回我关注的、粉丝数低于阈值的普通作者。
func (f *fakeRelation) ListNormalFollowees(_ context.Context, userID, fansThreshold, limit int64) ([]int64, error) {
	res := make([]int64, 0, limit)
	for followee := range f.follows[userID] {
		a, ok := f.authors[followee]
		if ok && a.FansCount < fansThreshold {
			res = append(res, followee)
		}
	}
	sort.Slice(res, func(i, j int) bool { return res[i] < res[j] })
	if int64(len(res)) > limit {
		res = res[:limit]
	}
	return res, nil
}

// Follow 建立关注关系。
func (f *fakeRelation) Follow(_ context.Context, followerID, followeeID int64) error {
	if f.follows[followerID] == nil {
		f.follows[followerID] = make(map[int64]bool)
	}
	if f.follows[followerID][followeeID] {
		return store.ErrAlreadyFollowed
	}
	f.follows[followerID][followeeID] = true
	f.fans[followeeID] = append(f.fans[followeeID], fanRow{followerID: followerID, active: true})
	if a, ok := f.authors[followeeID]; ok {
		a.FansCount++
	}
	return nil
}

// Unfollow 解除关注关系。
func (f *fakeRelation) Unfollow(_ context.Context, followerID, followeeID int64) error {
	delete(f.follows[followerID], followeeID)
	return nil
}

// fakeSeen 是内存版已读去重, 满足 SeenFilter。
type fakeSeen struct {
	mu    sync.Mutex
	marks map[int64]map[int64]struct{}
	// failFilter 为 true 时 Filter 返回错误, 用于验证「去重失效不影响时间线」
	failFilter bool
}

// newFakeSeen 创建内存版已读去重。
func newFakeSeen() *fakeSeen {
	return &fakeSeen{marks: make(map[int64]map[int64]struct{})}
}

// Filter 剔除已标记的内容, 保持原有顺序。
func (f *fakeSeen) Filter(_ context.Context, userID int64, videoIDs []int64) ([]int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	if f.failFilter {
		return nil, errors.New("模拟去重服务故障")
	}
	res := make([]int64, 0, len(videoIDs))
	for _, id := range videoIDs {
		if _, ok := f.marks[userID][id]; !ok {
			res = append(res, id)
		}
	}
	return res, nil
}

// Mark 记录一批内容已被曝光。
func (f *fakeSeen) Mark(_ context.Context, userID int64, videoIDs []int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()

	if f.marks[userID] == nil {
		f.marks[userID] = make(map[int64]struct{})
	}
	for _, id := range videoIDs {
		f.marks[userID][id] = struct{}{}
	}
	return nil
}

// fakeVideos 是内存版视频存储。
type fakeVideos struct {
	mu     sync.Mutex
	videos map[int64]*model.Video
}

// newFakeVideos 创建内存视频存储。
func newFakeVideos() *fakeVideos {
	return &fakeVideos{videos: make(map[int64]*model.Video)}
}

// Create 写入一条视频。
func (f *fakeVideos) Create(_ context.Context, v *model.Video) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	copied := *v
	f.videos[v.ID] = &copied
	return nil
}

// Approve 带前置状态条件地推进到已发布。
func (f *fakeVideos) Approve(_ context.Context, videoID int64) (*model.Video, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	v, ok := f.videos[videoID]
	if !ok {
		return nil, store.ErrVideoNotFound
	}
	if v.Status != model.VideoStatusPending {
		return v, store.ErrVideoStatusConflict
	}
	v.Status = model.VideoStatusPublished
	return v, nil
}

// Get 查询单条视频。
func (f *fakeVideos) Get(_ context.Context, videoID int64) (*model.Video, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	v, ok := f.videos[videoID]
	if !ok {
		return nil, store.ErrVideoNotFound
	}
	return v, nil
}

// ListByIDs 批量查询视频。
func (f *fakeVideos) ListByIDs(_ context.Context, ids []int64) (map[int64]*model.Video, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	res := make(map[int64]*model.Video, len(ids))
	for _, id := range ids {
		if v, ok := f.videos[id]; ok {
			res[id] = v
		}
	}
	return res, nil
}

// ListPublishedByAuthor 倒序返回作者已发布的公开视频。
func (f *fakeVideos) ListPublishedByAuthor(_ context.Context, authorID, limit int64) ([]int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	ids := make([]int64, 0)
	for _, v := range f.videos {
		if v.AuthorID == authorID && v.Status == model.VideoStatusPublished && v.Visibility == model.VisibilityPublic {
			ids = append(ids, v.ID)
		}
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] > ids[j] })
	if int64(len(ids)) > limit {
		ids = ids[:limit]
	}
	return ids, nil
}

// UpdateStatus 直接改状态。
func (f *fakeVideos) UpdateStatus(_ context.Context, videoID int64, status int) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	v, ok := f.videos[videoID]
	if !ok {
		return store.ErrVideoNotFound
	}
	v.Status = status
	return nil
}

// fakeTasks 是内存版扩散任务存储, 同时满足 TaskStore 与 FanoutTasks。
type fakeTasks struct {
	mu     sync.Mutex
	nextID int64
	tasks  []*model.FanoutTask
}

// newFakeTasks 创建内存任务存储。
func newFakeTasks() *fakeTasks {
	return &fakeTasks{}
}

// Create 创建扩散任务, 同一视频只会有一条。
func (f *fakeTasks) Create(_ context.Context, videoID, authorID int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()

	for _, t := range f.tasks {
		if t.VideoID == videoID {
			return store.ErrDuplicateTask
		}
	}
	f.nextID++
	f.tasks = append(f.tasks, &model.FanoutTask{
		ID: f.nextID, VideoID: videoID, AuthorID: authorID, Status: model.TaskStatusPending,
	})
	return nil
}

// Claim 领取一条待处理任务。
func (f *fakeTasks) Claim(_ context.Context, _ time.Duration) (*model.FanoutTask, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	for _, t := range f.tasks {
		if t.Status == model.TaskStatusPending {
			t.Status = model.TaskStatusRunning
			copied := *t
			return &copied, nil
		}
	}
	return nil, store.ErrTaskNotFound
}

// SaveProgress 保存断点。
func (f *fakeTasks) SaveProgress(_ context.Context, taskID, cursorID, doneCount int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()

	if t := f.findLocked(taskID); t != nil {
		t.CursorID = cursorID
		t.DoneCount = doneCount
	}
	return nil
}

// Finish 标记任务完成。
func (f *fakeTasks) Finish(_ context.Context, taskID, doneCount int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()

	if t := f.findLocked(taskID); t != nil {
		t.Status = model.TaskStatusDone
		t.DoneCount = doneCount
	}
	return nil
}

// Fail 处理失败, 返回是否已重试耗尽。
func (f *fakeTasks) Fail(_ context.Context, taskID int64, maxRetry int) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	t := f.findLocked(taskID)
	if t == nil {
		return false, store.ErrTaskNotFound
	}
	t.Retry++
	if t.Retry > maxRetry {
		t.Status = model.TaskStatusFailed
		return true, nil
	}
	t.Status = model.TaskStatusPending
	return false, nil
}

// GetByVideoID 按视频 id 查询任务。
func (f *fakeTasks) GetByVideoID(_ context.Context, videoID int64) (*model.FanoutTask, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	for _, t := range f.tasks {
		if t.VideoID == videoID {
			copied := *t
			return &copied, nil
		}
	}
	return nil, store.ErrTaskNotFound
}

// findLocked 在已持锁的前提下按 id 找任务。
func (f *fakeTasks) findLocked(taskID int64) *model.FanoutTask {
	for _, t := range f.tasks {
		if t.ID == taskID {
			return t
		}
	}
	return nil
}
