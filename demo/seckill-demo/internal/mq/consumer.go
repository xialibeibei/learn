package mq

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/apache/rocketmq-client-go/v2"
	"github.com/apache/rocketmq-client-go/v2/consumer"
	"github.com/apache/rocketmq-client-go/v2/primitive"
)

// Ack 是消费结果, 与具体 MQ 实现解耦, 只表达「这条消息该不该重投」。
type Ack int

const (
	// AckSuccess 消费完成(无论业务成功还是确定性失败), 提交位点不再重投。
	AckSuccess Ack = iota
	// AckRetry 遇到可重试的瞬时故障, 交还给 broker 稍后重投。
	//
	// RocketMQ 会把消息投进 %RETRY%<consumerGroup> 重试主题, 并按重试次数
	// 逐级拉长延迟(1s/5s/10s/30s/1m...), 天然实现了退避重试。
	AckRetry
)

// HandlerFunc 是业务消费逻辑。
//
// reconsumeTimes 是该消息已被重投的次数, 业务据此判断是否该放弃重试转入死信处理。
type HandlerFunc func(ctx context.Context, body []byte, reconsumeTimes int32) Ack

// ConsumerConfig 消费者配置。
type ConsumerConfig struct {
	NameServers []string
	Group       string
	Topic       string
	// Goroutines 是并发消费的协程数, 决定了落库的并发度。
	// 它就是「削峰」里的那个「峰被削成多平」——调大吞吐高但 DB 压力大。
	Goroutines int
	// MaxReconsumeTimes 超过该次数后 RocketMQ 会把消息投入死信队列 %DLQ%<group>。
	//
	// 注意: 本 demo 在业务侧就按该次数做了终态处理(回补库存 + 写失败结果),
	// 正常不会真的走到 DLQ。这里配置它是为了兜底 —— 万一业务侧处理也异常,
	// 消息不会无限重投。
	MaxReconsumeTimes int32
	// ConsumeTimeout 单条消息的最大消费时长。
	ConsumeTimeout time.Duration
}

// Consumer 是下单消息的消费者。
type Consumer struct {
	c rocketmq.PushConsumer
}

// NewConsumer 创建消费者并订阅主题, 返回后需再调用 Start 才开始消费。
//
// 完整流程:
//  1. 校验配置
//  2. 用集群消费模式构造 PushConsumer, 保证一条消息只被一个实例处理
//  3. 订阅主题, 把 MQ 的消费结果翻译成与实现无关的 Ack
func NewConsumer(cfg ConsumerConfig, handler HandlerFunc) (*Consumer, error) {
	// 步骤 1: 校验
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	if handler == nil {
		return nil, errors.New("消费处理函数不能为空")
	}

	// 步骤 2: 构造
	// Clustering 是集群消费: 同一个 group 内一条消息只投给一个实例。
	// 下单绝不能用 Broadcasting, 否则每个实例都会建一次单。
	c, err := rocketmq.NewPushConsumer(
		consumer.WithNameServer(primitive.NamesrvAddr(cfg.NameServers)),
		consumer.WithGroupName(cfg.Group),
		consumer.WithConsumerModel(consumer.Clustering),
		// 新消费组从最早的消息开始消费, 避免服务重启期间投递的消息被跳过。
		// 已有位点的消费组不受影响, 仍然从上次提交的位点续消费。
		consumer.WithConsumeFromWhere(consumer.ConsumeFromFirstOffset),
		consumer.WithConsumeGoroutineNums(cfg.Goroutines),
		// 一次只取一条: 下单是有副作用的操作, 批量消费时一条失败会牵连整批重投
		consumer.WithConsumeMessageBatchMaxSize(1),
		consumer.WithMaxReconsumeTimes(cfg.MaxReconsumeTimes),
		consumer.WithConsumeTimeout(cfg.ConsumeTimeout),
	)
	if err != nil {
		return nil, fmt.Errorf("创建 RocketMQ 消费者失败: %w", err)
	}

	// 步骤 3: 订阅
	err = c.Subscribe(cfg.Topic, consumer.MessageSelector{},
		func(ctx context.Context, msgs ...*primitive.MessageExt) (consumer.ConsumeResult, error) {
			for _, msg := range msgs {
				if handler(ctx, msg.Body, msg.ReconsumeTimes) == AckRetry {
					// 整批里只要有一条需要重试就返回重投。
					// 因为上面配了 batchMaxSize=1, 这里实际每批只有一条, 不会误伤。
					return consumer.ConsumeRetryLater, nil
				}
			}
			return consumer.ConsumeSuccess, nil
		})
	if err != nil {
		return nil, fmt.Errorf("订阅主题 %s 失败: %w", cfg.Topic, err)
	}
	return &Consumer{c: c}, nil
}

// Start 开始消费。
func (c *Consumer) Start() error {
	if err := c.c.Start(); err != nil {
		return fmt.Errorf("启动 RocketMQ 消费者失败: %w", err)
	}
	return nil
}

// Close 停止消费。
//
// 停止后未 ACK 的消息会由 broker 重投给其他实例, 所以消费逻辑必须幂等。
func (c *Consumer) Close() error {
	if c == nil || c.c == nil {
		return nil
	}
	if err := c.c.Shutdown(); err != nil {
		return fmt.Errorf("关闭 RocketMQ 消费者失败: %w", err)
	}
	return nil
}

// validate 校验消费者配置。
func (c *ConsumerConfig) validate() error {
	if len(c.NameServers) == 0 {
		return errors.New("rocketmq.nameServers 不能为空")
	}
	if c.Group == "" {
		return errors.New("rocketmq.consumerGroup 不能为空")
	}
	if c.Topic == "" {
		return errors.New("rocketmq.topic 不能为空")
	}
	if c.Goroutines <= 0 {
		return fmt.Errorf("rocketmq.consumeGoroutines 必须大于 0, 当前 %d", c.Goroutines)
	}
	if c.MaxReconsumeTimes < 0 {
		return fmt.Errorf("rocketmq.maxReconsumeTimes 不能为负, 当前 %d", c.MaxReconsumeTimes)
	}
	if c.ConsumeTimeout <= 0 {
		return fmt.Errorf("rocketmq.consumeTimeout 必须大于 0, 当前 %s", c.ConsumeTimeout)
	}
	return nil
}
