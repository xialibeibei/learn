// Package api 提供 feed demo 的 HTTP 接口。
//
// 接口刻意做得很薄: 只负责解析入参、调用服务、把业务错误翻译成响应码,
// 所有分发决策都在 feed 包里。
package api

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"feed-demo/internal/feed"
	"feed-demo/internal/store"
)

// Resetter 用于清空时间线, 仅供 demo 反复实验。
type Resetter interface {
	Reset(ctx context.Context) (int, error)
}

// SeenCleaner 用于清空某个用户的曝光记录, 仅供 demo 反复实验。
type SeenCleaner interface {
	Clear(ctx context.Context, userID int64) error
}

// Handler 是 HTTP 处理器。
type Handler struct {
	svc     *feed.Service
	reset   Resetter
	seen    SeenCleaner
	timeout time.Duration
	logger  *slog.Logger
}

// NewHandler 创建处理器。
//
// reset 与 seen 都是可选的运维辅助能力, 传 nil 时对应接口会返回未实现。
func NewHandler(svc *feed.Service, reset Resetter, seen SeenCleaner, timeout time.Duration, logger *slog.Logger) *Handler {
	if logger == nil {
		logger = slog.Default()
	}
	if timeout <= 0 {
		timeout = 3 * time.Second
	}
	return &Handler{svc: svc, reset: reset, seen: seen, timeout: timeout, logger: logger}
}

// Routes 注册路由。
func (h *Handler) Routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", h.health)
	mux.HandleFunc("POST /videos", h.publish)
	mux.HandleFunc("POST /videos/approve", h.approve)
	mux.HandleFunc("POST /videos/takedown", h.takedown)
	mux.HandleFunc("GET /feed", h.timeline)
	mux.HandleFunc("POST /follow", h.follow)
	mux.HandleFunc("POST /unfollow", h.unfollow)
	mux.HandleFunc("GET /fanout/progress", h.fanoutProgress)
	mux.HandleFunc("POST /inbox/rebuild", h.rebuildInbox)
	mux.HandleFunc("POST /admin/reset", h.adminReset)
	mux.HandleFunc("POST /admin/clear-seen", h.adminClearSeen)
	return mux
}

// health 健康检查。
func (h *Handler) health(w http.ResponseWriter, _ *http.Request) {
	writeOK(w, map[string]string{"status": "ok"}, h.logger)
}

// publishRequest 是发布视频的请求体。
type publishRequest struct {
	AuthorID int64  `json:"authorId"`
	Title    string `json:"title"`
}

// publish 发布视频。
//
// POST /videos  {"authorId":1001,"title":"第一条视频"}
//
// 此时只落库、不分发, 需要再调 /videos/approve 才会触发扩散。
func (h *Handler) publish(w http.ResponseWriter, r *http.Request) {
	var req publishRequest
	if !decodeBody(w, r, &req, h.logger) {
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), h.timeout)
	defer cancel()

	v, err := h.svc.Publish(ctx, req.AuthorID, req.Title)
	if err != nil {
		h.writeServiceErr(w, err)
		return
	}
	writeOK(w, v, h.logger)
}

// videoRequest 是只带视频 id 的请求体。
type videoRequest struct {
	VideoID int64 `json:"videoId"`
}

// approve 审核通过并触发分发。
//
// POST /videos/approve  {"videoId":123}
//
// 响应里的 bigV 字段直接告诉你走了哪条路: true 表示不扩散(读时归并),
// false 表示已创建扩散任务。
func (h *Handler) approve(w http.ResponseWriter, r *http.Request) {
	var req videoRequest
	if !decodeBody(w, r, &req, h.logger) {
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), h.timeout)
	defer cancel()

	res, err := h.svc.Approve(ctx, req.VideoID)
	if err != nil {
		h.writeServiceErr(w, err)
		return
	}
	writeOK(w, res, h.logger)
}

// takedown 下架视频, 用于演示「删除只改元数据, 靠读时过滤生效」。
//
// POST /videos/takedown  {"videoId":123}
func (h *Handler) takedown(w http.ResponseWriter, r *http.Request) {
	var req videoRequest
	if !decodeBody(w, r, &req, h.logger) {
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), h.timeout)
	defer cancel()

	if err := h.svc.TakeDown(ctx, req.VideoID); err != nil {
		h.writeServiceErr(w, err)
		return
	}
	writeOK(w, map[string]any{"videoId": req.VideoID}, h.logger)
}

// timeline 拉取关注流。
//
// GET /feed?userId=1&cursor=0&limit=20
//
// cursor 传上一页返回的 nextCursor, 0 表示第一页。
// 响应里的 fromInbox / fromBigV 能直观看出推拉两路各贡献了多少条。
func (h *Handler) timeline(w http.ResponseWriter, r *http.Request) {
	userID, err := queryInt64(r, "userId")
	if err != nil {
		writeErr(w, http.StatusBadRequest, CodeInvalidArgs, err.Error(), h.logger)
		return
	}
	cursor, _ := queryInt64(r, "cursor")
	limit, _ := queryInt64(r, "limit")

	ctx, cancel := context.WithTimeout(r.Context(), h.timeout)
	defer cancel()

	page, err := h.svc.Timeline(ctx, userID, cursor, limit)
	if err != nil {
		h.writeServiceErr(w, err)
		return
	}
	writeOK(w, page, h.logger)
}

// followRequest 是关注/取关的请求体。
type followRequest struct {
	FollowerID int64 `json:"followerId"`
	FolloweeID int64 `json:"followeeId"`
}

// follow 关注某人, 并回补对方的历史内容。
//
// POST /follow  {"followerId":1,"followeeId":1001}
func (h *Handler) follow(w http.ResponseWriter, r *http.Request) {
	var req followRequest
	if !decodeBody(w, r, &req, h.logger) {
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), h.timeout)
	defer cancel()

	res, err := h.svc.Follow(ctx, req.FollowerID, req.FolloweeID)
	if err != nil {
		h.writeServiceErr(w, err)
		return
	}
	writeOK(w, res, h.logger)
}

// unfollow 取消关注。
//
// POST /unfollow  {"followerId":1,"followeeId":1001}
func (h *Handler) unfollow(w http.ResponseWriter, r *http.Request) {
	var req followRequest
	if !decodeBody(w, r, &req, h.logger) {
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), h.timeout)
	defer cancel()

	if err := h.svc.Unfollow(ctx, req.FollowerID, req.FolloweeID); err != nil {
		h.writeServiceErr(w, err)
		return
	}
	writeOK(w, map[string]any{"followeeId": req.FolloweeID}, h.logger)
}

// fanoutProgress 查询扩散进度, 用于观测「及时性」。
//
// GET /fanout/progress?videoId=123
//
// doneCount 是已写入的收件箱数量, cursorId 是断点位置。
// 大 V 的视频查不到任务, 因为它压根不走写扩散。
func (h *Handler) fanoutProgress(w http.ResponseWriter, r *http.Request) {
	videoID, err := queryInt64(r, "videoId")
	if err != nil {
		writeErr(w, http.StatusBadRequest, CodeInvalidArgs, err.Error(), h.logger)
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), h.timeout)
	defer cancel()

	task, err := h.svc.FanoutProgress(ctx, videoID)
	if errors.Is(err, store.ErrTaskNotFound) {
		writeErr(w, http.StatusNotFound, CodeTaskNotFound,
			"没有扩散任务(该视频未审核通过, 或作者是大 V 走的读扩散)", h.logger)
		return
	}
	if err != nil {
		h.writeServiceErr(w, err)
		return
	}
	writeOK(w, task, h.logger)
}

// userRequest 是只带用户 id 的请求体。
type userRequest struct {
	UserID int64 `json:"userId"`
}

// rebuildInbox 用拉模型现场重建用户的收件箱。
//
// POST /inbox/rebuild  {"userId":100005}
//
// 模拟「长期不活跃的用户回归登录」: 这类用户不会被写扩散, 收件箱是空的,
// 登录时重建一次即可恢复正常的推模型体验。收件箱被 LRU 淘汰后同样走这里。
func (h *Handler) rebuildInbox(w http.ResponseWriter, r *http.Request) {
	var req userRequest
	if !decodeBody(w, r, &req, h.logger) {
		return
	}

	// 重建要回源多个作者的发件箱, 比普通读请求慢, 单独给一个更宽松的超时
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()

	res, err := h.svc.RebuildInbox(ctx, req.UserID)
	if err != nil {
		h.writeServiceErr(w, err)
		return
	}
	writeOK(w, res, h.logger)
}

// adminClearSeen 清空某个用户的曝光记录, 便于反复实验已读去重。
//
// POST /admin/clear-seen  {"userId":1}
func (h *Handler) adminClearSeen(w http.ResponseWriter, r *http.Request) {
	if h.seen == nil {
		writeErr(w, http.StatusNotImplemented, CodeInternal, "未启用已读去重", h.logger)
		return
	}

	var req userRequest
	if !decodeBody(w, r, &req, h.logger) {
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), h.timeout)
	defer cancel()

	if err := h.seen.Clear(ctx, req.UserID); err != nil {
		writeErr(w, http.StatusInternalServerError, CodeInternal, err.Error(), h.logger)
		return
	}
	writeOK(w, map[string]any{"userId": req.UserID}, h.logger)
}

// adminReset 清空全部时间线, 便于反复做对照实验。
//
// POST /admin/reset
func (h *Handler) adminReset(w http.ResponseWriter, r *http.Request) {
	if h.reset == nil {
		writeErr(w, http.StatusNotImplemented, CodeInternal, "未配置重置能力", h.logger)
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()

	n, err := h.reset.Reset(ctx)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, CodeInternal, err.Error(), h.logger)
		return
	}
	writeOK(w, map[string]any{"deletedKeys": n}, h.logger)
}

// writeServiceErr 把业务错误翻译成 HTTP 响应。
//
// 这里用 errors.Is 逐个匹配而不是靠字符串判断: 错误在层间传递时会被 %w 包裹,
// 只有 errors.Is 能穿透包装找到根因。
func (h *Handler) writeServiceErr(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, feed.ErrInvalidArgument):
		writeErr(w, http.StatusBadRequest, CodeInvalidArgs, err.Error(), h.logger)
	case errors.Is(err, feed.ErrAuthorNotFound):
		writeErr(w, http.StatusNotFound, CodeAuthorNotFound, err.Error(), h.logger)
	case errors.Is(err, feed.ErrVideoNotFound):
		writeErr(w, http.StatusNotFound, CodeVideoNotFound, err.Error(), h.logger)
	case errors.Is(err, feed.ErrVideoStatusConflict):
		writeErr(w, http.StatusConflict, CodeStatusConflict, "视频状态不允许该操作(可能已审核过)", h.logger)
	case errors.Is(err, feed.ErrAlreadyFollowed):
		writeErr(w, http.StatusConflict, CodeAlreadyFollow, "已经关注过", h.logger)
	default:
		h.logger.Error("请求处理失败", slog.String("err", err.Error()))
		writeErr(w, http.StatusInternalServerError, CodeInternal, "服务内部错误", h.logger)
	}
}

// decodeBody 解析 JSON 请求体, 失败时已经写好响应并返回 false。
func decodeBody(w http.ResponseWriter, r *http.Request, dst any, logger *slog.Logger) bool {
	// 限制请求体大小, 避免超大 body 打爆内存
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	if err := json.NewDecoder(r.Body).Decode(dst); err != nil {
		writeErr(w, http.StatusBadRequest, CodeInvalidArgs, "请求体不是合法 JSON: "+err.Error(), logger)
		return false
	}
	return true
}

// queryInt64 读取并解析 query 参数。
func queryInt64(r *http.Request, key string) (int64, error) {
	raw := r.URL.Query().Get(key)
	if raw == "" {
		return 0, errors.New("缺少参数 " + key)
	}
	v, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return 0, errors.New("参数 " + key + " 必须是整数")
	}
	return v, nil
}
