// Package api 提供 HTTP 接口。
//
// 除了常规的读写接口, 这里刻意提供了三类「运维/排查」接口, 它们才是本 demo
// 想传达的工程实践:
//
//	GET  /cache/inspect  一次看清某个 key 在 L1 / L2 / DB 三层的当前值与剩余 TTL
//	GET  /stats          分层命中率、墓碑拦截数、广播收发数
//	POST /switch         运行时开关 L1 与失效广播, 做对照实验
package api

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"multi-cache-demo/internal/cache"
	"multi-cache-demo/internal/product"
)

// Handler 聚合所有 HTTP 处理逻辑。
type Handler struct {
	svc     *product.Service
	mc      *cache.MultiCache
	timeout time.Duration
	logger  *slog.Logger
}

// NewHandler 创建 Handler。
func NewHandler(svc *product.Service, mc *cache.MultiCache, timeout time.Duration, logger *slog.Logger) (*Handler, error) {
	if svc == nil {
		return nil, errors.New("商品服务不能为空")
	}
	if mc == nil {
		return nil, errors.New("多级缓存不能为空")
	}
	if timeout <= 0 {
		return nil, errors.New("请求超时必须大于 0")
	}
	if logger == nil {
		logger = slog.Default()
	}
	return &Handler{svc: svc, mc: mc, timeout: timeout, logger: logger}, nil
}

// Routes 返回路由表。
func (h *Handler) Routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", h.health)
	mux.HandleFunc("GET /product", h.getProduct)
	mux.HandleFunc("POST /product", h.updateProduct)
	mux.HandleFunc("GET /cache/inspect", h.inspect)
	mux.HandleFunc("POST /cache/purge", h.purgeL1)
	mux.HandleFunc("GET /stats", h.stats)
	mux.HandleFunc("POST /switch", h.switchFlags)
	return mux
}

// health 健康检查。
func (h *Handler) health(w http.ResponseWriter, _ *http.Request) {
	writeOK(w, map[string]string{"status": "ok"}, h.logger)
}

// getProduct 读取商品。
//
// GET /product?id=1
//
// 走完整的多级缓存读路径: L1 -> singleflight -> L2 -> DB。
// 响应里带上本实例的 nodeID, 多实例对照时能一眼看出结果来自哪个进程。
func (h *Handler) getProduct(w http.ResponseWriter, r *http.Request) {
	id, ok := h.parseID(w, r)
	if !ok {
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), h.timeout)
	defer cancel()

	start := time.Now()
	p, err := h.svc.Get(ctx, id)
	switch {
	case errors.Is(err, cache.ErrNotFound):
		writeErr(w, http.StatusNotFound, CodeNotFound, "商品不存在", h.logger)
		return
	case errors.Is(err, cache.ErrDegradeBusy):
		// 降级限流触发: 明确告诉调用方「稍后重试」, 而不是让它一直等
		writeErr(w, http.StatusServiceUnavailable, CodeDegradeBusy, err.Error(), h.logger)
		return
	case err != nil:
		h.logger.Error("读取商品失败", slog.Int64("id", id), slog.String("err", err.Error()))
		writeErr(w, http.StatusInternalServerError, CodeInternal, "读取失败", h.logger)
		return
	}

	writeOK(w, map[string]any{
		"product":  p,
		"nodeID":   h.mc.Stats().NodeID,
		"costMs":   time.Since(start).Milliseconds(),
		"cacheKey": product.CacheKey(id),
	}, h.logger)
}

// updateProductReq 是更新商品的请求体。
type updateProductReq struct {
	ID         int64  `json:"id"`
	Name       string `json:"name"`
	PriceCents int64  `json:"priceCents"`
}

// updateProduct 更新商品并失效缓存。
//
// POST /product  {"id":1,"name":"新名字","priceCents":9900}
//
// 写路径顺序是「先写库, 再失效缓存」, 失效动作内部会打墓碑、删两层、广播。
func (h *Handler) updateProduct(w http.ResponseWriter, r *http.Request) {
	var req updateProductReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, CodeInvalidArgs, "请求体必须是合法 JSON", h.logger)
		return
	}
	if req.ID <= 0 {
		writeErr(w, http.StatusBadRequest, CodeInvalidArgs, "id 必须大于 0", h.logger)
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), h.timeout)
	defer cancel()

	if err := h.svc.Update(ctx, req.ID, req.Name, req.PriceCents); err != nil {
		if errors.Is(err, cache.ErrNotFound) {
			writeErr(w, http.StatusNotFound, CodeNotFound, "商品不存在", h.logger)
			return
		}
		h.logger.Error("更新商品失败", slog.Int64("id", req.ID), slog.String("err", err.Error()))
		writeErr(w, http.StatusInternalServerError, CodeInternal, "更新失败", h.logger)
		return
	}
	writeOK(w, map[string]any{"id": req.ID, "invalidated": true}, h.logger)
}

// inspect 分层排查接口。
//
// GET /cache/inspect?id=1
//
// 一次性返回 L1 / L2 / DB 三层的当前值与剩余 TTL, 外加墓碑状态和一致性判定。
// 排查「用户说数据没更新」时, 有没有这个接口的效率差距是数量级的。
// 注意它会绕过缓存直连 DB, 生产环境必须鉴权 + 限流。
func (h *Handler) inspect(w http.ResponseWriter, r *http.Request) {
	id, ok := h.parseID(w, r)
	if !ok {
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), h.timeout)
	defer cancel()

	writeOK(w, h.mc.Inspect(ctx, product.CacheKey(id)), h.logger)
}

// purgeL1 清空本实例的本地缓存。
//
// POST /cache/purge
//
// 模拟「实例重启 / 本地缓存被清空」后的冷启动, 观察 L2 是否能挡住回源压力。
func (h *Handler) purgeL1(w http.ResponseWriter, _ *http.Request) {
	h.mc.PurgeL1()
	writeOK(w, map[string]any{"purged": true}, h.logger)
}

// stats 返回分层统计。
//
// GET /stats
func (h *Handler) stats(w http.ResponseWriter, _ *http.Request) {
	writeOK(w, h.mc.Stats(), h.logger)
}

// switchFlags 运行时开关 L1 与失效广播。
//
// POST /switch?l1=false          关掉本地缓存, 退化成单层 Redis 缓存
// POST /switch?broadcast=false   关掉失效广播, 只靠 L1 TTL 被动收敛
//
// 这两个开关是本 demo 做对照实验的主要手段: 关掉广播后再改一次数据, 立刻用
// inspect 观察另一个实例的 L1 会留多久旧值, 就能直观感受「广播加速 + TTL 兜底」
// 这套组合各自负责什么。
func (h *Handler) switchFlags(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	changed := map[string]any{}

	if v := q.Get("l1"); v != "" {
		enabled, err := strconv.ParseBool(v)
		if err != nil {
			writeErr(w, http.StatusBadRequest, CodeInvalidArgs, "l1 必须是 true/false", h.logger)
			return
		}
		h.mc.SetL1Enabled(enabled)
		changed["l1Enabled"] = enabled
	}
	if v := q.Get("broadcast"); v != "" {
		enabled, err := strconv.ParseBool(v)
		if err != nil {
			writeErr(w, http.StatusBadRequest, CodeInvalidArgs, "broadcast 必须是 true/false", h.logger)
			return
		}
		h.mc.SetBroadcastEnabled(enabled)
		changed["broadcastEnabled"] = enabled
	}
	if len(changed) == 0 {
		writeErr(w, http.StatusBadRequest, CodeInvalidArgs, "至少要指定 l1 或 broadcast 之一", h.logger)
		return
	}
	writeOK(w, changed, h.logger)
}

// parseID 解析并校验 id 查询参数。
func (h *Handler) parseID(w http.ResponseWriter, r *http.Request) (int64, bool) {
	raw := r.URL.Query().Get("id")
	id, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || id <= 0 {
		writeErr(w, http.StatusBadRequest, CodeInvalidArgs, "id 必须是大于 0 的整数", h.logger)
		return 0, false
	}
	return id, true
}
