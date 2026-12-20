// Package mq 封装 RocketMQ 的生产与消费, 只负责消息收发, 不含任何业务逻辑。
//
// 分层约定: 本包不 import 业务包, 业务包也不 import 本包,
// 两者在 cmd/server 里由 main 装配起来。这样业务逻辑可以脱离 RocketMQ 单测。
package mq

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/apache/rocketmq-client-go/v2"
	"github.com/apache/rocketmq-client-go/v2/primitive"
	"github.com/apache/rocketmq-client-go/v2/producer"
)

// ProducerConfig 生产者配置。
type ProducerConfig struct {
	NameServers []string
	Group       string
	Topic       string
	SendTimeout time.Duration
	// Retry 是同步发送失败后的客户端重试次数。
	// 秒杀场景不宜设太大: 发送重试会拉长下单接口的响应时间, 而请求本身有超时。
	Retry int
}

// Producer 是下单消息的生产者。
type Producer struct {
	p     rocketmq.Producer
	topic string
}

// NewProducer 创建并启动生产者。
//
// 完整流程:
//  1. 校验配置
//  2. 按配置构造生产者
//  3. 启动(此时会连 nameserver 拉取路由, 连不上会直接报错)
func NewProducer(cfg ProducerConfig) (*Producer, error) {
	// 步骤 1: 校验
	if err := cfg.validate(); err != nil {
		return nil, err
	}

	// 步骤 2: 构造
	p, err := rocketmq.NewProducer(
		producer.WithNameServer(primitive.NamesrvAddr(cfg.NameServers)),
		producer.WithGroupName(cfg.Group),
		producer.WithSendMsgTimeout(cfg.SendTimeout),
		producer.WithRetry(cfg.Retry),
	)
	if err != nil {
		return nil, fmt.Errorf("创建 RocketMQ 生产者失败: %w", err)
	}

	// 步骤 3: 启动
	if err := p.Start(); err != nil {
		return nil, fmt.Errorf("启动 RocketMQ 生产者失败: %w", err)
	}
	return &Producer{p: p, topic: cfg.Topic}, nil
}

// Publish 同步发送一条消息, 返回 broker 分配的消息 id。
//
// 这里刻意用**同步发送**而不是异步或 oneway:
// 秒杀已经在 Redis 里预扣了库存, 只有确认消息真的进了 broker, 这次预扣才算有主。
// 发送失败时调用方必须回补库存, 否则这份库存就被永久占住, 变成少卖。
//
// key 用业务请求号, 便于在 RocketMQ 控制台按 key 反查某笔请求的投递情况。
func (p *Producer) Publish(ctx context.Context, key string, body []byte) (string, error) {
	if key == "" {
		return "", errors.New("消息 key 不能为空")
	}
	if len(body) == 0 {
		return "", errors.New("消息体不能为空")
	}

	msg := primitive.NewMessage(p.topic, body).WithKeys([]string{key})
	res, err := p.p.SendSync(ctx, msg)
	if err != nil {
		return "", fmt.Errorf("发送消息失败: %w", err)
	}
	if res.Status != primitive.SendOK {
		return "", fmt.Errorf("消息发送结果异常, status=%v", res.Status)
	}
	return res.MsgID, nil
}

// Close 关闭生产者。
func (p *Producer) Close() error {
	if p == nil || p.p == nil {
		return nil
	}
	if err := p.p.Shutdown(); err != nil {
		return fmt.Errorf("关闭 RocketMQ 生产者失败: %w", err)
	}
	return nil
}

// validate 校验生产者配置。
func (c *ProducerConfig) validate() error {
	if len(c.NameServers) == 0 {
		return errors.New("rocketmq.nameServers 不能为空")
	}
	if c.Group == "" {
		return errors.New("rocketmq.producerGroup 不能为空")
	}
	if c.Topic == "" {
		return errors.New("rocketmq.topic 不能为空")
	}
	if c.SendTimeout <= 0 {
		return fmt.Errorf("rocketmq.sendTimeout 必须大于 0, 当前 %s", c.SendTimeout)
	}
	if c.Retry < 0 {
		return fmt.Errorf("rocketmq.sendRetry 不能为负, 当前 %d", c.Retry)
	}
	return nil
}
