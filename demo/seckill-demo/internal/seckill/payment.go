package seckill

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync/atomic"
	"time"

	"seckill-demo/internal/payment"
	"seckill-demo/internal/store"
)

// NotifyOutcome 是一次回调处理的结论。
type NotifyOutcome string

const (
	// NotifyApplied 本次回调把订单推进为已支付
	NotifyApplied NotifyOutcome = "APPLIED"
	// NotifyDuplicate 重复回调, 状态未变
	NotifyDuplicate NotifyOutcome = "DUPLICATE"
	// NotifyAbnormal 订单已关闭却收到支付成功, 已记异常单待退款
	NotifyAbnormal NotifyOutcome = "ABNORMAL"
	// NotifyIgnored 回调不是支付成功, 无需处理
	NotifyIgnored NotifyOutcome = "IGNORED"
)

// PaymentCounters 记录支付链路的关键计数。
//
// 这几个数字建议全部接监控: SignFailed 突增说明有人在打接口,
// Abnormal 非零说明已经在赔钱了, 都属于要立刻看一眼的信号。
type PaymentCounters struct {
	Received       atomic.Int64 // 收到的回调总数
	SignFailed     atomic.Int64 // 验签失败
	Stale          atomic.Int64 // 时间戳过旧, 疑似重放
	Applied        atomic.Int64 // 成功推进为已支付
	Duplicate      atomic.Int64 // 重复回调
	Abnormal       atomic.Int64 // 已关单却收到付款
	AmountMismatch atomic.Int64 // 金额不符
	TradeConflict  atomic.Int64 // 同一订单多笔交易, 用户被重复扣款
	QueryApplied   atomic.Int64 // 主动查单补回来的支付
	ProbeUnknown   atomic.Int64 // 关单前查渠道未果, 暂缓关单
}

// ChannelDecision 是关单前查渠道得到的结论。
type ChannelDecision string

const (
	// DecisionSafeToClose 渠道已确认不会再收款, 可以安全关单回补库存
	DecisionSafeToClose ChannelDecision = "SAFE_TO_CLOSE"
	// DecisionPaid 渠道已收款, 本地已补记为已支付, 不能关单
	DecisionPaid ChannelDecision = "PAID"
	// DecisionUnknown 渠道查不通或关不掉, 暂缓关单
	DecisionUnknown ChannelDecision = "UNKNOWN"
)

// PaymentService 处理支付回调与主动查单补偿。
//
// 它与 Service 分开, 是因为两者的流量特征和风险完全不同:
// 下单是热点写、追求吞吐, 支付是低频写、追求一分钱都不错。
// 混在一起写, 迟早会为了下单的性能而牺牲掉支付的严谨。
type PaymentService struct {
	payments *store.PaymentRepo
	orders   *store.OrderRepo
	gateway  payment.Gateway
	signer   *payment.Signer
	queue    *store.ClosingQueue

	// maxSkew 是允许的回调时间偏差, 超过就当重放拒掉
	maxSkew time.Duration

	logger   *slog.Logger
	counters PaymentCounters
}

// PaymentServiceConfig 是支付服务的装配参数。
type PaymentServiceConfig struct {
	Payments *store.PaymentRepo
	// Orders 可选, 仅 demo 的模拟付款接口需要
	Orders  *store.OrderRepo
	Gateway payment.Gateway
	Signer  *payment.Signer
	// Queue 可选, 支付成功后顺手把关单任务摘掉
	Queue   *store.ClosingQueue
	MaxSkew time.Duration
	Logger  *slog.Logger
}

// NewPaymentService 创建支付服务。
func NewPaymentService(cfg PaymentServiceConfig) (*PaymentService, error) {
	if cfg.Payments == nil {
		return nil, errors.New("支付仓储不能为空")
	}
	if cfg.Gateway == nil {
		return nil, errors.New("支付渠道不能为空")
	}
	if cfg.Signer == nil {
		return nil, errors.New("签名器不能为空")
	}
	if cfg.MaxSkew <= 0 {
		return nil, fmt.Errorf("回调时间偏差上限必须大于 0, 当前 %s", cfg.MaxSkew)
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	return &PaymentService{
		payments: cfg.Payments,
		orders:   cfg.Orders,
		gateway:  cfg.Gateway,
		signer:   cfg.Signer,
		queue:    cfg.Queue,
		maxSkew:  cfg.MaxSkew,
		logger:   cfg.Logger,
	}, nil
}

// Counters 返回支付计数器。
func (s *PaymentService) Counters() *PaymentCounters { return &s.counters }

// HandleNotify 处理渠道推送的支付回调。
//
// 完整流程:
//  1. 验签, 失败直接拒绝
//  2. 校验时间戳新鲜度, 拒绝重放
//  3. 非成功状态直接忽略
//  4. 事务内入账并推进订单状态
//  5. 支付成功则把关单任务摘掉
//
// 返回 error 时调用方应给渠道返回失败, 让渠道重推;
// 返回 NotifyDuplicate / NotifyAbnormal 都要给渠道返回**成功**,
// 因为这两种情况重推再多次结论也一样, 只会白白占用渠道的重试队列。
func (s *PaymentService) HandleNotify(ctx context.Context, n *payment.Notify) (NotifyOutcome, error) {
	if n == nil {
		return "", errors.New("回调内容不能为空")
	}
	s.counters.Received.Add(1)

	// 步骤 1: 验签
	if err := s.signer.Verify(n); err != nil {
		s.counters.SignFailed.Add(1)
		s.logger.Warn("支付回调验签失败",
			slog.String("orderNo", n.OrderNo))
		return "", err
	}

	// 步骤 2: 新鲜度校验。
	// 光验签挡不住重放 —— 攻击者原样重发一个合法回调, 签名当然是对的。
	// 真实系统里还要再加一层「渠道交易号已处理」的判重, 这里由
	// t_payment 的唯一索引兜住。
	if err := s.checkFresh(n); err != nil {
		s.counters.Stale.Add(1)
		return "", err
	}

	// 步骤 3: 只处理支付成功
	if payment.ChannelStatus(n.Status) != payment.ChannelSuccess {
		return NotifyIgnored, nil
	}

	// 步骤 4: 入账
	return s.settle(ctx, store.SettleInput{
		OrderNo:        n.OrderNo,
		Channel:        s.gateway.Name(),
		ChannelTradeNo: n.ChannelTradeNo,
		AmountFen:      n.AmountFen,
		PaidAt:         time.UnixMilli(n.TimestampMilli),
	})
}

// settle 入账并按结论记账、清理关单任务。
func (s *PaymentService) settle(ctx context.Context, in store.SettleInput) (NotifyOutcome, error) {
	res, err := s.payments.Settle(ctx, in)
	switch {
	case err == nil:
	case errors.Is(err, store.ErrAmountMismatch):
		s.counters.AmountMismatch.Add(1)
		s.logger.Error("支付金额与订单不符, 已拒绝入账",
			slog.String("orderNo", in.OrderNo),
			slog.Int64("channelAmount", in.AmountFen),
			slog.String("err", err.Error()))
		return "", err
	case errors.Is(err, store.ErrTradeConflict):
		s.counters.TradeConflict.Add(1)
		s.logger.Error("同一订单收到多笔渠道交易, 用户可能被重复扣款",
			slog.String("orderNo", in.OrderNo),
			slog.String("err", err.Error()))
		return "", err
	default:
		return "", err
	}

	switch {
	case res.Abnormal:
		s.counters.Abnormal.Add(1)
		s.logger.Error("订单已关闭却收到支付成功, 已记异常单, 需退款或补货",
			slog.String("orderNo", in.OrderNo),
			slog.String("prevStatus", res.PrevStatus),
			slog.Int64("amountFen", in.AmountFen))
		return NotifyAbnormal, nil

	case res.Applied:
		s.counters.Applied.Add(1)
		s.dropClosingTask(ctx, res.Order)
		s.logger.Info("支付入账完成",
			slog.String("orderNo", in.OrderNo),
			slog.String("tradeNo", in.ChannelTradeNo))
		return NotifyApplied, nil

	default:
		s.counters.Duplicate.Add(1)
		return NotifyDuplicate, nil
	}
}

// QueryAndSettle 主动查一次渠道, 若已收款则补记为已支付。
//
// 这是回调之外的第二条通道, 用来兜住「渠道回调丢失」——
// 公网回调的丢失率并不低, 只靠回调的系统一定会积压一批「用户付了钱但订单没生效」。
//
// 与关单的三通道是同一个设计思路: 任何一条链路都可能断, 所以每一个关键状态
// 变更都要有至少两条独立的触发路径。
func (s *PaymentService) QueryAndSettle(ctx context.Context, orderNo string) (NotifyOutcome, error) {
	q, err := s.gateway.Query(ctx, orderNo)
	if err != nil {
		return "", err
	}
	if !q.Status.Paid() {
		return NotifyIgnored, nil
	}

	outcome, err := s.settle(ctx, store.SettleInput{
		OrderNo:        orderNo,
		Channel:        s.gateway.Name(),
		ChannelTradeNo: q.ChannelTradeNo,
		AmountFen:      q.AmountFen,
		PaidAt:         q.PaidAt,
	})
	if err == nil && outcome == NotifyApplied {
		s.counters.QueryApplied.Add(1)
		s.logger.Info("主动查单补回一笔丢失回调的支付",
			slog.String("orderNo", orderNo))
	}
	return outcome, err
}

// CheckBeforeClose 在关单前与渠道对账, 决定这单能不能关。
//
// 完整流程:
//  1. 查渠道状态, 查不通则暂缓关单
//  2. 已收款 -> 补记为已支付, 拒绝关单
//  3. 渠道已关闭 -> 可以安全关单
//  4. 其余情况 -> 主动请求渠道关闭这笔交易, 关掉了才允许本地关单
//
// 第 4 步是最容易被省略、也最容易出事的一步。只查不关的话,
// 「查到未支付」与「本地关单回补库存」之间有个时间窗, 用户在这个窗口里
// 付款成功, 库存已经给了别人, 直接变成异常单。
// 必须先让渠道关闭交易、断掉收款的可能, 再动本地状态。
//
// 特别注意「渠道查无此单」也要走第 4 步。查无此单只说明用户此刻还没发起支付,
// 不代表他下一秒不会发起 —— 收银台可能就开在他手机上。
func (s *PaymentService) CheckBeforeClose(ctx context.Context, orderNo string) (ChannelDecision, error) {
	// 步骤 1: 查渠道
	q, err := s.gateway.Query(ctx, orderNo)
	if err != nil {
		s.counters.ProbeUnknown.Add(1)
		s.logger.Warn("关单前查渠道失败, 暂缓关单",
			slog.String("orderNo", orderNo),
			slog.String("err", err.Error()))
		return DecisionUnknown, nil
	}

	// 步骤 2: 已收款
	if q.Status.Paid() {
		return s.settleBeforeClose(ctx, orderNo, q)
	}

	// 步骤 3: 渠道侧墓碑已在, 无需重复关闭
	if q.Status.Settled() {
		return DecisionSafeToClose, nil
	}

	// 步骤 4: 尚未收款, 先把渠道那边关掉
	err = s.gateway.CloseTrade(ctx, orderNo)
	switch {
	case err == nil:
		return DecisionSafeToClose, nil

	case errors.Is(err, payment.ErrTradeAlreadyPaid):
		// 关的那一瞬间用户付成功了, 重查一次按已支付处理
		q2, qerr := s.gateway.Query(ctx, orderNo)
		if qerr != nil || !q2.Status.Paid() {
			s.counters.ProbeUnknown.Add(1)
			return DecisionUnknown, nil
		}
		return s.settleBeforeClose(ctx, orderNo, q2)

	default:
		s.counters.ProbeUnknown.Add(1)
		s.logger.Warn("请求渠道关闭交易失败, 暂缓关单",
			slog.String("orderNo", orderNo),
			slog.String("err", err.Error()))
		return DecisionUnknown, nil
	}
}

// settleBeforeClose 把关单前发现的已支付补记入账。
func (s *PaymentService) settleBeforeClose(ctx context.Context, orderNo string, q *payment.QueryResult) (ChannelDecision, error) {
	_, err := s.settle(ctx, store.SettleInput{
		OrderNo:        orderNo,
		Channel:        s.gateway.Name(),
		ChannelTradeNo: q.ChannelTradeNo,
		AmountFen:      q.AmountFen,
		PaidAt:         q.PaidAt,
	})
	if err != nil {
		// 补记失败也**不能关单**: 已经确认钱收到了, 关单就是在制造异常单。
		// 返回 Unknown 让上层保留任务, 下次重试
		s.counters.ProbeUnknown.Add(1)
		s.logger.Error("关单前发现已支付但补记失败, 暂缓关单",
			slog.String("orderNo", orderNo),
			slog.String("err", err.Error()))
		return DecisionUnknown, nil
	}
	s.counters.QueryApplied.Add(1)
	return DecisionPaid, nil
}

// payableGateway 是能模拟用户付款的渠道, 只有 demo 用的 MockGateway 实现它。
//
// 单独抽出来而不是塞进 Gateway: 真实渠道不可能提供「替用户付款」的接口,
// 把它写进主接口会让实现方被迫留一个永远返回 error 的方法。
type payableGateway interface {
	Pay(ctx context.Context, orderNo string, amountFen int64) (*payment.QueryResult, error)
}

// SimulatePay 模拟用户在渠道完成支付, 仅供 demo 演示。
//
// dropNotify 为 true 时**只让渠道收款而不推回调**, 用来复现线上最常见的
// 一类问题: 用户明明付了钱, 本地订单却一直是未支付。
// 复现之后可以用 /pay/query 主动查单补回来, 也可以什么都不做,
// 观察关单前的渠道对账把它救回来。
func (s *PaymentService) SimulatePay(ctx context.Context, orderNo string, dropNotify bool) (NotifyOutcome, error) {
	if s.orders == nil {
		return "", errors.New("未装配订单仓储, 无法模拟支付")
	}
	gw, ok := s.gateway.(payableGateway)
	if !ok {
		return "", errors.New("当前支付渠道不支持模拟付款")
	}

	order, err := s.orders.GetOrder(ctx, orderNo)
	if err != nil {
		return "", err
	}

	// 按订单应付金额付款。想复现「金额被篡改」时改这里的入参即可
	q, err := gw.Pay(ctx, orderNo, order.AmountFen)
	if err != nil {
		return "", err
	}

	if dropNotify {
		s.logger.Warn("已在渠道侧收款但故意不推回调, 用于模拟回调丢失",
			slog.String("orderNo", orderNo))
		return NotifyIgnored, nil
	}

	// 走完整的回调链路: 自己签名再自己验签, 保证演示的是真实路径
	n := &payment.Notify{
		OrderNo:        orderNo,
		ChannelTradeNo: q.ChannelTradeNo,
		AmountFen:      q.AmountFen,
		Status:         string(payment.ChannelSuccess),
		TimestampMilli: q.PaidAt.UnixMilli(),
	}
	n.Sign = s.signer.Sign(n)
	return s.HandleNotify(ctx, n)
}

// checkFresh 校验回调时间戳的新鲜度。
//
// 上下界都要判: 太旧是重放, 太新说明双方时钟差得离谱, 同样不该放过。
func (s *PaymentService) checkFresh(n *payment.Notify) error {
	if n.TimestampMilli <= 0 {
		return errors.New("回调缺少时间戳")
	}
	diff := time.Since(time.UnixMilli(n.TimestampMilli))
	if diff < 0 {
		diff = -diff
	}
	if diff > s.maxSkew {
		return fmt.Errorf("回调时间戳偏差 %s 超过上限 %s, 疑似重放", diff.Truncate(time.Second), s.maxSkew)
	}
	return nil
}

// dropClosingTask 支付成功后把关单任务从队列里摘掉。
//
// 不摘也不会错 —— 关单时会发现订单已支付而放弃 —— 但摘掉能省下
// 一次没有意义的扫描和 DB 查询, 在队列积压时这点开销并不小。
func (s *PaymentService) dropClosingTask(ctx context.Context, order *store.Order) {
	if s.queue == nil || order == nil {
		return
	}
	if err := s.queue.Done(ctx, order.ActivityID, order.OrderNo); err != nil {
		s.logger.Warn("支付后移除关单任务失败",
			slog.String("orderNo", order.OrderNo),
			slog.String("err", err.Error()))
	}
}
