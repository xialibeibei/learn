package mq

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/apache/rocketmq-client-go/v2/primitive"
)

// delayLevels 是 RocketMQ 4.x 内置的 18 个固定延迟级别。
//
// 这是 RocketMQ 4.x 一个**必须知道**的限制: 它不支持任意时长的延迟消息,
// 只支持这 18 个档位, 由 broker 配置项 messageDelayLevel 定义, 默认值即下表。
// 实现上每个级别对应一条内部队列(SCHEDULE_TOPIC_XXXX 下的 queueId),
// broker 用定时任务按序扫描, 所以档位是固定的、不能任意插值。
//
// 需要任意精度的延迟有三条路:
//  1. 升级到 RocketMQ 5.x, 它支持定时消息(精确到秒)
//  2. 改 broker 的 messageDelayLevel 加档位 —— 要重启 broker, 且是全局影响
//  3. 用「最接近的级别 + 到期校验 + 未到期续投」逼近, 也就是本 demo 的做法
var delayLevels = []time.Duration{
	1 * time.Second,  // level 1
	5 * time.Second,  // level 2
	10 * time.Second, // level 3
	30 * time.Second, // level 4
	1 * time.Minute,  // level 5
	2 * time.Minute,  // level 6
	3 * time.Minute,  // level 7
	4 * time.Minute,  // level 8
	5 * time.Minute,  // level 9
	6 * time.Minute,  // level 10
	7 * time.Minute,  // level 11
	8 * time.Minute,  // level 12
	9 * time.Minute,  // level 13
	10 * time.Minute, // level 14
	20 * time.Minute, // level 15
	30 * time.Minute, // level 16
	1 * time.Hour,    // level 17
	2 * time.Hour,    // level 18
}

// MaxDelay 是单条延迟消息能表达的最长延迟, 即 level 18。
//
// 超过这个时长的延迟必须靠「续投」实现: 先按 MaxDelay 投一次,
// 消费时发现还没到期, 就用剩余时长再投一次。
const MaxDelay = 2 * time.Hour

// DelayLevel 返回能覆盖 delay 的最小级别, delay <= 0 时返回 0 表示不延迟。
//
// 这里刻意选择**向上取整**(最小的 >= delay 的级别), 而不是向下取整:
// 向下取整会让消息在订单到期前就被消费, 那次消费必然判定「未到期」而空转一趟,
// 白白浪费一次消费与一次续投。向上取整虽然会晚一点, 但那段间隙由
// ZSET 兜底扫描覆盖, 不影响关单的及时性。
//
// delay 超过 MaxDelay 时返回 18(最大级别), 由消费端续投补足剩余时长。
func DelayLevel(delay time.Duration) int {
	if delay <= 0 {
		return 0
	}
	for i, d := range delayLevels {
		if delay <= d {
			return i + 1
		}
	}
	return len(delayLevels)
}

// LevelDuration 返回指定级别对应的延迟时长, 级别非法时返回 0。
func LevelDuration(level int) time.Duration {
	if level < 1 || level > len(delayLevels) {
		return 0
	}
	return delayLevels[level-1]
}

// PublishDelay 发送一条延迟消息, 返回 broker 分配的消息 id。
//
// delay <= 0 时退化成普通消息立即投递 —— 这是必要的兜底:
// 订单可能在消息投出去之前就已经到期(比如支付时长配得极短, 或者机器卡了一下),
// 此时不能因为「算不出级别」而不投, 那会让这单彻底失去关单通道。
//
// 由于级别是固定档位, 实际延迟几乎不可能正好等于 delay,
// **消费端必须自己再校验一次是否真的到期**, 不能信任消息到达的时间。
func (p *Producer) PublishDelay(ctx context.Context, key string, body []byte, delay time.Duration) (string, error) {
	if key == "" {
		return "", errors.New("消息 key 不能为空")
	}
	if len(body) == 0 {
		return "", errors.New("消息体不能为空")
	}

	msg := primitive.NewMessage(p.topic, body).WithKeys([]string{key})
	if level := DelayLevel(delay); level > 0 {
		msg.WithDelayTimeLevel(level)
	}

	res, err := p.p.SendSync(ctx, msg)
	if err != nil {
		return "", fmt.Errorf("发送延迟消息失败: %w", err)
	}
	if res.Status != primitive.SendOK {
		return "", fmt.Errorf("延迟消息发送结果异常, status=%v", res.Status)
	}
	return res.MsgID, nil
}
