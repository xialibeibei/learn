// Package model 定义跨层共享的领域实体。
//
// 单独抽一层是为了避免 store 与 feed 互相 import: store 只负责把这些实体
// 读出来写进去, feed 负责在它们之上编排业务, 两边都只依赖 model。
package model

import "time"

// 视频状态。
//
// 扩散动作必须挂在「审核通过」而不是「发布」上: 审核未过的内容一旦扩散到
// 几千万个收件箱, 撤回的代价远大于晚推几秒。
const (
	VideoStatusPending   = 0 // 待审核
	VideoStatusPublished = 1 // 已发布(可被分发)
	VideoStatusRejected  = 2 // 审核拒绝
	VideoStatusDeleted   = 3 // 已删除
)

// 可见性。
const (
	VisibilityPublic  = 0 // 公开
	VisibilityFansetc = 1 // 仅粉丝可见
	VisibilityPrivate = 2 // 私密
)

// 扩散任务状态。
const (
	TaskStatusPending = 0 // 待处理
	TaskStatusRunning = 1 // 进行中(已被某个 worker 领取)
	TaskStatusDone    = 2 // 已完成
	TaskStatusFailed  = 3 // 重试耗尽, 需人工介入
)

// Author 是内容作者(也是普通用户)。
type Author struct {
	ID        int64
	Nickname  string
	FansCount int64
	// Active 表示近 30 天是否活跃。扩散时会用它过滤僵尸粉丝:
	// 给半年不登录的用户写收件箱, 既浪费写入也浪费内存。
	Active bool
}

// Video 是一条短视频。
type Video struct {
	ID         int64 // 雪花 ID, 同时充当时间线的排序 score
	AuthorID   int64
	Title      string
	Status     int
	Visibility int
	CreatedAt  time.Time
}

// Visible 判断这条视频当前是否可以出现在时间线里。
//
// 删除、下架、审核拒绝一律靠**读时过滤**处理, 而不是回头去几千万个收件箱里
// 逐个删除 —— 后者的代价高到不可接受。
func (v *Video) Visible() bool {
	return v != nil && v.Status == VideoStatusPublished && v.Visibility != VisibilityPrivate
}

// FanoutTask 是一次写扩散任务。
//
// CursorID 是断点续传的关键: worker 每处理完一批就把已扩散到的 follower_id
// 写回, 进程崩溃后从断点继续, 而不是从头重来。
type FanoutTask struct {
	ID        int64
	VideoID   int64
	AuthorID  int64
	CursorID  int64
	DoneCount int64
	Status    int
	Retry     int
	CreatedAt time.Time
	UpdatedAt time.Time
}

// FeedItem 是时间线上的一条内容。
type FeedItem struct {
	VideoID  int64     `json:"videoId"`
	AuthorID int64     `json:"authorId"`
	Title    string    `json:"title"`
	PushedAt time.Time `json:"pushedAt"`
	// Source 标明这条内容来自哪一路, 便于直观验证推拉结合是否生效:
	// "inbox" 表示来自写扩散的收件箱, "bigv" 表示读取时从大 V 发件箱拉来的
	Source string `json:"source"`
}

// 时间线来源。
const (
	SourceInbox = "inbox"
	SourceBigV  = "bigv"
)
