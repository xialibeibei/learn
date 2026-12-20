package seckill

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"sync/atomic"
	"time"
)

// CloseWorkerCounters 是关单消费端的观测计数。
type CloseWorkerCounters struct {
	Consumed  atomic.Int64 // 收到的关单消息数(含重投)
	Requeued  atomic.Int64 // 未到期被续投的次数
	Retried   atomic.Int64 // 处理失败交回 MQ 重投的次数
	Dropped   atomic.Int64 // 重试耗尽被丢弃, 交由兜底扫描处理
	Malformed atomic.Int64 // 消息格式错误
}

// CloseWorker 是超时关单的延迟消息消费端。
//
// 它是关单的**及时通道**: 订单到期时消息刚好到达, 立刻关单回补库存。
// 但它不承担正确性责任 —— 消息丢了、重试耗尽了都只记日志然后丢弃,
// 正确性由 ZSET 兜底扫描保证。这个分工让这里的错误处理可以非常简单。
type CloseWorker struct {
	closer *Closer
	// publisher 用于「未到期续投」, 为 nil 时未到期的消息只靠 ZSET 兜底
	publisher ClosePublisher
	// maxReconsumeTimes 超过即放弃, 转由兜底扫描处理
	maxReconsumeTimes int32

	logger   *slog.Logger
	counters CloseWorkerCounters
}

// NewCloseWorker 创建关单消费者。
func NewCloseWorker(closer *Closer, publisher ClosePublisher, maxReconsumeTimes int32, logger *slog.Logger) (*CloseWorker, error) {
	if closer == nil {
		return nil, errors.New("关单执行器不能为空")
	}
	if maxReconsumeTimes < 0 {
		return nil, errors.New("最大重投次数不能为负")
	}
	if logger == nil {
		logger = slog.Default()
	}
	return &CloseWorker{
		closer:            closer,
		publisher:         publisher,
		maxReconsumeTimes: maxReconsumeTimes,
		logger:            logger,
	}, nil
}

// Counters 返回关单消费端计数器。
func (w *CloseWorker) Counters() *CloseWorkerCounters { return &w.counters }

// Handle 处理一条关单延迟消息。
//
// 步骤如下:
//  1. 反序列化与校验, 失败即丢弃(ZSET 里还有同一份任务)
//  2. 执行关单
//  3. 未到期则按剩余时长续投, 补足 18 个固定级别覆盖不到的时长
//  4. 处理失败交回 MQ 重投, 重试耗尽后丢弃, 交由兜底扫描接管
func (w *CloseWorker) Handle(ctx context.Context, body []byte, reconsumeTimes int32) Ack {
	w.counters.Consumed.Add(1)

	// 步骤 1: 解析与校验
	var msg CloseMessage
	if err := json.Unmarshal(body, &msg); err != nil {
		w.counters.Malformed.Add(1)
		w.logger.Error("关单消息解析失败, 已丢弃, 将由兜底扫描处理",
			slog.String("err", err.Error()),
			slog.String("body", truncate(string(body), 256)))
		return AckSuccess
	}
	if err := msg.validate(); err != nil {
		w.counters.Malformed.Add(1)
		w.logger.Error("关单消息字段非法, 已丢弃, 将由兜底扫描处理",
			slog.String("orderNo", msg.OrderNo),
			slog.String("err", err.Error()))
		return AckSuccess
	}

	// 步骤 2: 关单
	outcome, err := w.closer.Settle(ctx, msg.ActivityID, msg.OrderNo)
	if err != nil {
		// 步骤 4: 暂时性失败
		return w.retryOrDrop(msg, err, reconsumeTimes)
	}

	// 步骤 3: 未到期则续投
	if outcome == OutcomeNotDue {
		w.requeue(ctx, msg)
	}

	// 渠道暂时确认不了这单收没收到钱, 交回 MQ 稍后再试。
	// 重试耗尽后丢弃也没关系, ZSET 里的任务还在, 兜底扫描会一直重试到渠道恢复
	if outcome == OutcomeChannelPending {
		return w.retryOrDrop(msg, errChannelPending, reconsumeTimes)
	}
	return AckSuccess
}

// errChannelPending 用于把「渠道未确认」并入统一的重试计数与日志。
var errChannelPending = errors.New("渠道未确认订单收款状态, 暂缓关单")

// requeue 按剩余时长续投一条关单消息。
//
// 什么时候会走到这里:
//  1. 支付时长超过 2 小时 —— 单条延迟消息最多只能延迟 2 小时
//  2. 支付时长落在两个级别之间且被向上取整后仍有偏差
//  3. 订单的 expire_at 被业务改晚了(比如延长支付时限)
//
// 续投失败不算事故: ZSET 里的任务已经被 Settle 按真实到期时间重排过了,
// 兜底扫描到时候会处理它。
func (w *CloseWorker) requeue(ctx context.Context, msg CloseMessage) {
	w.counters.Requeued.Add(1)
	if w.publisher == nil {
		return
	}

	remain := time.Until(msg.DueAt())
	body, err := json.Marshal(msg)
	if err != nil {
		w.logger.Warn("续投关单消息序列化失败",
			slog.String("orderNo", msg.OrderNo),
			slog.String("err", err.Error()))
		return
	}
	if _, err := w.publisher.PublishDelay(ctx, msg.OrderNo, body, remain); err != nil {
		w.logger.Warn("续投关单消息失败, 将由兜底扫描处理",
			slog.String("orderNo", msg.OrderNo),
			slog.String("err", err.Error()))
	}
}

// retryOrDrop 决定暂时性失败是重投还是放弃。
//
// 放弃是安全的, 这也是这条链路能设计得这么简单的原因:
// ZSET 里那条任务从来没被移除过(Settle 只在终态才移除), 租约到期后
// 兜底扫描会自然接管。相比之下, 死信队列在这里反而是多余的复杂度。
func (w *CloseWorker) retryOrDrop(msg CloseMessage, cause error, reconsumeTimes int32) Ack {
	if reconsumeTimes < w.maxReconsumeTimes {
		w.counters.Retried.Add(1)
		w.logger.Warn("关单失败, 交回 MQ 重投",
			slog.String("orderNo", msg.OrderNo),
			slog.Int("reconsumeTimes", int(reconsumeTimes)),
			slog.String("err", cause.Error()))
		return AckRetry
	}

	w.counters.Dropped.Add(1)
	w.logger.Error("关单重试已耗尽, 丢弃消息, 交由兜底扫描处理",
		slog.String("orderNo", msg.OrderNo),
		slog.String("err", cause.Error()))
	return AckSuccess
}
