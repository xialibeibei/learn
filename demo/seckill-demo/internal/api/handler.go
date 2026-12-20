// Package api 提供 seckill demo 的 HTTP 接口。
package api

import (
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"seckill-demo/internal/payment"
	"seckill-demo/internal/seckill"
	"seckill-demo/internal/store"
)

// ChannelChaos 用于在 demo 里制造渠道故障。
type ChannelChaos interface {
	// SetUnavailable 切换渠道可用性
	SetUnavailable(down bool)
	// Unavailable 返回渠道当前是否不可用
	Unavailable() bool
}

// Handler 承载全部 HTTP 处理逻辑。
type Handler struct {
	svc *seckill.Service
	// pay 可选, 为 nil 时支付相关接口返回 501
	pay   *seckill.PaymentService
	chaos ChannelChaos

	defaultActID   int64
	requestTimeout time.Duration
	logger         *slog.Logger
}

// NewHandler 创建 HTTP 处理器。
func NewHandler(svc *seckill.Service, defaultActID int64, requestTimeout time.Duration, logger *slog.Logger) *Handler {
	if logger == nil {
		logger = slog.Default()
	}
	return &Handler{
		svc:            svc,
		defaultActID:   defaultActID,
		requestTimeout: requestTimeout,
		logger:         logger,
	}
}

// EnablePayment 装上支付链路, chaos 可为 nil。
func (h *Handler) EnablePayment(pay *seckill.PaymentService, chaos ChannelChaos) {
	h.pay = pay
	h.chaos = chaos
}

// Routes 注册路由并返回 http.Handler。
//
// 用标准库 net/http 的 ServeMux(Go 1.22+ 支持方法与路径模式), 不引入 Web 框架。
func (h *Handler) Routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", h.health)
	mux.HandleFunc("POST /seckill", h.seckill)
	mux.HandleFunc("GET /result", h.result)
	mux.HandleFunc("GET /stats", h.stats)
	// 支付链路: 回调是渠道调的, 查单是我们主动调的, 两条通道互为兜底
	mux.HandleFunc("POST /pay/notify", h.payNotify)
	mux.HandleFunc("POST /pay/query", h.payQuery)
	// 下面几个是 demo 专用的管理接口, 生产环境不应暴露
	mux.HandleFunc("POST /pay", h.simulatePay)
	mux.HandleFunc("POST /admin/channel", h.channelChaos)
	mux.HandleFunc("POST /admin/preheat", h.preheat)
	mux.HandleFunc("POST /admin/reset", h.reset)
	return mux
}

// health 健康检查。
func (h *Handler) health(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// seckill 处理秒杀下单请求。
//
// 流程:
//  1. 解析并补全请求体(活动 id 缺省时用配置里的默认活动)
//  2. 给请求套上超时, 避免慢请求把连接和协程堆死
//  3. 调用服务层, 按错误类型翻译成稳定的业务错误码与 HTTP 状态
func (h *Handler) seckill(w http.ResponseWriter, r *http.Request) {
	// 步骤 1: 解析请求体
	var req seckill.Request
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_BODY", "请求体不是合法的 JSON", false)
		return
	}
	if req.ActivityID == 0 {
		req.ActivityID = h.defaultActID
	}
	if req.Qty == 0 {
		req.Qty = 1
	}
	if req.Mode == "" {
		req.Mode = seckill.ModeSafe
	}

	// 步骤 2: 超时控制
	ctx, cancel := contextWithTimeout(r, h.requestTimeout)
	defer cancel()

	// 步骤 3: 执行并翻译错误
	resp, err := h.svc.Seckill(ctx, req)
	if err != nil {
		info := seckill.Describe(err)
		if info.HTTPStatus >= http.StatusInternalServerError {
			h.logger.Error("秒杀失败",
				slog.String("requestID", req.RequestID),
				slog.String("err", err.Error()))
		}
		writeError(w, info.HTTPStatus, info.Code, err.Error(), info.Retryable)
		return
	}

	// 异步模式下请求只是入队, 用 202 而不是 200 表达「已接受, 结果待查」
	if resp.Queued {
		writeJSON(w, http.StatusAccepted, resp)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

// result 查询异步下单的处理结果, 供客户端轮询。
//
// 客户端应当带退避地轮询, 直到 status 变成 SUCCESS 或 FAILED。
// 查不到通常意味着请求号不存在, 或结果已过 TTL。
func (h *Handler) result(w http.ResponseWriter, r *http.Request) {
	requestID := r.URL.Query().Get("requestId")
	if requestID == "" {
		writeError(w, http.StatusBadRequest, "INVALID_PARAM", "requestId 不能为空", false)
		return
	}
	activityID := h.activityIDFromQuery(r)

	ctx, cancel := contextWithTimeout(r, h.requestTimeout)
	defer cancel()

	res, err := h.svc.Result(ctx, activityID, requestID)
	if err != nil {
		info := seckill.Describe(err)
		writeError(w, info.HTTPStatus, info.Code, err.Error(), info.Retryable)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// payNotify 接收支付渠道的异步回调。
//
// 这个接口的响应语义与普通接口不同, 是渠道协议规定的:
// **只要结论已经确定, 无论结论是什么都要返回成功**, 让渠道停止重推。
// 只有「我们自己没处理完」才返回失败去换一次重推。
// 把「订单已关闭」这类业务异常返回失败, 只会让渠道白白重推几十次。
func (h *Handler) payNotify(w http.ResponseWriter, r *http.Request) {
	if h.pay == nil {
		writeError(w, http.StatusNotImplemented, "PAYMENT_DISABLED", "支付链路未启用", false)
		return
	}

	var n payment.Notify
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&n); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_BODY", "请求体不是合法的 JSON", false)
		return
	}

	ctx, cancel := contextWithTimeout(r, h.requestTimeout)
	defer cancel()

	outcome, err := h.pay.HandleNotify(ctx, &n)
	if err != nil {
		h.writePaymentError(w, n.OrderNo, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"orderNo": n.OrderNo,
		"outcome": outcome,
		// 渠道只认这个字段, 上面那些是给人看的
		"code": "SUCCESS",
	})
}

// payQuery 主动向渠道查一次单, 用于补回丢失的回调。
func (h *Handler) payQuery(w http.ResponseWriter, r *http.Request) {
	if h.pay == nil {
		writeError(w, http.StatusNotImplemented, "PAYMENT_DISABLED", "支付链路未启用", false)
		return
	}

	var req struct {
		OrderNo string `json:"orderNo"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_BODY", "请求体不是合法的 JSON", false)
		return
	}

	ctx, cancel := contextWithTimeout(r, h.requestTimeout)
	defer cancel()

	outcome, err := h.pay.QueryAndSettle(ctx, req.OrderNo)
	if err != nil {
		h.writePaymentError(w, req.OrderNo, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"orderNo": req.OrderNo, "outcome": outcome})
}

// simulatePay 模拟用户在渠道完成支付, 仅供 demo。
//
// dropNotify 为 true 时只在渠道侧收款而不推回调, 用来复现回调丢失。
func (h *Handler) simulatePay(w http.ResponseWriter, r *http.Request) {
	if h.pay == nil {
		writeError(w, http.StatusNotImplemented, "PAYMENT_DISABLED", "支付链路未启用", false)
		return
	}

	var req struct {
		OrderNo    string `json:"orderNo"`
		DropNotify bool   `json:"dropNotify"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_BODY", "请求体不是合法的 JSON", false)
		return
	}

	ctx, cancel := contextWithTimeout(r, h.requestTimeout)
	defer cancel()

	outcome, err := h.pay.SimulatePay(ctx, req.OrderNo, req.DropNotify)
	if err != nil {
		h.writePaymentError(w, req.OrderNo, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"orderNo":    req.OrderNo,
		"outcome":    outcome,
		"dropNotify": req.DropNotify,
	})
}

// channelChaos 切换模拟渠道的可用性, 用于演示「查不通时不关单」。
func (h *Handler) channelChaos(w http.ResponseWriter, r *http.Request) {
	if h.chaos == nil {
		writeError(w, http.StatusNotImplemented, "CHAOS_DISABLED", "当前渠道不支持故障注入", false)
		return
	}

	var req struct {
		Down bool `json:"down"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_BODY", "请求体不是合法的 JSON", false)
		return
	}

	h.chaos.SetUnavailable(req.Down)
	h.logger.Warn("已切换模拟渠道可用性", slog.Bool("down", req.Down))
	writeJSON(w, http.StatusOK, map[string]any{"unavailable": h.chaos.Unavailable()})
}

// writePaymentError 把支付链路的错误翻译成 HTTP 响应。
//
// 分三档:
//
//	验签失败      401, 且**不回显原因** —— 免得帮攻击者定位是哪一步没过
//	金额不符/重复扣款  422, 属于必须人工介入的资金问题
//	其余          按通用错误处理, 让渠道重推
func (h *Handler) writePaymentError(w http.ResponseWriter, orderNo string, err error) {
	switch {
	case errors.Is(err, payment.ErrInvalidSign):
		h.logger.Error("支付回调验签失败", slog.String("orderNo", orderNo))
		writeError(w, http.StatusUnauthorized, "INVALID_SIGN", "验签失败", false)

	case errors.Is(err, store.ErrAmountMismatch):
		writeError(w, http.StatusUnprocessableEntity, "AMOUNT_MISMATCH", err.Error(), false)

	case errors.Is(err, store.ErrTradeConflict):
		writeError(w, http.StatusUnprocessableEntity, "TRADE_CONFLICT", err.Error(), false)

	case errors.Is(err, store.ErrOrderNotFound):
		writeError(w, http.StatusNotFound, "ORDER_NOT_FOUND", err.Error(), false)

	case errors.Is(err, payment.ErrChannelUnavailable):
		writeError(w, http.StatusServiceUnavailable, "CHANNEL_UNAVAILABLE", err.Error(), true)

	default:
		info := seckill.Describe(err)
		h.logger.Error("支付处理失败",
			slog.String("orderNo", orderNo),
			slog.String("err", err.Error()))
		writeError(w, info.HTTPStatus, info.Code, err.Error(), info.Retryable)
	}
}

// stats 返回活动的对账报告。
func (h *Handler) stats(w http.ResponseWriter, r *http.Request) {
	activityID := h.activityIDFromQuery(r)

	ctx, cancel := contextWithTimeout(r, h.requestTimeout)
	defer cancel()

	report, err := h.svc.Stats(ctx, activityID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "INTERNAL_ERROR", err.Error(), true)
		return
	}
	writeJSON(w, http.StatusOK, report)
}

// preheat 把库存加载进 Redis。
func (h *Handler) preheat(w http.ResponseWriter, r *http.Request) {
	activityID := h.activityIDFromQuery(r)

	ctx, cancel := contextWithTimeout(r, 10*time.Second)
	defer cancel()

	stock, err := h.svc.Preheat(ctx, activityID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "INTERNAL_ERROR", err.Error(), true)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"activityId": activityID, "stock": stock})
}

// reset 把活动恢复到初始状态, 便于反复压测。
func (h *Handler) reset(w http.ResponseWriter, r *http.Request) {
	activityID := h.activityIDFromQuery(r)

	ctx, cancel := contextWithTimeout(r, 30*time.Second)
	defer cancel()

	if err := h.svc.Reset(ctx, activityID); err != nil {
		writeError(w, http.StatusInternalServerError, "INTERNAL_ERROR", err.Error(), true)
		return
	}
	h.logger.Info("活动已重置", slog.Int64("activityID", activityID))
	writeJSON(w, http.StatusOK, map[string]any{"activityId": activityID, "reset": true})
}

// activityIDFromQuery 从查询参数取活动 id, 缺省时用配置的默认活动。
func (h *Handler) activityIDFromQuery(r *http.Request) int64 {
	raw := r.URL.Query().Get("activityId")
	if raw == "" {
		return h.defaultActID
	}
	id, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || id <= 0 {
		return h.defaultActID
	}
	return id
}
