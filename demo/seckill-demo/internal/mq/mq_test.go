// Package mq RocketMQ 封装层测试
//
// ==================== 测试说明 ====================
// 本文件只测不需要连接 broker 的部分: 配置校验与消费结果枚举。
// 真正的收发链路依赖运行中的 RocketMQ, 由 docker-compose 起环境后手工验证;
// 而业务侧的消费判断逻辑已经在 internal/seckill/worker_test.go 里脱离 broker 覆盖。
//
// 测试覆盖内容：
// 1. 生产者配置的各项校验(地址、组名、主题、超时、重试次数)
// 2. 消费者配置的各项校验(并发度、重投次数、消费超时)
// 3. 合法配置能通过校验
// 4. 空处理函数被拒绝
// 5. Ack 枚举值区分正确
//
// 运行测试：go test ./internal/mq/... -v
// ==================================================
package mq

import (
	"testing"
	"time"
)

// validProducerConfig 返回一份合法的生产者配置。
func validProducerConfig() ProducerConfig {
	return ProducerConfig{
		NameServers: []string{"127.0.0.1:9876"},
		Group:       "g",
		Topic:       "t",
		SendTimeout: 3 * time.Second,
		Retry:       2,
	}
}

// validConsumerConfig 返回一份合法的消费者配置。
func validConsumerConfig() ConsumerConfig {
	return ConsumerConfig{
		NameServers:       []string{"127.0.0.1:9876"},
		Group:             "g",
		Topic:             "t",
		Goroutines:        4,
		MaxReconsumeTimes: 3,
		ConsumeTimeout:    time.Minute,
	}
}

// TestProducerConfigValidate 测试生产者配置校验
//
// 【功能点】验证非法配置在启动阶段就被拦下, 而不是等到发消息时才报错
// 【测试流程】
// 1. 合法配置应当通过
// 2. 逐项制造非法值, 断言每一项都被拦截
func TestProducerConfigValidate(t *testing.T) {
	// 步骤 1
	cfg := validProducerConfig()
	if err := cfg.validate(); err != nil {
		t.Fatalf("合法配置不应报错: %v", err)
	}

	// 步骤 2
	cases := []struct {
		name  string
		mutch func(*ProducerConfig)
	}{
		{"地址为空", func(c *ProducerConfig) { c.NameServers = nil }},
		{"组名为空", func(c *ProducerConfig) { c.Group = "" }},
		{"主题为空", func(c *ProducerConfig) { c.Topic = "" }},
		{"超时为零", func(c *ProducerConfig) { c.SendTimeout = 0 }},
		{"重试为负", func(c *ProducerConfig) { c.Retry = -1 }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := validProducerConfig()
			tc.mutch(&c)
			if err := c.validate(); err == nil {
				t.Fatalf("%s 应当报错", tc.name)
			}
		})
	}
}

// TestConsumerConfigValidate 测试消费者配置校验
//
// 【功能点】验证消费者的非法配置被拦截, 尤其是并发度 —— 它直接决定削峰后的落库速率
// 【测试流程】
// 1. 合法配置应当通过
// 2. 逐项制造非法值, 断言每一项都被拦截
func TestConsumerConfigValidate(t *testing.T) {
	cfg := validConsumerConfig()
	if err := cfg.validate(); err != nil {
		t.Fatalf("合法配置不应报错: %v", err)
	}

	cases := []struct {
		name  string
		mutch func(*ConsumerConfig)
	}{
		{"地址为空", func(c *ConsumerConfig) { c.NameServers = nil }},
		{"组名为空", func(c *ConsumerConfig) { c.Group = "" }},
		{"主题为空", func(c *ConsumerConfig) { c.Topic = "" }},
		{"并发度为零", func(c *ConsumerConfig) { c.Goroutines = 0 }},
		{"重投次数为负", func(c *ConsumerConfig) { c.MaxReconsumeTimes = -1 }},
		{"消费超时为零", func(c *ConsumerConfig) { c.ConsumeTimeout = 0 }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := validConsumerConfig()
			tc.mutch(&c)
			if err := c.validate(); err == nil {
				t.Fatalf("%s 应当报错", tc.name)
			}
		})
	}
}

// TestNewConsumerRejectsNilHandler 测试空处理函数被拒绝
//
// 【功能点】验证没有处理函数时不会创建出一个「收到消息就丢」的消费者
// 【测试流程】
// 1. 用合法配置但传入 nil 处理函数
// 2. 断言返回错误
func TestNewConsumerRejectsNilHandler(t *testing.T) {
	if _, err := NewConsumer(validConsumerConfig(), nil); err == nil {
		t.Fatal("空处理函数应当报错")
	}
}

// TestAckValues 测试消费结果枚举
//
// 【功能点】验证两个 Ack 取值互不相同, 防止将来插入枚举值时意外重合
// 【测试流程】
// 1. 断言 AckSuccess 与 AckRetry 不相等
func TestAckValues(t *testing.T) {
	if AckSuccess == AckRetry {
		t.Fatal("AckSuccess 与 AckRetry 不能相等, 否则重投判断会失效")
	}
}
