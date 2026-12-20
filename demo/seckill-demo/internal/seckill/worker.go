package seckill

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"sync/atomic"
	"time"

	"seckill-demo/internal/store"
)

// Ack 是消费结论, 决定 MQ 是否重投。
//
// 之所以不直接复用 RocketMQ 的类型, 是为了让业务层不依赖 broker 的语义 ——
// 业务只关心「这条消息处理完了」还是「需要再来一次」, 至于怎么重投是接入层的事。
type Ack int

const (
	// AckSuccess 处理完成, 消息不再重投
	//
	// 注意「处理完成」不等于「下单成功」: 售罄这种确定性失败也是处理完成,
	// 重投一万次结论都一样, 只会白白消耗消费能力。
	AckSuccess Ack = iota
	// AckRetry 暂时失败, 需要 MQ 稍后重投
	AckRetry
)

// OrderMessage 是投递给下单消费者的消息体。
type OrderMessage struct {
	ActivityID int64  `json:"activityId"`
	UserID     int64  `json:"userId"`
	Qty        int64  `json:"qty"`
	RequestID  string `json:"requestId"`
	PriceFen   int64  `json:"priceFen"`
	EnqueuedAt int64  `json:"enqueuedAt"`
}

// validate 校验消息内容。
func (m *OrderMessage) validate() error {
	if m.ActivityID <= 0 || m.UserID <= 0 || m.Qty <= 0 || m.RequestID == "" {
		return errors.New("消息字段不完整")
	}
	return nil
}

// WorkerCounters 是消费端的观测计数。
type WorkerCounters struct {
	Consumed   atomic.Int64 // 收到的消息数(含重投)
	Succeeded  atomic.Int64 // 下单成功
	Idempotent atomic.Int64 // 重复消息命中幂等
	Rejected   atomic.Int64 // 确定性失败, 已回补
	Retried    atomic.Int64 // 暂时性失败, 已交回 MQ 重投
	DeadLetter atomic.Int64 // 重试耗尽转入死信
	Malformed  atomic.Int64 // 消息格式错误, 直接丢弃
}

// Worker 是异步下单的消费端, 承载「MQ 削峰」中被削掉的那部分负载。
//
// 它复用 Service 的仓储与库存组件, 但流程与同步下单不同: 库存已经在
// 生产端预扣过了, 消费端只负责落库以及落库失败后的库存回补。
type Worker struct {
	svc *Service
	// maxReconsumeTimes 是最大重投次数, 超过即转死信(回补 + 写失败结果)
	maxReconsumeTimes int32
	logger            *slog.Logger
	counters          WorkerCounters
}

// NewWorker 创建下单消费者。
func NewWorker(svc *Service, maxReconsumeTimes int32, logger *slog.Logger) (*Worker, error) {
	if svc == nil {
		return nil, errors.New("秒杀服务不能为空")
	}
	if svc.results == nil {
		return nil, errors.New("结果存储未初始化, 请先开启异步模式")
	}
	if maxReconsumeTimes < 0 {
		return nil, errors.New("最大重投次数不能为负")
	}
	if logger == nil {
		logger = slog.Default()
	}
	return &Worker{svc: svc, maxReconsumeTimes: maxReconsumeTimes, logger: logger}, nil
}

// Counters 返回消费端计数器。
func (w *Worker) Counters() *WorkerCounters { return &w.counters }

// Handle 处理一条下单消息。
//
// 这个方法的复杂度几乎都来自失败分类, 而分类的依据只有一条:
//
//	消息格式错   永远不可能成功 -> 直接丢弃, **不能回补**(库存不知该记在谁头上)
//	确定性失败   售罄/超限购    -> 立刻回补 + 写失败结果 + 不再重投
//	暂时性失败   DB 抖动等      -> 交回 MQ 重投; 重试耗尽后才回补并转死信
//
// 把这三类混在一起处理是异步下单最常见的坑: 要么该回补的没回补造成少卖,
// 要么不该重投的一直重投, 把消费能力耗在注定失败的消息上。
//
// 步骤如下:
//  1. 反序列化, 失败即丢弃
//  2. 字段校验, 失败即丢弃
//  3. 落库: 建订单 + DB 条件扣减(同一事务)
//  4. 按错误类型分流
func (w *Worker) Handle(ctx context.Context, body []byte, reconsumeTimes int32) Ack {
	w.counters.Consumed.Add(1)

	// 步骤 1: 反序列化
	var msg OrderMessage
	if err := json.Unmarshal(body, &msg); err != nil {
		// 格式错误重投也没用, 而且连请求号都解析不出来, 无法回补库存。
		// 这部分库存只能靠对账修复, 所以必须留下完整日志。
		w.counters.Malformed.Add(1)
		w.logger.Error("下单消息解析失败, 已丢弃",
			slog.String("err", err.Error()),
			slog.String("body", truncate(string(body), 256)))
		return AckSuccess
	}

	// 步骤 2: 字段校验
	if err := msg.validate(); err != nil {
		w.counters.Malformed.Add(1)
		w.logger.Error("下单消息字段非法, 已丢弃",
			slog.String("requestID", msg.RequestID),
			slog.String("err", err.Error()))
		return AckSuccess
	}

	// 步骤 3: 落库
	now := time.Now()
	order := &store.Order{
		OrderNo:    newOrderNo(now),
		RequestID:  msg.RequestID,
		ActivityID: msg.ActivityID,
		UserID:     msg.UserID,
		Qty:        msg.Qty,
		AmountFen:  msg.PriceFen * msg.Qty,
		Status:     store.OrderStatusUnpaid,
		ExpireAt:   now.Add(w.svc.opts.PayExpire),
		CreatedAt:  now,
	}
	err := w.svc.repo.CreateOrder(ctx, order)

	// 步骤 4: 分流
	switch {
	case err == nil:
		w.counters.Succeeded.Add(1)
		w.svc.registerClosing(ctx, order)
		w.saveResult(ctx, msg, store.Result{
			RequestID: msg.RequestID,
			Status:    store.ResultSuccess,
			OrderNo:   order.OrderNo,
		})
		return AckSuccess

	case errors.Is(err, store.ErrDuplicateRequest):
		// 重复消息: MQ 至少一次投递的必然结果, 不是异常。
		// 库存已经记在首单上, 这里绝对不能回补, 否则库存凭空多出一份。
		return w.handleDuplicate(ctx, msg)

	case errors.Is(err, store.ErrSoldOut), errors.Is(err, store.ErrUserLimitExceeded):
		// 确定性失败: 重投多少次结论都一样, 立刻回补并给出结论
		w.counters.Rejected.Add(1)
		info := Describe(err)
		w.svc.refund(ctx, Request{
			ActivityID: msg.ActivityID,
			UserID:     msg.UserID,
			Qty:        msg.Qty,
			RequestID:  msg.RequestID,
		})
		w.saveResult(ctx, msg, store.Result{
			RequestID: msg.RequestID,
			Status:    store.ResultFailed,
			Code:      info.Code,
			Message:   err.Error(),
		})
		return AckSuccess

	default:
		return w.handleTransientFailure(ctx, msg, err, reconsumeTimes)
	}
}

// handleDuplicate 处理重复消息。
//
// 若首单还查不到(极端时序: 上一次已提交事务但还没写结果就宕机),
// 说明状态尚未稳定, 交回 MQ 稍后再来, 而不是谎报失败。
func (w *Worker) handleDuplicate(ctx context.Context, msg OrderMessage) Ack {
	exist, qErr := w.svc.repo.GetOrderByRequestID(ctx, msg.RequestID)
	if qErr != nil {
		w.logger.Warn("重复消息查询首单失败, 稍后重试",
			slog.String("requestID", msg.RequestID),
			slog.String("err", qErr.Error()))
		return AckRetry
	}
	w.counters.Idempotent.Add(1)
	// 补登记一次关单任务: 上一次可能在落库成功后、登记关单前就宕机了。
	// 登记本身是幂等的(ZSET member 唯一), 重复登记不会产生两条任务。
	w.svc.registerClosing(ctx, exist)
	w.saveResult(ctx, msg, store.Result{
		RequestID: msg.RequestID,
		Status:    store.ResultSuccess,
		OrderNo:   exist.OrderNo,
	})
	return AckSuccess
}

// handleTransientFailure 处理暂时性失败。
//
// 重试交给 MQ 自己做(RocketMQ 按延迟级别逐级退避, 比自旋重试友好);
// 重试次数耗尽后才回补库存并写失败结果, 因为在此之前这单仍有成功的可能,
// 提前回补会让同一份库存被两个人拿到。
func (w *Worker) handleTransientFailure(ctx context.Context, msg OrderMessage, cause error, reconsumeTimes int32) Ack {
	if reconsumeTimes < w.maxReconsumeTimes {
		w.counters.Retried.Add(1)
		w.logger.Warn("下单暂时性失败, 交回 MQ 重投",
			slog.String("requestID", msg.RequestID),
			slog.Int("reconsumeTimes", int(reconsumeTimes)),
			slog.String("err", cause.Error()))
		return AckRetry
	}

	w.counters.DeadLetter.Add(1)
	w.logger.Error("重试已耗尽, 回补库存并转入死信",
		slog.String("requestID", msg.RequestID),
		slog.Int("reconsumeTimes", int(reconsumeTimes)),
		slog.String("err", cause.Error()))

	w.svc.refund(ctx, Request{
		ActivityID: msg.ActivityID,
		UserID:     msg.UserID,
		Qty:        msg.Qty,
		RequestID:  msg.RequestID,
	})
	w.saveResult(ctx, msg, store.Result{
		RequestID: msg.RequestID,
		Status:    store.ResultFailed,
		Code:      "DEAD_LETTER",
		Message:   "系统繁忙, 下单未成功, 库存已释放",
	})
	return AckSuccess
}

// saveResult 写入处理结果。
//
// 写结果失败时不改变消费结论: 订单已经落库了, 为了写结果去重投消息毫无意义,
// 只会命中幂等分支再写一次。客户端轮询查不到结果时, 前端应引导用户去订单列表 ——
// 结果表是加速查询的辅助设施, 订单表才是事实来源。
func (w *Worker) saveResult(ctx context.Context, msg OrderMessage, r store.Result) {
	if err := w.svc.results.Save(ctx, msg.ActivityID, r); err != nil {
		w.logger.Error("写入下单结果失败",
			slog.String("requestID", msg.RequestID),
			slog.String("err", err.Error()))
	}
}

// truncate 截断过长的字符串, 避免日志被单条消息刷爆。
func truncate(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return s[:max] + "...(truncated)"
}
