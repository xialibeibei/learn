package api

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"time"
)

// errorBody 是统一的错误响应体。
type errorBody struct {
	Code string `json:"code"`
	// Message 仅用于 demo 排查; 生产环境不应把内部错误直接透给客户端
	Message string `json:"message"`
	// Retryable 告诉客户端这个错误值不值得重试
	Retryable bool `json:"retryable"`
}

// writeJSON 输出 JSON 响应。
func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	if body == nil {
		return
	}
	if err := json.NewEncoder(w).Encode(body); err != nil {
		// 响应头已经写出去了, 这里只能记日志
		slog.Error("写响应失败", slog.String("err", err.Error()))
	}
}

// writeError 输出统一格式的错误响应。
func writeError(w http.ResponseWriter, status int, code, message string, retryable bool) {
	writeJSON(w, status, errorBody{Code: code, Message: message, Retryable: retryable})
}

// contextWithTimeout 在请求上下文基础上叠加超时。
//
// 用请求自身的 ctx 作为父上下文, 客户端断开时能连带取消后端操作,
// 避免为已经没人要的响应继续占用数据库连接。
func contextWithTimeout(r *http.Request, timeout time.Duration) (context.Context, context.CancelFunc) {
	if timeout <= 0 {
		return context.WithCancel(r.Context())
	}
	return context.WithTimeout(r.Context(), timeout)
}
