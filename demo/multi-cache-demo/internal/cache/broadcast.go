package cache

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"
)

// InvalidateMsg 是失效广播消息。
//
// 带上 From 与 At 两个字段是有用的:
//   - From 用于跳过自己发出的消息(本实例在发布前已经删过本地缓存)
//   - At 用于在排查时判断「这条失效到底晚了多久」, 也便于统计广播延迟
type InvalidateMsg struct {
	Key  string `json:"key"`
	From string `json:"from"`
	At   int64  `json:"at"` // 毫秒时间戳
}

// Broadcaster 是失效广播的抽象。
//
// 抽成接口是因为广播链路本身就是可替换的: demo 里用 Redis Pub/Sub(最常见),
// 对可靠性要求更高时换成 MQ 广播消费(每个实例一个 consumer group)即可,
// 上层 MultiCache 的逻辑一行都不用改。
type Broadcaster interface {
	// Publish 发布一条失效消息。
	Publish(ctx context.Context, msg InvalidateMsg) error
	// Subscribe 订阅失效消息, 立即返回, 消息在后台协程中投递给 fn。
	Subscribe(ctx context.Context, fn func(InvalidateMsg)) error
	// Close 释放订阅资源。
	Close() error
}

// RedisBroadcaster 基于 Redis Pub/Sub 的失效广播。
//
// 必须清楚它的三个缺陷, 否则会把它当成可靠链路来用:
//
//  1. **无持久化、无 ACK**: 实例重启、网络抖动、长时间 GC 停顿期间的消息直接丢失,
//     该实例的 L1 会一直留着旧值直到 TTL 到期。所以短 TTL 是必选兜底, 广播只是加速收敛。
//  2. **Cluster 下广播放大**: Redis 7.0 之前 PUBLISH 会扩散到集群所有节点,
//     高频失效会吃掉节点间带宽。7.0+ 可以用 sharded pub/sub(SPUBLISH/SSUBSCRIBE),
//     消息只在所属 slot 的分片内传播 —— 对应下面的 Sharded 选项。
//  3. **与回填之间无序**: 失效消息可能早于「慢回源写回旧值」到达, 这不是广播能解决的,
//     要靠墓碑(localcache.Tombstone)。
type RedisBroadcaster struct {
	cli     redis.UniversalClient
	channel string
	sharded bool
	logger  *slog.Logger

	mu  sync.Mutex
	sub *redis.PubSub
}

// NewRedisBroadcaster 创建 Redis Pub/Sub 广播器。
func NewRedisBroadcaster(cli redis.UniversalClient, channel string, sharded bool, logger *slog.Logger) (*RedisBroadcaster, error) {
	if cli == nil {
		return nil, errors.New("redis 客户端不能为空")
	}
	if channel == "" {
		return nil, errors.New("失效广播频道不能为空")
	}
	if logger == nil {
		logger = slog.Default()
	}
	return &RedisBroadcaster{cli: cli, channel: channel, sharded: sharded, logger: logger}, nil
}

// Publish 发布失效消息。
//
// 发布失败只记日志不返回给业务: 广播是「加速收敛」的手段, 不该让一次商品编辑
// 因为 Pub/Sub 抖动而失败 —— 真正的兜底是 TTL。
func (b *RedisBroadcaster) Publish(ctx context.Context, msg InvalidateMsg) error {
	payload, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	if b.sharded {
		return b.cli.SPublish(ctx, b.channel, payload).Err()
	}
	return b.cli.Publish(ctx, b.channel, payload).Err()
}

// Subscribe 订阅失效消息。
//
// 完整流程:
//  1. 建立订阅(sharded 模式走 SSUBSCRIBE)
//  2. 起后台协程消费消息, 反序列化后交给 fn
//  3. ctx 取消时关闭订阅退出
//
// go-redis 的 PubSub 断线会自动重连, 但**重连期间的消息不会补发**, 这正是
// L1 必须配短 TTL 的原因。
func (b *RedisBroadcaster) Subscribe(ctx context.Context, fn func(InvalidateMsg)) error {
	if fn == nil {
		return errors.New("失效处理函数不能为空")
	}

	var sub *redis.PubSub
	if b.sharded {
		sub = b.cli.SSubscribe(ctx, b.channel)
	} else {
		sub = b.cli.Subscribe(ctx, b.channel)
	}
	if _, err := sub.Receive(ctx); err != nil { // 先确认订阅成功再进循环
		_ = sub.Close()
		return err
	}

	b.mu.Lock()
	b.sub = sub
	b.mu.Unlock()

	go func() {
		ch := sub.Channel()
		for {
			select {
			case <-ctx.Done():
				_ = sub.Close()
				return
			case m, ok := <-ch:
				if !ok {
					return
				}
				var msg InvalidateMsg
				if err := json.Unmarshal([]byte(m.Payload), &msg); err != nil {
					b.logger.Warn("失效消息解析失败", slog.String("payload", m.Payload))
					continue
				}
				fn(msg)
			}
		}
	}()
	return nil
}

// Close 关闭订阅。
func (b *RedisBroadcaster) Close() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.sub != nil {
		return b.sub.Close()
	}
	return nil
}

// LocalBroadcaster 是进程内广播器, 用于单元测试与单进程内模拟多实例。
//
// 它的语义比 Redis Pub/Sub 更强(同步投递、不丢消息), 所以**不能**用它的表现
// 去推断线上行为; 它的价值在于让层间一致性的用例变得确定、可重复。
type LocalBroadcaster struct {
	mu       sync.RWMutex
	handlers []func(InvalidateMsg)
	closed   bool
	// Delay 可以人为放大广播延迟, 用来演示「广播越慢, 不一致窗口越大」
	Delay time.Duration
}

// NewLocalBroadcaster 创建进程内广播器。
func NewLocalBroadcaster() *LocalBroadcaster { return &LocalBroadcaster{} }

// Publish 同步投递给所有订阅者(Delay > 0 时异步延迟投递)。
func (b *LocalBroadcaster) Publish(_ context.Context, msg InvalidateMsg) error {
	b.mu.RLock()
	defer b.mu.RUnlock()
	if b.closed {
		return errors.New("广播器已关闭")
	}
	for _, h := range b.handlers {
		h := h
		if b.Delay > 0 {
			go func() {
				time.Sleep(b.Delay)
				h(msg)
			}()
			continue
		}
		h(msg)
	}
	return nil
}

// Subscribe 注册一个订阅者。
func (b *LocalBroadcaster) Subscribe(_ context.Context, fn func(InvalidateMsg)) error {
	if fn == nil {
		return errors.New("失效处理函数不能为空")
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.handlers = append(b.handlers, fn)
	return nil
}

// Close 关闭广播器。
func (b *LocalBroadcaster) Close() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.closed = true
	b.handlers = nil
	return nil
}
