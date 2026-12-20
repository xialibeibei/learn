package store

import "errors"

// 存储层对外暴露的业务错误。
//
// 这些是「预期内的业务结果」而不是系统故障, 上层需要用 errors.Is 判断并
// 分别处理: 有的要回补库存, 有的不能回补, 有的可以重试。
var (
	// ErrSoldOut 库存已售罄。
	ErrSoldOut = errors.New("库存已售罄")

	// ErrUserLimitExceeded 超过每人限购数量。
	ErrUserLimitExceeded = errors.New("超过限购数量")

	// ErrStockNotInit 库存未初始化(Redis key 不存在)。
	//
	// 可能是活动没预热, 也可能是 key 被淘汰了。两种情况都必须拒绝下单,
	// 绝不能自动重新初始化, 否则同一批库存会被卖两轮。
	ErrStockNotInit = errors.New("库存未初始化")

	// ErrDuplicateRequest 同一请求号重复提交。
	//
	// 属于幂等命中而非失败, 上层应当返回首次请求生成的订单, 并且不能回补库存。
	ErrDuplicateRequest = errors.New("重复的请求号")

	// ErrOrderNotFound 订单不存在。
	ErrOrderNotFound = errors.New("订单不存在")
)

// 订单状态。用字符串而不是数字, 排查问题时直接看库表就能读懂。
const (
	// OrderStatusUnpaid 待支付, 只有这个状态的订单会被超时关单
	OrderStatusUnpaid = "UNPAID"
	// OrderStatusPaid 已支付
	OrderStatusPaid = "PAID"
	// OrderStatusClosed 已超时关闭, 库存已回补
	OrderStatusClosed = "CLOSED"
)
