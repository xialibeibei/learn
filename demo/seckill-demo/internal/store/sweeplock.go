package store

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"github.com/redis/go-redis/v9"
)

// releaseLockScript 校验持有者后再删除, 避免误删别人的锁。
//
// 不能直接 DEL: 本实例的锁可能已经因为超时被自动释放, 并被另一个实例抢到,
// 此时直接 DEL 删掉的是别人的锁, 于是两个实例同时在扫表。
// 「比对 token 再删」这两步必须原子, 所以用 Lua。
const releaseLockScript = `
if redis.call('GET', KEYS[1]) == ARGV[1] then
  return redis.call('DEL', KEYS[1])
end
return 0
`

// sweepLockKey 返回扫表锁的 key。
func sweepLockKey(activityID int64) string {
	return fmt.Sprintf("seckill:{a:%d}:sweeplock", activityID)
}

// SweepLock 是一把粗粒度的互斥锁, 用来避免多个实例同时扫同一张表。
//
// **它是负载优化, 不是正确性机制。** 即便锁失效导致两个实例同时扫表,
// 关单的正确性依然由 CloseOrder 的条件更新保证 —— 只有拿到
// rowsAffected = 1 的那一方会回补库存。这一点决定了这里不需要
// Redlock、也不需要看门狗续期: 最坏后果只是多扫一遍, 不会多回补一次库存。
//
// 也正因为如此, TTL 只要略大于一轮扫描的耗时即可; 设短了会让锁在扫描
// 途中失效(退化成没锁), 设长了则实例宕机后要等更久才有人接手。
type SweepLock struct {
	cli     *redis.Client
	key     string
	ttl     time.Duration
	release *redis.Script

	// token 标识当前持有者, 每次抢锁重新生成
	token string
}

// NewSweepLock 创建扫表锁。
func NewSweepLock(cli *redis.Client, activityID int64, ttl time.Duration) (*SweepLock, error) {
	if cli == nil {
		return nil, errors.New("redis 客户端不能为空")
	}
	if activityID <= 0 {
		return nil, fmt.Errorf("活动 id 非法: %d", activityID)
	}
	if ttl <= 0 {
		return nil, fmt.Errorf("锁 TTL 必须大于 0, 当前 %s", ttl)
	}
	return &SweepLock{
		cli:     cli,
		key:     sweepLockKey(activityID),
		ttl:     ttl,
		release: redis.NewScript(releaseLockScript),
	}, nil
}

// TryAcquire 尝试抢锁, 抢不到立即返回 false 而不是等待。
//
// 扫表是周期性任务, 抢不到就说明别的实例正在扫, 这一轮跳过即可,
// 排队等待反而会让所有实例挤在一起、下一轮同时醒来。
func (l *SweepLock) TryAcquire(ctx context.Context) (bool, error) {
	token, err := newLockToken()
	if err != nil {
		return false, err
	}

	ok, err := l.cli.SetNX(ctx, l.key, token, l.ttl).Result()
	if err != nil {
		return false, fmt.Errorf("抢扫表锁失败: %w", err)
	}
	if !ok {
		return false, nil
	}
	l.token = token
	return true, nil
}

// Release 释放锁。未持有时是空操作。
func (l *SweepLock) Release(ctx context.Context) error {
	if l.token == "" {
		return nil
	}
	token := l.token
	l.token = ""

	if err := l.release.Run(ctx, l.cli, []string{l.key}, token).Err(); err != nil && !errors.Is(err, redis.Nil) {
		return fmt.Errorf("释放扫表锁失败: %w", err)
	}
	return nil
}

// newLockToken 生成一个随机的持有者标识。
func newLockToken() (string, error) {
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("生成锁标识失败: %w", err)
	}
	return hex.EncodeToString(buf), nil
}
