package seckill

import (
	"context"
	"errors"
	"log/slog"
	"sync/atomic"
	"time"

	"seckill-demo/internal/store"
)

// CloseOutcome 是一次关单尝试的结论。
type CloseOutcome string

const (
	// OutcomeClosed 本次调用完成了关单, 库存已回补。
	OutcomeClosed CloseOutcome = "CLOSED"
	// OutcomeAlreadyPaid 订单已支付, 不能关单。
	OutcomeAlreadyPaid CloseOutcome = "ALREADY_PAID"
	// OutcomeAlreadyClosed 订单已被另一条通道关掉, 本次只补做一次幂等的 Redis 回补。
	OutcomeAlreadyClosed CloseOutcome = "ALREADY_CLOSED"
	// OutcomeNotDue 还没到支付截止时间, 不能关。
	OutcomeNotDue CloseOutcome = "NOT_DUE"
	// OutcomeNotFound 订单不存在。
	OutcomeNotFound CloseOutcome = "NOT_FOUND"
	// OutcomeChannelPending 渠道查不通或关不掉, 无法确认用户是否已付款, 暂缓关单。
	OutcomeChannelPending CloseOutcome = "CHANNEL_PENDING"
)

// Terminal 返回该结论是否为终态, 终态才可以把任务从队列里移除。
func (o CloseOutcome) Terminal() bool {
	return o == OutcomeClosed || o == OutcomeAlreadyPaid || o == OutcomeAlreadyClosed || o == OutcomeNotFound
}

// ChannelChecker 在关单前与支付渠道对账。
//
// 抽成接口而不是直接依赖 PaymentService, 是为了让关单逻辑能脱离渠道单测:
// 「渠道查不通时到底关不关单」这个判断本身才是要测的东西。
type ChannelChecker interface {
	// CheckBeforeClose 返回这笔单能否安全关闭
	CheckBeforeClose(ctx context.Context, orderNo string) (ChannelDecision, error)
}

// CloserCounters 记录关单链路的关键计数。
type CloserCounters struct {
	Closed       atomic.Int64 // 本进程完成的关单数
	AlreadyPaid  atomic.Int64 // 已支付, 未关单
	AlreadyClose atomic.Int64 // 已被另一条通道关掉
	NotDue       atomic.Int64 // 未到期, 需要重排
	NotFound     atomic.Int64 // 订单不存在
	Failed       atomic.Int64 // 关单出错, 待重试
	RedisRefund  atomic.Int64 // 完成 Redis 回补的次数
	ChannelHold  atomic.Int64 // 因渠道未确认而暂缓关单
	ChannelPaid  atomic.Int64 // 关单前查渠道发现已支付, 救回一笔
}

// Closer 执行超时关单, 是「延迟消息」和「兜底扫描」两条通道共用的核心逻辑。
//
// 两条通道会并发处理同一个订单, 所以整段逻辑必须幂等。幂等性不是靠加锁,
// 而是靠 DB 的条件更新: 只有真正把订单从 UNPAID 改成 CLOSED 的那一方
// 才拿到 Closed = true, 也只有它负责回补库存。
//
// 重复回补库存就是超卖 —— 这是整个超时关单里最重要的一条不变式。
type Closer struct {
	repo    *store.OrderRepo
	stock   *store.RedisStock
	queue   *store.ClosingQueue
	soldOut *soldOutFlag

	// checker 可选; 装上之后关单前会先与渠道对账
	checker ChannelChecker

	logger   *slog.Logger
	counters CloserCounters
}

// NewCloser 创建关单执行器。
func NewCloser(svc *Service, queue *store.ClosingQueue, logger *slog.Logger) (*Closer, error) {
	if svc == nil {
		return nil, errors.New("秒杀服务不能为空")
	}
	if queue == nil {
		return nil, errors.New("关单队列不能为空")
	}
	if logger == nil {
		logger = slog.Default()
	}
	return &Closer{
		repo:    svc.repo,
		stock:   svc.stock,
		queue:   queue,
		soldOut: &svc.soldOut,
		logger:  logger,
	}, nil
}

// Counters 返回关单计数器。
func (c *Closer) Counters() *CloserCounters { return &c.counters }

// EnableChannelCheck 开启关单前的渠道对账。
//
// 不开启时关单只看本地状态, 这在 demo 里够用, 但线上必须开:
// 本地「未支付」只代表**我们没收到回调**, 不代表用户没付钱。
func (c *Closer) EnableChannelCheck(checker ChannelChecker) error {
	if checker == nil {
		return errors.New("渠道对账器不能为空")
	}
	c.checker = checker
	return nil
}

// Close 尝试关闭一个超时未支付的订单, 并回补它占用的库存。
//
// 完整流程:
//  1. 与渠道对账(可选), 确认这单不会再收款
//  2. DB 事务内条件关单 + 回补 DB 库存, 拿到「是否由本次完成关单」
//  3. 本次完成关单 -> 回补 Redis 预扣, 清掉售罄标记
//  4. 未完成关单 -> 查明原因分别处置:
//     已支付   不回补, 终态
//     已关闭   仍然补做一次 Redis 回补(幂等), 终态
//     未到期   不动, 交给调用方按真实到期时间重排
//
// 「已关闭仍要补做 Redis 回补」这一步容易被漏掉, 但它是必要的:
// 上一次关单可能在「DB 提交成功」与「Redis 回补」之间挂掉, 那份 Redis 预扣
// 就再也没人回补了。而 DB 关单已经完成, 后续任何重试都拿不到 Closed = true。
// 由于回补脚本本身幂等, 无条件补做一次是安全的。
func (c *Closer) Close(ctx context.Context, orderNo string) (CloseOutcome, *store.Order, error) {
	// 步骤 1: 关单前与渠道对账
	if outcome, order, done, err := c.checkChannel(ctx, orderNo); done {
		return outcome, order, err
	}

	// 步骤 2: DB 条件关单
	res, err := c.repo.CloseOrder(ctx, orderNo)
	if errors.Is(err, store.ErrOrderNotFound) {
		c.counters.NotFound.Add(1)
		return OutcomeNotFound, nil, nil
	}
	if err != nil {
		c.counters.Failed.Add(1)
		return "", nil, err
	}

	// 步骤 3: 本次完成关单
	if res.Closed {
		c.counters.Closed.Add(1)
		c.refundRedis(ctx, res.Order)
		c.logger.Info("超时关单完成, 库存已回补",
			slog.String("orderNo", orderNo),
			slog.Int64("qty", res.Order.Qty))
		return OutcomeClosed, res.Order, nil
	}

	// 步骤 4: 不是本次关的单
	switch res.PrevStatus {
	case store.OrderStatusPaid:
		// 已支付, 库存本就该归它, 绝不能回补
		c.counters.AlreadyPaid.Add(1)
		return OutcomeAlreadyPaid, res.Order, nil

	case store.OrderStatusClosed:
		// 已被另一条通道关掉。补做一次幂等回补, 防止上一次在中途挂掉
		c.counters.AlreadyClose.Add(1)
		c.refundRedis(ctx, res.Order)
		return OutcomeAlreadyClosed, res.Order, nil

	default:
		// 仍是 UNPAID 却没关掉, 只可能是 expire_at 还没到
		c.counters.NotDue.Add(1)
		return OutcomeNotDue, res.Order, nil
	}
}

// checkChannel 关单前与渠道对账, done 为 true 表示已经得出结论, 无需再走 DB 关单。
//
// 之所以先读一次订单再决定要不要问渠道, 是因为查渠道是一次跨网络调用,
// 成本比本地 SELECT 高两三个数量级。已支付、已关闭、还没到期这三种情况
// 根本不需要问渠道, 先用一次廉价的查询把它们筛掉。
func (c *Closer) checkChannel(ctx context.Context, orderNo string) (CloseOutcome, *store.Order, bool, error) {
	if c.checker == nil {
		return "", nil, false, nil
	}

	order, err := c.repo.GetOrder(ctx, orderNo)
	if errors.Is(err, store.ErrOrderNotFound) {
		c.counters.NotFound.Add(1)
		return OutcomeNotFound, nil, true, nil
	}
	if err != nil {
		c.counters.Failed.Add(1)
		return "", nil, true, err
	}

	// 非未支付态与未到期的单交给后面的 DB 流程处理, 它能给出更精确的结论
	if order.Status != store.OrderStatusUnpaid || order.ExpireAt.After(time.Now()) {
		return "", nil, false, nil
	}

	decision, err := c.checker.CheckBeforeClose(ctx, orderNo)
	if err != nil {
		c.counters.Failed.Add(1)
		return "", nil, true, err
	}

	switch decision {
	case DecisionPaid:
		// 渠道确认已收款, 补记已在对账里完成, 这里只需放弃关单
		c.counters.ChannelPaid.Add(1)
		c.logger.Info("关单前发现渠道已收款, 放弃关单",
			slog.String("orderNo", orderNo))
		return OutcomeAlreadyPaid, order, true, nil

	case DecisionUnknown:
		// 查不通就宁可不关。多占一会儿库存只是少卖几件,
		// 误关一笔已付款的订单则是实打实的资损加客诉
		c.counters.ChannelHold.Add(1)
		return OutcomeChannelPending, order, true, nil

	default:
		return "", nil, false, nil
	}
}

// Settle 执行关单并按结论维护队列: 终态则移除, 未到期则按真实到期时间重排。
//
// 处理失败时**不做任何队列操作**, 留在队列里等租约到期后自动重试 ——
// 关单本身就是回补库存的兜底手段, 它自己丢任务是不能接受的。
func (c *Closer) Settle(ctx context.Context, activityID int64, orderNo string) (CloseOutcome, error) {
	outcome, order, err := c.Close(ctx, orderNo)
	if err != nil {
		c.logger.Warn("关单失败, 保留任务等待重试",
			slog.String("orderNo", orderNo),
			slog.String("err", err.Error()))
		return "", err
	}

	if outcome == OutcomeNotDue && order != nil {
		// 延迟消息可能因为级别粒度而投早了, 按真实到期时间重排
		if err := c.queue.Add(ctx, activityID, orderNo, order.ExpireAt); err != nil {
			c.logger.Warn("重排关单任务失败",
				slog.String("orderNo", orderNo),
				slog.String("err", err.Error()))
		}
		return outcome, nil
	}

	if outcome.Terminal() {
		if err := c.queue.Done(ctx, activityID, orderNo); err != nil {
			// 移除失败无伤大雅: 下次扫到时会因为订单已是终态而再次被移除
			c.logger.Warn("移除关单任务失败",
				slog.String("orderNo", orderNo),
				slog.String("err", err.Error()))
		}
	}
	// OutcomeChannelPending 走到这里什么都不做, 任务原封不动留在队列里,
	// 等租约到期后被重新扫到。渠道恢复之前它会一直重试, 这正是我们要的
	return outcome, nil
}

// refundRedis 回补 Redis 预扣的库存。
//
// 用订单里保存的 request_id 作为幂等键, 与下单时的预扣一一对应。
// 回补失败必须告警: DB 库存已经加回去了, Redis 却没有, 两侧就漂移了,
// 表现为「DB 显示有货但用户抢不到」。
func (c *Closer) refundRedis(ctx context.Context, order *store.Order) {
	if order == nil {
		return
	}
	done, err := c.stock.Refund(ctx, order.ActivityID, order.UserID, order.Qty, order.RequestID)
	if err != nil {
		c.logger.Error("关单后回补 Redis 库存失败, 两侧库存已漂移",
			slog.String("orderNo", order.OrderNo),
			slog.String("requestID", order.RequestID),
			slog.String("err", err.Error()))
		return
	}
	if done {
		c.counters.RedisRefund.Add(1)
		// 又有货了, 立刻清掉售罄标记, 否则后来的请求会被误判成售罄
		c.soldOut.clear()
	}
}

// CloseMessage 是投递给关单消费者的延迟消息体。
type CloseMessage struct {
	ActivityID int64  `json:"activityId"`
	OrderNo    string `json:"orderNo"`
	// ExpireAt 支付截止时间(毫秒), 消费时用它判断是否真的到期
	ExpireAt int64 `json:"expireAt"`
}

// validate 校验消息内容。
func (m *CloseMessage) validate() error {
	if m.ActivityID <= 0 || m.OrderNo == "" {
		return errors.New("消息字段不完整")
	}
	return nil
}

// DueAt 返回支付截止时间。
func (m *CloseMessage) DueAt() time.Time {
	return time.UnixMilli(m.ExpireAt)
}
