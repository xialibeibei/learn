package seckill

import (
	"errors"
	"net/http"

	"seckill-demo/internal/store"
)

// 服务层自身的业务错误。
var (
	// ErrInvalidParam 请求参数非法。
	ErrInvalidParam = errors.New("请求参数非法")

	// ErrActivityNotRunning 活动不在进行中。
	ErrActivityNotRunning = errors.New("活动未开始或已结束")

	// ErrProcessing 同一请求号的上一次请求仍在处理中。
	//
	// 出现在「Redis 已预扣但订单还没落库」的窗口期。返回它而不是谎报成功,
	// 也不重复下单; 客户端稍后带同一请求号重试即可。
	ErrProcessing = errors.New("请求处理中, 请稍后重试")

	// ErrAsyncDisabled 未配置 RocketMQ, 异步下单不可用。
	ErrAsyncDisabled = errors.New("异步下单未启用, 请检查 rocketmq 配置")
)

// CodedError 携带业务错误码的错误。
//
// 用途: 异步链路里, 失败结论是先落在结果存储里的; 当客户端带同一个请求号
// 重新提交时, 需要把当时记录的错误码原样还给它, 而不是笼统地报一个 500 ——
// 否则一个「已售罄」的重复提交会被客户端当成可重试的系统故障反复重试。
type CodedError struct {
	Code       string
	Message    string
	HTTPStatus int
	Retryable  bool
}

// Error 实现 error 接口。
func (e *CodedError) Error() string { return e.Message }

// errorForResultCode 把结果存储里记录的错误码还原成错误。
//
// 已知的业务错误映射回对应的哨兵错误, 这样 Describe 会给出与首次请求
// 完全一致的状态码与业务码; 未知的码则包成 CodedError 原样透出。
func errorForResultCode(code, message string) error {
	switch code {
	case "SOLD_OUT":
		return store.ErrSoldOut
	case "USER_LIMIT_EXCEEDED":
		return store.ErrUserLimitExceeded
	case "STOCK_NOT_INIT":
		return store.ErrStockNotInit
	}
	if message == "" {
		message = "下单失败"
	}
	if code == "" {
		code = "INTERNAL_ERROR"
	}
	// DEAD_LETTER 与 ENQUEUE_FAILED 都是系统侧原因导致的终态,
	// 标记为可重试: 库存已经回补, 用户换个请求号再抢是有意义的。
	return &CodedError{
		Code:       code,
		Message:    message,
		HTTPStatus: http.StatusServiceUnavailable,
		Retryable:  true,
	}
}

// ErrorInfo 是错误的对外表示。
type ErrorInfo struct {
	// HTTPStatus 建议的 HTTP 状态码
	HTTPStatus int
	// Code 稳定的业务错误码, 客户端据此决定「能否重试」和「怎么提示」
	Code string
	// Retryable 标记该错误是否值得客户端重试
	Retryable bool
}

// Describe 把内部错误翻译成对外的错误码与 HTTP 状态。
//
// 之所以要显式区分 Retryable, 是因为秒杀链路上「可重试」和「不可重试」
// 的处理方式完全不同: 前者退避后重试, 后者重试一万次也不会成功。
// 把两者混在一起是线上最常见的 bug。
func Describe(err error) ErrorInfo {
	// 带码错误优先: 它已经明确表达了对外语义, 不要再走下面的猜测
	var coded *CodedError
	if errors.As(err, &coded) {
		return ErrorInfo{HTTPStatus: coded.HTTPStatus, Code: coded.Code, Retryable: coded.Retryable}
	}

	switch {
	case err == nil:
		return ErrorInfo{HTTPStatus: http.StatusOK, Code: "OK"}

	case errors.Is(err, ErrInvalidParam):
		return ErrorInfo{HTTPStatus: http.StatusBadRequest, Code: "INVALID_PARAM"}

	case errors.Is(err, ErrActivityNotRunning):
		return ErrorInfo{HTTPStatus: http.StatusForbidden, Code: "ACTIVITY_NOT_RUNNING"}

	case errors.Is(err, store.ErrSoldOut):
		// 明确的终态: 客户端应当把按钮置灰, 不要再重试
		return ErrorInfo{HTTPStatus: http.StatusConflict, Code: "SOLD_OUT"}

	case errors.Is(err, store.ErrUserLimitExceeded):
		return ErrorInfo{HTTPStatus: http.StatusConflict, Code: "USER_LIMIT_EXCEEDED"}

	case errors.Is(err, store.ErrStockNotInit):
		// 库存未预热或 key 被淘汰: 服务端问题, 必须 fail-close 并告警
		return ErrorInfo{HTTPStatus: http.StatusServiceUnavailable, Code: "STOCK_NOT_INIT"}

	case errors.Is(err, ErrProcessing):
		return ErrorInfo{HTTPStatus: http.StatusAccepted, Code: "PROCESSING", Retryable: true}

	case errors.Is(err, ErrAsyncDisabled):
		return ErrorInfo{HTTPStatus: http.StatusServiceUnavailable, Code: "ASYNC_DISABLED"}

	case errors.Is(err, store.ErrResultNotFound):
		// 请求号不存在, 或结果已过 TTL 被清理
		return ErrorInfo{HTTPStatus: http.StatusNotFound, Code: "RESULT_NOT_FOUND"}

	default:
		// 未识别的错误按系统故障处理, 允许客户端退避后重试
		return ErrorInfo{HTTPStatus: http.StatusInternalServerError, Code: "INTERNAL_ERROR", Retryable: true}
	}
}
