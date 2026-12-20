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
const (
	CodeOK             = "OK"
	CodeInvalidArgs    = "INVALID_ARGS"
	CodeAuthorNotFound = "AUTHOR_NOT_FOUND"
	CodeVideoNotFound  = "VIDEO_NOT_FOUND"
	CodeStatusConflict = "STATUS_CONFLICT"
	CodeAlreadyFollow  = "ALREADY_FOLLOWED"
	CodeTaskNotFound   = "TASK_NOT_FOUND"
	CodeInternal       = "INTERNAL"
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
