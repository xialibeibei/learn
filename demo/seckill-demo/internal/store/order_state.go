package store

import "fmt"

// 订单状态流转图:
//
//	                 支付成功
//	   ┌──────────────────────────────> PAID
//	   │                                (终态)
//	UNPAID
//	   │                                CLOSED
//	   └──────────────────────────────> (终态)
//	                 超时关单
//
// 两个终态之间**没有任何边**。这不是简化, 而是刻意的约束:
//
//   - PAID -> CLOSED 若允许, 就会把已付款订单关掉并回补库存, 那份库存
//     会被卖给第二个人, 而第一个人的钱已经收了。
//   - CLOSED -> PAID 若允许, 就是订单关闭、库存已还给别人之后又让它生效,
//     同样是超卖。渠道那边真的扣了钱的话, 正确处理是退款而不是改状态。
//
// 所以「已关闭的订单收到支付成功回调」不是状态机要解决的问题, 而是要落到
// 异常单里由人工或退款流程处理, 见 PaymentStatusAbnormal。

// orderTransitions 声明每个状态允许流转到的下一个状态。
//
// 显式声明而不是在各处散落 if 判断, 好处是新增状态时能一眼看全所有边,
// 也不会出现「A 处允许、B 处不允许」这种不一致。
var orderTransitions = map[string][]string{
	OrderStatusUnpaid: {OrderStatusPaid, OrderStatusClosed},
	OrderStatusPaid:   {},
	OrderStatusClosed: {},
}

// CanTransit 判断订单能否从 from 流转到 to。
func CanTransit(from, to string) bool {
	for _, next := range orderTransitions[from] {
		if next == to {
			return true
		}
	}
	return false
}

// IsTerminal 判断状态是否为终态。
func IsTerminal(status string) bool {
	next, known := orderTransitions[status]
	return known && len(next) == 0
}

// ErrIllegalTransition 描述一次非法的状态流转。
//
// 单独定义类型而不是用一个哨兵错误, 是为了把 from/to 带到日志里 ——
// 排查资金问题时, 「谁想把订单从什么状态改成什么状态」是最关键的线索。
type ErrIllegalTransition struct {
	OrderNo string
	From    string
	To      string
}

// Error 实现 error。
func (e *ErrIllegalTransition) Error() string {
	return fmt.Sprintf("订单 %s 不允许从 %s 流转到 %s", e.OrderNo, e.From, e.To)
}

// CheckTransition 校验状态流转, 非法时返回 *ErrIllegalTransition。
func CheckTransition(orderNo, from, to string) error {
	if CanTransit(from, to) {
		return nil
	}
	return &ErrIllegalTransition{OrderNo: orderNo, From: from, To: to}
}
