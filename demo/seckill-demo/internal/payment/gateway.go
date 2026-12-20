// Package payment 封装支付渠道的交互, 只负责与渠道通信, 不含订单业务逻辑。
//
// 分层约定与 mq 包一致: 本包不 import 业务包, 业务包通过自己定义的小接口
// 依赖它, 两者在 cmd/server 里装配。这样支付相关的业务判断可以脱离真实渠道单测。
package payment

import (
	"context"
	"errors"
	"time"
)

// ChannelStatus 是渠道侧的交易状态。
//
// 这几个值刻意与订单状态分开: **渠道状态是事实, 订单状态是我方对事实的记账**,
// 两者不一致恰恰是要处理的核心问题(比如渠道 SUCCESS 而本地 UNPAID, 说明回调丢了)。
type ChannelStatus string

const (
	// ChannelSuccess 渠道确认已收款
	ChannelSuccess ChannelStatus = "SUCCESS"
	// ChannelNotPay 渠道有这笔单但用户还没付
	ChannelNotPay ChannelStatus = "NOTPAY"
	// ChannelClosed 渠道侧已关闭, 不会再收款
	ChannelClosed ChannelStatus = "CLOSED"
	// ChannelNotFound 渠道查无此单, 说明用户从未发起支付
	ChannelNotFound ChannelStatus = "NOT_FOUND"
)

// Paid 返回该状态是否意味着钱已经收到。
func (s ChannelStatus) Paid() bool { return s == ChannelSuccess }

// Settled 返回该状态是否已经确定不会再收到钱。
//
// 只有 ChannelClosed 算数, 因为它是渠道侧的一块墓碑: 交易被显式关闭之后,
// 任何付款请求都会被拒绝。
//
// 另外两个「看起来也挺终结」的状态都不算, 这是最容易想当然的地方:
//
//	ChannelNotPay    用户可能正停在收银台上, 下一秒就付成功
//	ChannelNotFound  用户还没发起支付, 不代表他不会发起
//
// 把它们当成终态, 就等于在「查到未付」与「本地关单回补库存」之间留了一个
// 时间窗, 用户在窗口里付款成功, 库存已经给了别人。
// 正确做法是先调 CloseTrade 把墓碑立上, 拿到 ChannelClosed 再关本地订单。
func (s ChannelStatus) Settled() bool {
	return s == ChannelClosed
}

// QueryResult 是一次渠道查单的结果。
type QueryResult struct {
	OrderNo string
	Status  ChannelStatus
	// ChannelTradeNo 渠道侧交易号, 仅在已支付时有值
	ChannelTradeNo string
	// AmountFen 渠道侧的实付金额, 必须与订单应付金额比对
	AmountFen int64
	PaidAt    time.Time
}

// ErrChannelUnavailable 表示渠道暂时查不通。
//
// 这个错误必须与「查到了, 结果是未支付」严格区分开:
// 查不通时**绝不能关单**, 因为无法排除用户其实已经付款的可能。
// 宁可让库存多占一会儿, 也不能把已付款的订单关掉。
var ErrChannelUnavailable = errors.New("支付渠道暂时不可用")

// ErrTradeAlreadyPaid 关闭渠道交易时发现它已经支付成功。
//
// 这是一个真实存在的竞态: 我们决定关单、向渠道发出关闭请求的那一瞬间,
// 用户刚好付款成功。渠道会拒绝关闭并返回这个状态, 调用方必须重新查一次,
// 按「已支付」处理, 而不是继续往下关单。
var ErrTradeAlreadyPaid = errors.New("渠道交易已支付, 无法关闭")

// Gateway 是支付渠道的最小抽象。
//
// 真实实现是对渠道 HTTP 接口的封装, 需要处理超时、重试、限流与验签;
// demo 里用 MockGateway 代替, 但业务侧看到的接口完全一样。
type Gateway interface {
	// Name 返回渠道标识, 会写进支付流水用于对账
	Name() string

	// Query 主动查询一笔订单在渠道侧的状态。
	//
	// 查不通时返回包装了 ErrChannelUnavailable 的错误, 而不是返回未支付 ——
	// 把「不知道」谎报成「没付」是支付链路里最危险的一类 bug。
	Query(ctx context.Context, orderNo string) (*QueryResult, error)

	// CloseTrade 请求渠道关闭这笔交易。
	//
	// 这一步是本地关单的前置条件, 也是最容易被省略的一步:
	// 只有渠道确认关闭, 才能保证「用户此后不可能再付款成功」。
	// 少了它, 本地关单回补库存之后用户仍能在收银台付款, 直接产生异常单。
	//
	// 交易已支付时返回包装了 ErrTradeAlreadyPaid 的错误。
	CloseTrade(ctx context.Context, orderNo string) error
}

// 让编译器保证 MockGateway 始终满足 Gateway。
var _ Gateway = (*MockGateway)(nil)
