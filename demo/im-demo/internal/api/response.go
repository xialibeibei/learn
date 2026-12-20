package api

import (
	"encoding/json"
	"log/slog"
	"net/http"
)

// 业务错误码。
//
// HTTP 状态码只表达传输层语义, 业务失败的具体原因放在 code 里,
// 客户端据此决定「能不能重试」「要不要提示用户」。
//
// 这个区分在 IM 里格外重要: 发送失败时客户端要判断该不该自动重发。
// INVALID_ARGS、CONTENT_TOO_LONG 重发多少次都是错, 只能提示用户;
// INTERNAL 和网络超时才应该带着同一个 clientMsgId 退避重试。
const (
	CodeOK              = "OK"
	CodeInvalidArgs     = "INVALID_ARGS"
	CodeContentTooLong  = "CONTENT_TOO_LONG"
	CodeSendToSelf      = "SEND_TO_SELF"
	CodeMessageNotFound = "MESSAGE_NOT_FOUND"
	CodeConvNotFound    = "CONVERSATION_NOT_FOUND"
	CodeNotSender       = "NOT_SENDER"
	CodeInternal        = "INTERNAL"
)

// Response 是统一的响应结构。
type Response struct {
	Code    string `json:"code"`
	Message string `json:"message,omitempty"`
	Data    any    `json:"data,omitempty"`
}

// writeJSON 输出 JSON 响应。
func writeJSON(w http.ResponseWriter, status int, resp Response, logger *slog.Logger) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(resp); err != nil {
		// 响应已经开始写出, 这里只能记日志, 无法再改状态码
		logger.Warn("写出响应失败", slog.String("err", err.Error()))
	}
}

// writeOK 输出成功响应。
func writeOK(w http.ResponseWriter, data any, logger *slog.Logger) {
	writeJSON(w, http.StatusOK, Response{Code: CodeOK, Data: data}, logger)
}

// writeErr 输出失败响应。
func writeErr(w http.ResponseWriter, status int, code, msg string, logger *slog.Logger) {
	writeJSON(w, status, Response{Code: code, Message: msg}, logger)
}
