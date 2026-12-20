// Package api 提供私信 demo 的 HTTP 接口。
//
// 接口层刻意做得很薄: 只负责解析入参、调用服务、把业务错误翻译成响应码。
//
// 唯一特殊的是 [Handler.connect] —— 它是一条 SSE 长连接, 会一直挂着直到
// 客户端断开, 因此不能套请求超时, 服务端也不能配 WriteTimeout。
package api

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"im-demo/internal/gateway"
	"im-demo/internal/im"
	"im-demo/internal/store"
)

// Resetter 用于清空全部私信数据, 仅供 demo 反复实验。
type Resetter interface {
	Reset(ctx context.Context) error
}

// RouteLookup 用于查询某个用户在路由表里的在线连接。
type RouteLookup interface {
	Lookup(ctx context.Context, userID int64) ([]store.Route, error)
}

// Handler 是 HTTP 处理器。
type Handler struct {
	svc     *im.Service
	gw      *gateway.Gateway
	routes  RouteLookup
	reset   Resetter
	timeout time.Duration
	logger  *slog.Logger
}

// NewHandler 创建处理器。
//
// reset 是可选的运维辅助能力, 传 nil 时对应接口返回未实现。
func NewHandler(svc *im.Service, gw *gateway.Gateway, routes RouteLookup, reset Resetter, timeout time.Duration, logger *slog.Logger) *Handler {
	if logger == nil {
		logger = slog.Default()
	}
	if timeout <= 0 {
		timeout = 3 * time.Second
	}
	return &Handler{svc: svc, gw: gw, routes: routes, reset: reset, timeout: timeout, logger: logger}
}

// Routes 注册路由。
func (h *Handler) Routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", h.health)
	mux.HandleFunc("GET /connect", h.connect)
	mux.HandleFunc("POST /messages", h.send)
	mux.HandleFunc("POST /messages/recall", h.recall)
	mux.HandleFunc("GET /sync", h.sync)
	mux.HandleFunc("POST /ack/delivery", h.ackDelivery)
	mux.HandleFunc("POST /ack/read", h.ackRead)
	mux.HandleFunc("GET /conversations", h.conversations)
	mux.HandleFunc("GET /history", h.history)
	mux.HandleFunc("GET /online", h.online)
	mux.HandleFunc("POST /admin/reset", h.adminReset)
	return mux
}

// health 健康检查。
func (h *Handler) health(w http.ResponseWriter, _ *http.Request) {
	writeOK(w, map[string]string{"status": "ok"}, h.logger)
}

// connect 建立 SSE 长连接接收推送。
//
// GET /connect?userId=2&deviceId=phone
//
// 可以直接用 curl 观察: curl -N "localhost:8082/connect?userId=2&deviceId=phone"
//
// 连上后收到的第一条事件是 hello, 里面带着服务端当前的 maxSeq。
// 客户端拿它和本地水位一比就知道自己离线期间落后了多少, 该不该立刻 sync。
func (h *Handler) connect(w http.ResponseWriter, r *http.Request) {
	userID, err := queryInt64(r, "userId")
	if err != nil {
		writeErr(w, http.StatusBadRequest, CodeInvalidArgs, err.Error(), h.logger)
		return
	}
	deviceID := r.URL.Query().Get("deviceId")
	if deviceID == "" {
		writeErr(w, http.StatusBadRequest, CodeInvalidArgs, "缺少参数 deviceId, 多端登录靠它区分不同设备", h.logger)
		return
	}

	// 查 maxSeq 要限时, 但长连接本身不能限时, 所以这里单独开一个短 context
	queryCtx, cancel := context.WithTimeout(r.Context(), h.timeout)
	maxSeq, err := h.svc.MaxSeq(queryCtx, userID)
	cancel()
	if err != nil {
		h.writeServiceErr(w, err)
		return
	}

	h.logger.Info("长连接建立",
		slog.Int64("userId", userID), slog.String("deviceId", deviceID), slog.Int64("maxSeq", maxSeq))

	// 用 r.Context(): 客户端断开时它会被取消, 正好作为退出信号
	if err := h.gw.Serve(r.Context(), w, userID, deviceID, maxSeq); err != nil {
		h.logger.Warn("长连接异常结束",
			slog.Int64("userId", userID), slog.String("err", err.Error()))
	}
}

// sendRequest 是发送私信的请求体。
type sendRequest struct {
	SenderID    int64  `json:"senderId"`
	ReceiverID  int64  `json:"receiverId"`
	ClientMsgID string `json:"clientMsgId"`
	MsgType     int    `json:"msgType"`
	Content     string `json:"content"`
}

// send 发送一条私信。
//
// POST /messages  {"senderId":1,"receiverId":2,"clientMsgId":"c-1","content":"在吗"}
//
// 响应就是 Server ACK, 它出现的前提是消息已经**持久化成功**。
// 用同一个 clientMsgId 再发一次, 响应里的 duplicated 会是 true 且 msgId 不变,
// 这就是客户端超时重发时不会把对方刷屏的原因。
func (h *Handler) send(w http.ResponseWriter, r *http.Request) {
	var req sendRequest
	if !decodeBody(w, r, &req, h.logger) {
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), h.timeout)
	defer cancel()

	res, err := h.svc.Send(ctx, im.SendRequest{
		SenderID:    req.SenderID,
		ReceiverID:  req.ReceiverID,
		ClientMsgID: req.ClientMsgID,
		MsgType:     req.MsgType,
		Content:     req.Content,
	})
	if err != nil {
		h.writeServiceErr(w, err)
		return
	}
	writeOK(w, res, h.logger)
}

// recallRequest 是撤回的请求体。
type recallRequest struct {
	OperatorID int64 `json:"operatorId"`
	MsgID      int64 `json:"msgId"`
}

// recall 撤回一条自己发的消息。
//
// POST /messages/recall  {"operatorId":1,"msgId":123}
//
// 原消息只改状态不删除, 同时会发出一条 msgType=9 的撤回通知,
// 由它带着新的 seq 顺着增量通道通知到每一端。
func (h *Handler) recall(w http.ResponseWriter, r *http.Request) {
	var req recallRequest
	if !decodeBody(w, r, &req, h.logger) {
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), h.timeout)
	defer cancel()

	res, err := h.svc.Recall(ctx, req.OperatorID, req.MsgID)
	if err != nil {
		h.writeServiceErr(w, err)
		return
	}
	writeOK(w, res, h.logger)
}

// sync 增量同步。
//
// GET /sync?userId=2&lastSeq=0&limit=50
//
// 这是整套方案里最重要的一个接口: 推送丢了、长连接断了、客户端崩了,
// 全都靠它补齐。客户端应在登录、重连、网络恢复、切回前台这四个时机调用。
func (h *Handler) sync(w http.ResponseWriter, r *http.Request) {
	userID, err := queryInt64(r, "userId")
	if err != nil {
		writeErr(w, http.StatusBadRequest, CodeInvalidArgs, err.Error(), h.logger)
		return
	}
	lastSeq := queryInt64Default(r, "lastSeq", 0)
	limit := queryInt64Default(r, "limit", 0)

	ctx, cancel := context.WithTimeout(r.Context(), h.timeout)
	defer cancel()

	res, err := h.svc.Sync(ctx, userID, lastSeq, limit)
	if err != nil {
		h.writeServiceErr(w, err)
		return
	}
	writeOK(w, res, h.logger)
}

// ackDeliveryRequest 是 Delivery ACK 的请求体。
type ackDeliveryRequest struct {
	UserID int64   `json:"userId"`
	Seqs   []int64 `json:"seqs"`
}

// ackDelivery 上报 Delivery ACK。
//
// POST /ack/delivery  {"userId":2,"seqs":[1,2,3]}
//
// 客户端必须在**写完本地库之后**才调它。收到就回 ACK 的话, 一旦这时崩溃,
// 服务端以为送到了不再重推, 客户端本地又没有, 只能等下次 sync 才补得回来。
func (h *Handler) ackDelivery(w http.ResponseWriter, r *http.Request) {
	var req ackDeliveryRequest
	if !decodeBody(w, r, &req, h.logger) {
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), h.timeout)
	defer cancel()

	n, err := h.svc.AckDelivery(ctx, req.UserID, req.Seqs)
	if err != nil {
		h.writeServiceErr(w, err)
		return
	}
	writeOK(w, map[string]any{"acked": n}, h.logger)
}

// ackReadRequest 是 Read ACK 的请求体。
type ackReadRequest struct {
	UserID         int64  `json:"userId"`
	ConversationID string `json:"conversationId"`
	ReadSeq        int64  `json:"readSeq"`
}

// ackRead 上报已读位点。
//
// POST /ack/read  {"userId":2,"conversationId":"1_2","readSeq":8}
//
// 它同时干两件事: 清掉我这边的未读数, 以及让对方看到「已读」。
func (h *Handler) ackRead(w http.ResponseWriter, r *http.Request) {
	var req ackReadRequest
	if !decodeBody(w, r, &req, h.logger) {
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), h.timeout)
	defer cancel()

	c, err := h.svc.AckRead(ctx, req.UserID, req.ConversationID, req.ReadSeq)
	if err != nil {
		h.writeServiceErr(w, err)
		return
	}
	writeOK(w, c, h.logger)
}

// conversations 拉会话列表。
//
// GET /conversations?userId=2
//
// 未读数是现算的, 不是单独维护的计数器 —— 计数器一旦和消息对不上就再也修不回来。
// 但也不能用 lastSeq - readSeq 相减: seq 按用户分配, 两个位点之间还夹着其他会话
// 的消息, 相减必然偏大, 只能数本会话里 seq 大于 readSeq 的行数。
func (h *Handler) conversations(w http.ResponseWriter, r *http.Request) {
	userID, err := queryInt64(r, "userId")
	if err != nil {
		writeErr(w, http.StatusBadRequest, CodeInvalidArgs, err.Error(), h.logger)
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), h.timeout)
	defer cancel()

	list, err := h.svc.ListConversations(ctx, userID, queryInt64Default(r, "limit", 0))
	if err != nil {
		h.writeServiceErr(w, err)
		return
	}
	writeOK(w, map[string]any{"conversations": list}, h.logger)
}

// history 按会话翻历史消息。
//
// GET /history?userId=2&conversationId=1_2&cursor=0&limit=20
//
// cursor 传上一页最后一条的 seq, 传 0 表示从最新一条开始。
func (h *Handler) history(w http.ResponseWriter, r *http.Request) {
	userID, err := queryInt64(r, "userId")
	if err != nil {
		writeErr(w, http.StatusBadRequest, CodeInvalidArgs, err.Error(), h.logger)
		return
	}
	conversationID := r.URL.Query().Get("conversationId")

	ctx, cancel := context.WithTimeout(r.Context(), h.timeout)
	defer cancel()

	items, err := h.svc.History(ctx, userID, conversationID,
		queryInt64Default(r, "cursor", 0), queryInt64Default(r, "limit", 0))
	if err != nil {
		h.writeServiceErr(w, err)
		return
	}

	var next int64
	if n := len(items); n > 0 {
		next = items[n-1].Seq
	}
	writeOK(w, map[string]any{"items": items, "nextCursor": next}, h.logger)
}

// online 查询某个用户的在线状态, 供实验观察用。
//
// GET /online?userId=2
//
// 特意把「路由表怎么说」和「本机确实有哪些连接」分开返回:
// 两者对不上的时候, 就说明存在残留路由 —— 也就是那个著名的坑,
// 「路由表里有不等于对方真的在线」。
func (h *Handler) online(w http.ResponseWriter, r *http.Request) {
	userID, err := queryInt64(r, "userId")
	if err != nil {
		writeErr(w, http.StatusBadRequest, CodeInvalidArgs, err.Error(), h.logger)
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), h.timeout)
	defer cancel()

	routes, err := h.routes.Lookup(ctx, userID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, CodeInternal, err.Error(), h.logger)
		return
	}
	writeOK(w, map[string]any{
		"routeTable":   routes,
		"localDevices": h.gw.LocalDevices(userID),
		"instanceId":   h.gw.InstanceID(),
	}, h.logger)
}

// adminReset 清空全部私信数据, 便于反复做对照实验。
//
// POST /admin/reset
func (h *Handler) adminReset(w http.ResponseWriter, r *http.Request) {
	if h.reset == nil {
		writeErr(w, http.StatusNotImplemented, CodeInternal, "未配置重置能力", h.logger)
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()

	if err := h.reset.Reset(ctx); err != nil {
		writeErr(w, http.StatusInternalServerError, CodeInternal, err.Error(), h.logger)
		return
	}
	writeOK(w, map[string]string{"status": "reset"}, h.logger)
}

// writeServiceErr 把业务错误翻译成 HTTP 响应。
//
// 用 errors.Is 逐个匹配而不是靠字符串判断: 错误在层间传递时会被 %w 包裹,
// 只有 errors.Is 能穿透包装找到根因。
func (h *Handler) writeServiceErr(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, im.ErrInvalidArgument):
		writeErr(w, http.StatusBadRequest, CodeInvalidArgs, err.Error(), h.logger)
	case errors.Is(err, im.ErrContentTooLong):
		writeErr(w, http.StatusBadRequest, CodeContentTooLong, err.Error(), h.logger)
	case errors.Is(err, im.ErrSendToSelf):
		writeErr(w, http.StatusBadRequest, CodeSendToSelf, err.Error(), h.logger)
	case errors.Is(err, store.ErrMessageNotFound):
		writeErr(w, http.StatusNotFound, CodeMessageNotFound, "消息不存在", h.logger)
	case errors.Is(err, store.ErrConversationNotFound):
		writeErr(w, http.StatusNotFound, CodeConvNotFound, "会话不存在", h.logger)
	case errors.Is(err, store.ErrNotSender):
		writeErr(w, http.StatusForbidden, CodeNotSender, "只能撤回自己发的消息", h.logger)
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

// queryInt64 读取并解析必填的 query 参数。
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

// queryInt64Default 读取可选的 query 参数, 缺失或非法时返回默认值。
func queryInt64Default(r *http.Request, key string, def int64) int64 {
	raw := r.URL.Query().Get(key)
	if raw == "" {
		return def
	}
	v, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return def
	}
	return v
}
