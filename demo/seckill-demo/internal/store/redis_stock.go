package store

import (
	"context"
	_ "embed"
	"errors"
	"fmt"

	"github.com/redis/go-redis/v9"
)

//go:embed lua/deduct.lua
var deductScriptSrc string

//go:embed lua/refund.lua
var refundScriptSrc string

// Lua 脚本的返回码, 与 lua/deduct.lua 中的约定保持一致。
const (
	codeSoldOut          = -1
	codeUserLimit        = -2
	codeStockNotInit     = -3
	codeDuplicateRequest = -4
)

// RedisStock 是基于 Redis 的预扣库存组件, 对应秒杀三层防线中的第一层。
//
// 注意它的定位: 这里的 Redis **不是缓存, 而是限流阀**。
// 它的作用是把百万级请求拦到与库存同一量级, 真正保证不超卖的是 MySQL 的
// 条件更新。因此本组件不做「缓存 miss 就回源 DB 重建」这类逻辑 —— 那恰恰
// 是超卖的根源。
type RedisStock struct {
	cli    *redis.Client
	deduct *redis.Script
	refund *redis.Script
}

// NewRedisStock 创建预扣库存组件。
//
// 使用 redis.Script 而不是裸 Eval: go-redis 会优先用 EVALSHA 执行,
// 只有在服务端没有缓存该脚本时才回退到 EVAL, 省掉每次传输脚本正文的开销。
func NewRedisStock(cli *redis.Client) (*RedisStock, error) {
	if cli == nil {
		return nil, errors.New("redis 客户端不能为空")
	}
	return &RedisStock{
		cli:    cli,
		deduct: redis.NewScript(deductScriptSrc),
		refund: redis.NewScript(refundScriptSrc),
	}, nil
}

// stockKey 返回库存 key。
//
// 三个 key 都用 {a:活动ID} 作为 hash tag 包起来, 保证在 Redis Cluster 下
// 落到同一个 slot —— Lua 脚本要求所有 KEYS 必须在同一节点上。
func stockKey(activityID int64) string {
	return fmt.Sprintf("seckill:{a:%d}:stock", activityID)
}

// boughtKey 返回记录每个用户已购数量的 hash key。
func boughtKey(activityID int64) string {
	return fmt.Sprintf("seckill:{a:%d}:bought", activityID)
}

// reqKey 返回记录请求处理状态的 hash key, 用于扣减与回补的幂等判断。
func reqKey(activityID int64) string {
	return fmt.Sprintf("seckill:{a:%d}:req", activityID)
}

// keysOf 返回某个活动涉及的全部 key。
func keysOf(activityID int64) []string {
	return []string{stockKey(activityID), boughtKey(activityID), reqKey(activityID)}
}

// Preheat 把库存写入 Redis, 活动开始前必须先调用。
//
// 特意不设置 TTL: 库存 key 一旦过期或被淘汰, 后续请求就会拿不到库存,
// 配合错误的「不存在就重新加载」逻辑会造成严重超卖。
func (s *RedisStock) Preheat(ctx context.Context, activityID, stock int64) error {
	if activityID <= 0 {
		return fmt.Errorf("活动 id 非法: %d", activityID)
	}
	if stock < 0 {
		return fmt.Errorf("库存不能为负: %d", stock)
	}
	if err := s.cli.Set(ctx, stockKey(activityID), stock, 0).Err(); err != nil {
		return fmt.Errorf("预热库存失败: %w", err)
	}
	return nil
}

// Reset 清空某个活动在 Redis 中的全部状态, 仅供 demo 反复压测使用。
func (s *RedisStock) Reset(ctx context.Context, activityID int64) error {
	if err := s.cli.Del(ctx, keysOf(activityID)...).Err(); err != nil {
		return fmt.Errorf("清理活动 %d 的 redis 数据失败: %w", activityID, err)
	}
	return nil
}

// Remain 返回 Redis 中的剩余库存。
//
// key 不存在时返回 ErrStockNotInit, 而不是 0 —— 「不存在」和「卖完了」
// 是两件完全不同的事, 不能混为一谈。
func (s *RedisStock) Remain(ctx context.Context, activityID int64) (int64, error) {
	v, err := s.cli.Get(ctx, stockKey(activityID)).Int64()
	if errors.Is(err, redis.Nil) {
		return 0, ErrStockNotInit
	}
	if err != nil {
		return 0, fmt.Errorf("查询剩余库存失败: %w", err)
	}
	return v, nil
}

// Deduct 原子预扣库存, 同时完成限购校验与请求幂等判断。
//
// 返回扣减后的剩余库存。业务性失败以 error 形式返回, 调用方需要用 errors.Is
// 区分处理:
//   - ErrSoldOut / ErrUserLimitExceeded: 确定性失败, 无需回补(本次没扣成功)
//   - ErrStockNotInit: 未预热或 key 被淘汰, 必须拒绝下单并告警
//   - ErrDuplicateRequest: 幂等命中, 说明该请求号之前已经扣减过
func (s *RedisStock) Deduct(ctx context.Context, activityID, userID, qty, limit int64, requestID string) (int64, error) {
	if err := validateDeductArgs(activityID, userID, qty, limit, requestID); err != nil {
		return 0, err
	}

	res, err := s.deduct.Run(ctx, s.cli, keysOf(activityID), userID, qty, limit, requestID).Int64()
	if err != nil {
		return 0, fmt.Errorf("执行预扣脚本失败: %w", err)
	}

	switch res {
	case codeSoldOut:
		return 0, ErrSoldOut
	case codeUserLimit:
		return 0, ErrUserLimitExceeded
	case codeStockNotInit:
		return 0, ErrStockNotInit
	case codeDuplicateRequest:
		return 0, ErrDuplicateRequest
	}
	if res < 0 {
		return 0, fmt.Errorf("预扣脚本返回未知状态码 %d", res)
	}
	return res, nil
}

// Refund 幂等回补预扣的库存。
//
// 只有状态为「已扣减」的请求才会被真正回补, 重复调用是安全的。
// 返回 true 表示本次确实执行了回补, false 表示幂等命中无需回补。
func (s *RedisStock) Refund(ctx context.Context, activityID, userID, qty int64, requestID string) (bool, error) {
	if activityID <= 0 || userID <= 0 || qty <= 0 || requestID == "" {
		return false, fmt.Errorf("回补参数非法: activityID=%d userID=%d qty=%d requestID=%q",
			activityID, userID, qty, requestID)
	}

	res, err := s.refund.Run(ctx, s.cli, keysOf(activityID), requestID, userID, qty).Int64()
	if err != nil {
		return false, fmt.Errorf("执行回补脚本失败: %w", err)
	}
	return res == 1, nil
}

// validateDeductArgs 校验预扣库存的入参。
func validateDeductArgs(activityID, userID, qty, limit int64, requestID string) error {
	if activityID <= 0 {
		return fmt.Errorf("活动 id 非法: %d", activityID)
	}
	if userID <= 0 {
		return fmt.Errorf("用户 id 非法: %d", userID)
	}
	if qty <= 0 {
		return fmt.Errorf("购买数量必须大于 0, 当前 %d", qty)
	}
	if limit <= 0 {
		return fmt.Errorf("限购数量必须大于 0, 当前 %d", limit)
	}
	if requestID == "" {
		return errors.New("请求号不能为空")
	}
	return nil
}
