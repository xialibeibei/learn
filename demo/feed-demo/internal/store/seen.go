package store

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/redis/go-redis/v9"
)

// SeenStore 记录用户近期刷到过的内容, 用于时间线去重。
//
// 对应文档 §1.6 末尾「已读去重」那一段: 「给每个用户维护一个近期曝光集合
// (布隆过滤器或 Redis SET, 保留 7 天), 读取时过滤」。文档给了两个选项,
// 这里选了后者并换成 ZSET, 取舍见下面第二段。
//
// 为什么需要它: 收件箱里的内容不会因为被读过就消失, 用户下拉刷新时会反复
// 看到同一批视频。写扩散模型下这个问题尤其明显 —— 收件箱是按发布时间排的,
// 不刷新到底就永远是那几条。
//
// 为什么用 ZSET 而不是布隆过滤器:
//
//	布隆过滤器内存小得多(百万条曝光只要几百 KB), 是超大规模下的标准选择,
//	但它有两个硬伤: 一是有误判, 会把没看过的内容判成看过, 直接吞掉正常内容;
//	二是不支持删除, 只能整个重建, 做「近 7 天」这种滑动窗口很别扭。
//	demo 规模下用 ZSET 更直观, 而且 score 存时间戳天然支持按时间清理。
//	真到了亿级 DAU, 换成分层方案(近 1 天用 ZSET 精确、更早用布隆兜底)即可,
//	Filter 与 Mark 这两个方法的语义不变。
type SeenStore struct {
	cli *redis.Client
	// ttl 是曝光记录的保留时长, 超过之后同一条内容可以再次出现在时间线里
	ttl time.Duration
	// maxLen 是单个用户保留的曝光条数上限, 防止重度用户把这个 ZSET 撑成大 Key
	maxLen int64
}

// NewSeenStore 创建曝光记录存储。
func NewSeenStore(cli *redis.Client, ttl time.Duration, maxLen int64) (*SeenStore, error) {
	if cli == nil {
		return nil, errors.New("redis 客户端不能为空")
	}
	if ttl <= 0 {
		return nil, fmt.Errorf("曝光记录保留时长必须大于 0, 当前 %s", ttl)
	}
	if maxLen <= 0 {
		return nil, fmt.Errorf("曝光记录条数上限必须大于 0, 当前 %d", maxLen)
	}
	return &SeenStore{cli: cli, ttl: ttl, maxLen: maxLen}, nil
}

// SeenKey 返回用户曝光记录的 key。
func SeenKey(userID int64) string { return fmt.Sprintf("feed:seen:%d", userID) }

// Filter 从候选中剔除用户已经看过的内容, 保持原有顺序。
//
// 完整流程:
//  1. 用 pipeline 批量查询每个 id 的曝光记录
//  2. 查不到记录的才保留
//
// 查询失败时**返回原始候选而不是报错**: 去重是锦上添花的能力,
// 因为它失败就让用户刷不出内容, 是本末倒置。
func (s *SeenStore) Filter(ctx context.Context, userID int64, videoIDs []int64) ([]int64, error) {
	if userID <= 0 {
		return nil, fmt.Errorf("用户 id 非法: %d", userID)
	}
	if len(videoIDs) == 0 {
		return videoIDs, nil
	}

	// 步骤 1
	key := SeenKey(userID)
	pipe := s.cli.Pipeline()
	cmds := make([]*redis.FloatCmd, 0, len(videoIDs))
	for _, id := range videoIDs {
		cmds = append(cmds, pipe.ZScore(ctx, key, strconv.FormatInt(id, 10)))
	}
	// 未曝光的成员会返回 redis.Nil, 这是预期结果而非错误
	if _, err := pipe.Exec(ctx); err != nil && !errors.Is(err, redis.Nil) {
		return videoIDs, nil
	}

	// 步骤 2
	unseen := make([]int64, 0, len(videoIDs))
	for i, cmd := range cmds {
		if errors.Is(cmd.Err(), redis.Nil) {
			unseen = append(unseen, videoIDs[i])
		}
	}
	return unseen, nil
}

// Mark 记录一批内容已被曝光。
//
// 完整流程:
//  1. 批量写入, score 用当前毫秒时间戳
//  2. 按条数裁剪, 丢弃最老的记录
//  3. 按时间清理超出保留窗口的记录
//  4. 刷新整个 key 的 TTL
//
// 步骤 2 和 3 都要做: 条数上限防的是重度用户把 key 撑大, 时间窗口保证的是
// 「超过 N 天的内容可以再次出现」这条产品语义, 两者的约束方向不同。
//
// 生产环境更准确的做法是由客户端的曝光埋点回传来触发 Mark ——
// 接口返回了不等于用户真的看到了(比如他直接退出了 App)。
func (s *SeenStore) Mark(ctx context.Context, userID int64, videoIDs []int64) error {
	if userID <= 0 {
		return fmt.Errorf("用户 id 非法: %d", userID)
	}
	if len(videoIDs) == 0 {
		return nil
	}

	key := SeenKey(userID)
	now := time.Now().UnixMilli()
	members := make([]redis.Z, 0, len(videoIDs))
	for _, id := range videoIDs {
		members = append(members, redis.Z{Score: float64(now), Member: strconv.FormatInt(id, 10)})
	}

	pipe := s.cli.Pipeline()
	// 步骤 1
	pipe.ZAdd(ctx, key, members...)
	// 步骤 2
	pipe.ZRemRangeByRank(ctx, key, 0, -s.maxLen-1)
	// 步骤 3
	expireBefore := now - s.ttl.Milliseconds()
	pipe.ZRemRangeByScore(ctx, key, "-inf", strconv.FormatInt(expireBefore, 10))
	// 步骤 4
	pipe.Expire(ctx, key, s.ttl)

	if _, err := pipe.Exec(ctx); err != nil && !errors.Is(err, redis.Nil) {
		return fmt.Errorf("记录用户 %d 的曝光失败: %w", userID, err)
	}
	return nil
}

// Clear 清空某个用户的曝光记录, 供 demo 反复实验使用。
func (s *SeenStore) Clear(ctx context.Context, userID int64) error {
	if err := s.cli.Del(ctx, SeenKey(userID)).Err(); err != nil {
		return fmt.Errorf("清空用户 %d 的曝光记录失败: %w", userID, err)
	}
	return nil
}
