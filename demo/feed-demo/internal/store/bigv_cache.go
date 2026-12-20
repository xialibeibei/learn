package store

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/redis/go-redis/v9"
)

// emptyMarker 是空结果的哨兵 member。
//
// 绝大多数用户一个大 V 都不关注, 如果空结果不缓存, 这些用户每次刷新时间线
// 都会穿透到数据库做一次 join —— 这是标准的缓存穿透。
// 用一个不可能与真实作者 id 冲突的哨兵占位, 让空结果也能被缓存住。
const emptyMarker = "__empty__"

// CachedRelation 给 RelationRepo 套一层「我关注的大 V 列表」缓存。
//
// 对应文档 §1.6 时序图里那步「SMEMBERS follow:bigv:{uid}」—— 图上画的就是
// 一个 Redis 集合, 而不是每次读时间线都去 join 数据库。
//
// 只缓存这一个查询, 因为它是读时间线路径上唯一一次数据库访问, 而且:
//   - 结果很小(通常几十个 id), 缓存收益高、内存成本低
//   - 变更时机明确(只有关注/取关会改), 可以精确失效, 不需要靠短 TTL 硬扛
//
// 其余方法通过嵌入直接透传, 不做缓存 —— 粉丝列表那种大结果集缓存起来
// 只会变成又一个大 Key。
type CachedRelation struct {
	*RelationRepo

	cli *redis.Client
	ttl time.Duration
}

// NewCachedRelation 创建带缓存的关系链仓储。
func NewCachedRelation(repo *RelationRepo, cli *redis.Client, ttl time.Duration) (*CachedRelation, error) {
	if repo == nil {
		return nil, errors.New("关系链仓储不能为空")
	}
	if cli == nil {
		return nil, errors.New("redis 客户端不能为空")
	}
	if ttl <= 0 {
		return nil, fmt.Errorf("缓存时长必须大于 0, 当前 %s", ttl)
	}
	return &CachedRelation{RelationRepo: repo, cli: cli, ttl: ttl}, nil
}

// bigVCacheKey 返回缓存 key。
//
// key 里带上阈值, 是因为缓存的是**已经按阈值过滤过的结果**。
// 阈值一旦调整(比如做纯推/纯拉对照实验), 旧缓存就不再适用,
// 把阈值编进 key 可以让新旧结果自然隔离, 不必手工清缓存。
func bigVCacheKey(userID, fansThreshold int64) string {
	return fmt.Sprintf("feed:bigv:%d:t%d", userID, fansThreshold)
}

// ListBigVFollowees 优先读缓存, 未命中时回源数据库并回填。
//
// 完整流程:
//  1. 读缓存, 命中空哨兵则直接返回空
//  2. 命中真实数据则按粉丝数倒序返回
//  3. 未命中则回源数据库
//  4. 回填缓存(空结果也回填, 防穿透)
//
// 缓存用 ZSET 而不是 SET: score 存粉丝数, 这样「按粉丝数倒序取前 N 个」
// 的语义可以直接由 Redis 完成, 和数据库那条 SQL 的排序规则保持一致。
func (c *CachedRelation) ListBigVFollowees(ctx context.Context, userID, fansThreshold, limit int64) ([]int64, error) {
	if userID <= 0 {
		return nil, fmt.Errorf("用户 id 非法: %d", userID)
	}
	if limit <= 0 {
		return nil, fmt.Errorf("limit 必须大于 0, 当前 %d", limit)
	}
	key := bigVCacheKey(userID, fansThreshold)

	// 步骤 1 与 2
	members, err := c.cli.ZRevRange(ctx, key, 0, limit-1).Result()
	if err != nil && !errors.Is(err, redis.Nil) {
		// 缓存故障不该让读时间线直接失败, 降级回源即可
		return c.RelationRepo.ListBigVFollowees(ctx, userID, fansThreshold, limit)
	}
	if len(members) > 0 {
		if members[0] == emptyMarker {
			return []int64{}, nil
		}
		return parseIDs(members)
	}

	// 步骤 3
	ids, err := c.RelationRepo.ListBigVFollowees(ctx, userID, fansThreshold, limit)
	if err != nil {
		return nil, err
	}

	// 步骤 4: 回填失败不影响本次结果, 只是下次还要回源
	if err := c.fill(ctx, key, ids); err != nil {
		return ids, nil
	}
	return ids, nil
}

// fill 把结果回填进缓存, 空结果用哨兵占位。
func (c *CachedRelation) fill(ctx context.Context, key string, ids []int64) error {
	pipe := c.cli.Pipeline()
	if len(ids) == 0 {
		pipe.ZAdd(ctx, key, redis.Z{Score: 0, Member: emptyMarker})
	} else {
		// 回源结果已按粉丝数倒序, 这里用递减的序号当 score 即可保持顺序,
		// 不必再查一次每个作者的真实粉丝数
		members := make([]redis.Z, 0, len(ids))
		for i, id := range ids {
			members = append(members, redis.Z{
				Score:  float64(len(ids) - i),
				Member: strconv.FormatInt(id, 10),
			})
		}
		pipe.ZAdd(ctx, key, members...)
	}
	pipe.Expire(ctx, key, c.ttl)
	if _, err := pipe.Exec(ctx); err != nil {
		return fmt.Errorf("回填大 V 缓存失败: %w", err)
	}
	return nil
}

// Follow 建立关注关系并失效缓存。
//
// 主动失效而不是等 TTL 过期: 用户刚关注完一个大 V, 下拉刷新却看不到他的内容,
// 是很容易被投诉的体验问题。
func (c *CachedRelation) Follow(ctx context.Context, followerID, followeeID int64) error {
	if err := c.RelationRepo.Follow(ctx, followerID, followeeID); err != nil {
		return err
	}
	c.invalidate(ctx, followerID)
	return nil
}

// Unfollow 解除关注关系并失效缓存。
func (c *CachedRelation) Unfollow(ctx context.Context, followerID, followeeID int64) error {
	if err := c.RelationRepo.Unfollow(ctx, followerID, followeeID); err != nil {
		return err
	}
	c.invalidate(ctx, followerID)
	return nil
}

// invalidate 删除某个用户的大 V 缓存。
//
// 因为 key 里带了阈值, 同一个用户可能存在多个 key(阈值被调整过),
// 这里用 SCAN 按前缀清理。用户维度的 key 数量极少, 不会有性能问题;
// 但仍然不能用 KEYS —— 它会阻塞整个实例。
func (c *CachedRelation) invalidate(ctx context.Context, userID int64) {
	pattern := fmt.Sprintf("feed:bigv:%d:t*", userID)
	var cursor uint64
	for {
		keys, next, err := c.cli.Scan(ctx, cursor, pattern, 50).Result()
		if err != nil {
			// 失效失败只会让用户在 TTL 内看到旧列表, 不值得让关注操作失败
			return
		}
		if len(keys) > 0 {
			_ = c.cli.Del(ctx, keys...).Err()
		}
		if next == 0 {
			return
		}
		cursor = next
	}
}
