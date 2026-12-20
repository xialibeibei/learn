package store

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"

	"github.com/redis/go-redis/v9"
)

//go:embed lua/push.lua
var pushScriptSrc string

// Timeline 是基于 Redis ZSET 的时间线存储, 承载推拉结合中的两种箱子:
//
//	收件箱 feed:inbox:{userId}    写扩散的落点, 普通作者发布时逐个写入粉丝的收件箱
//	发件箱 feed:outbox:{authorId} 读扩散的数据源, 大 V 只写这里, 由读取方归并
//
// 对应文档 short-video-platform.md §1.3「数据结构」里的那两个 ZSET,
// 长度上限则对应 §1.4「容量：收件箱是最贵的一块」—— 收件箱只保留最近 N 条,
// 用户翻得更深时回源查库, 因为没人会一直往下翻。
//
// 两者结构完全一致: member 与 score 都是视频的雪花 ID。
// 用 ID 而不是毫秒时间戳当 score, 是为了让翻页游标在同一毫秒内也稳定。
type Timeline struct {
	cli  *redis.Client
	push *redis.Script
	// inboxMaxLen 与 outboxMaxLen 是防大 Key 的硬约束, 见 config.FeedConfig
	inboxMaxLen  int64
	outboxMaxLen int64

	// mu 保护 sha。sha 是推送脚本在服务端的缓存句柄, 供 pipeline 批量执行使用
	mu  sync.RWMutex
	sha string
}

// NewTimeline 创建时间线存储。
//
// 使用 redis.Script 而不是裸 Eval: go-redis 会优先用 EVALSHA 执行,
// 只有服务端没缓存该脚本时才回退到 EVAL, 省掉每次传输脚本正文的开销。
// 扩散场景下一条视频要执行几万次脚本, 这个差别很可观。
func NewTimeline(cli *redis.Client, inboxMaxLen, outboxMaxLen int64) (*Timeline, error) {
	if cli == nil {
		return nil, errors.New("redis 客户端不能为空")
	}
	if inboxMaxLen <= 0 || outboxMaxLen <= 0 {
		return nil, fmt.Errorf("时间线长度上限必须大于 0, 当前 inbox=%d outbox=%d", inboxMaxLen, outboxMaxLen)
	}
	return &Timeline{
		cli:          cli,
		push:         redis.NewScript(pushScriptSrc),
		inboxMaxLen:  inboxMaxLen,
		outboxMaxLen: outboxMaxLen,
	}, nil
}

// InboxKey 返回用户收件箱的 key。
func InboxKey(userID int64) string { return fmt.Sprintf("feed:inbox:%d", userID) }

// OutboxKey 返回作者发件箱的 key。
func OutboxKey(authorID int64) string { return fmt.Sprintf("feed:outbox:%d", authorID) }

// PushOutbox 把视频写入作者自己的发件箱。
//
// 无论作者是不是大 V 都要写: 大 V 靠它被读取方拉取, 普通作者靠它在粉丝
// 新关注时做历史回补。
func (t *Timeline) PushOutbox(ctx context.Context, authorID, videoID int64) error {
	if authorID <= 0 || videoID <= 0 {
		return fmt.Errorf("发件箱参数非法: authorID=%d videoID=%d", authorID, videoID)
	}
	if err := t.push.Run(ctx, t.cli, []string{OutboxKey(authorID)}, videoID, t.outboxMaxLen).Err(); err != nil {
		return fmt.Errorf("写入作者 %d 的发件箱失败: %w", authorID, err)
	}
	return nil
}

// PushInbox 把视频写入单个用户的收件箱。
func (t *Timeline) PushInbox(ctx context.Context, userID, videoID int64) error {
	if userID <= 0 || videoID <= 0 {
		return fmt.Errorf("收件箱参数非法: userID=%d videoID=%d", userID, videoID)
	}
	if err := t.push.Run(ctx, t.cli, []string{InboxKey(userID)}, videoID, t.inboxMaxLen).Err(); err != nil {
		return fmt.Errorf("写入用户 %d 的收件箱失败: %w", userID, err)
	}
	return nil
}

// PushInboxBatch 用 pipeline 把一条视频批量写入多个用户的收件箱, 返回成功条数。
//
// 对应文档 §1.5 流程图里的「Pipeline 批量 ZADD 收件箱 + ZREMRANGEBYRANK 裁剪」节点,
// 裁剪那半句在 lua/push.lua 里, 目的是 §1.4 说的收件箱定长。
//
// 这是写扩散的热点路径, 三个关键点:
//  1. 用 pipeline 而不是循环单发: 一批 1000 个粉丝, 往返次数从 1000 降到 1
//  2. 每条命令仍是单 key 脚本, 因此在 Redis Cluster 下也能正确路由
//  3. 批内单条失败不中断整批 —— 扩散是可重试的最终一致操作, 由任务重试兜底,
//     没必要因为一个用户的写入失败就让整批回滚(ZADD 幂等, 重跑是安全的)
func (t *Timeline) PushInboxBatch(ctx context.Context, userIDs []int64, videoID int64) (int, error) {
	if videoID <= 0 {
		return 0, fmt.Errorf("视频 id 非法: %d", videoID)
	}
	if len(userIDs) == 0 {
		return 0, nil
	}

	items := make([]pushItem, 0, len(userIDs))
	for _, uid := range userIDs {
		if uid <= 0 {
			continue
		}
		items = append(items, pushItem{key: InboxKey(uid), videoID: videoID, maxLen: t.inboxMaxLen})
	}

	n, err := t.pushPipeline(ctx, items)
	if err != nil {
		return n, fmt.Errorf("批量写入收件箱失败(共 %d 个): %w", len(userIDs), err)
	}
	return n, nil
}

// PushInboxMulti 把多条视频一次性写入同一个用户的收件箱, 返回成功条数。
//
// 用于新关注时的历史内容回补: 关注瞬间如果不塞点内容进去, 用户点进关注 Tab
// 会是一片空白, 得等对方下次发视频才有东西看, 体验很差。
func (t *Timeline) PushInboxMulti(ctx context.Context, userID int64, videoIDs []int64) (int, error) {
	if userID <= 0 {
		return 0, fmt.Errorf("用户 id 非法: %d", userID)
	}
	if len(videoIDs) == 0 {
		return 0, nil
	}

	key := InboxKey(userID)
	items := make([]pushItem, 0, len(videoIDs))
	for _, vid := range videoIDs {
		if vid <= 0 {
			continue
		}
		items = append(items, pushItem{key: key, videoID: vid, maxLen: t.inboxMaxLen})
	}

	n, err := t.pushPipeline(ctx, items)
	if err != nil {
		return n, fmt.Errorf("回补用户 %d 的收件箱失败: %w", userID, err)
	}
	return n, nil
}

// pushItem 是一次 pipeline 推送中的单条指令。
type pushItem struct {
	key     string
	videoID int64
	maxLen  int64
}

// pushPipeline 用 pipeline 批量执行推送脚本, 返回成功条数。
//
// 完整流程:
//  1. 确保脚本已被服务端缓存, 拿到 sha
//  2. 用 EVALSHA 批量执行
//  3. 遇到 NOSCRIPT 则重新加载脚本并重试一次
//
// 为什么不能像单条推送那样直接用 redis.Script.Run:
// Script.Run 的「EVALSHA 失败就回退 EVAL」是在拿到响应后判断的, 而 pipeline
// 里的命令要等 Exec 才有响应, 那时已经没有回退机会了。所以批量路径必须自己
// 管理脚本缓存 —— Redis 重启或执行过 SCRIPT FLUSH 之后 sha 会失效, 步骤 3
// 的重载重试就是为这种情况兜底。
func (t *Timeline) pushPipeline(ctx context.Context, items []pushItem) (int, error) {
	if len(items) == 0 {
		return 0, nil
	}

	// 步骤 1
	sha, err := t.ensureScript(ctx)
	if err != nil {
		return 0, err
	}

	// 步骤 2
	ok, err := t.execPush(ctx, sha, items)
	if err == nil || !isNoScript(err) {
		return ok, err
	}

	// 步骤 3
	sha, reloadErr := t.loadScript(ctx)
	if reloadErr != nil {
		return ok, reloadErr
	}
	return t.execPush(ctx, sha, items)
}

// execPush 执行一次 pipeline 推送。
func (t *Timeline) execPush(ctx context.Context, sha string, items []pushItem) (int, error) {
	pipe := t.cli.Pipeline()
	for _, it := range items {
		pipe.EvalSha(ctx, sha, []string{it.key}, it.videoID, it.maxLen)
	}
	cmds, err := pipe.Exec(ctx)
	// redis.Nil 在 pipeline 中表示部分命令无返回值, 不算错误
	if err != nil && !errors.Is(err, redis.Nil) {
		return countPipelineOK(cmds), err
	}
	return countPipelineOK(cmds), nil
}

// ensureScript 返回推送脚本的 sha, 必要时先加载。
func (t *Timeline) ensureScript(ctx context.Context) (string, error) {
	t.mu.RLock()
	sha := t.sha
	t.mu.RUnlock()
	if sha != "" {
		return sha, nil
	}
	return t.loadScript(ctx)
}

// loadScript 把脚本加载到 Redis 的脚本缓存中并记录 sha。
func (t *Timeline) loadScript(ctx context.Context) (string, error) {
	sha, err := t.push.Load(ctx, t.cli).Result()
	if err != nil {
		return "", fmt.Errorf("加载推送脚本失败: %w", err)
	}
	t.mu.Lock()
	t.sha = sha
	t.mu.Unlock()
	return sha, nil
}

// isNoScript 判断错误是否为脚本缓存失效。
func isNoScript(err error) bool {
	return err != nil && strings.Contains(err.Error(), "NOSCRIPT")
}

// countPipelineOK 统计 pipeline 中成功执行的命令数。
func countPipelineOK(cmds []redis.Cmder) int {
	ok := 0
	for _, c := range cmds {
		if c.Err() == nil {
			ok++
		}
	}
	return ok
}

// RangeInbox 按游标倒序读取用户收件箱。
//
// 对应文档 §1.6 时序图的第一步「ZREVRANGEBYSCORE inbox:{uid} (cursor +inf LIMIT 20」,
// 也就是推的那一路。
//
// cursor <= 0 表示从最新一条开始; 否则只返回 ID 严格小于 cursor 的内容。
// **必须用游标而不是 offset**: 时间线在翻页过程中还在不断插入新内容,
// LIMIT/OFFSET 会导致重复与漏读。这是 §1.6 正文特意加粗的一条。
func (t *Timeline) RangeInbox(ctx context.Context, userID, cursor, limit int64) ([]int64, error) {
	return t.rangeZSet(ctx, InboxKey(userID), cursor, limit)
}

// RangeOutbox 按游标倒序读取作者发件箱。
func (t *Timeline) RangeOutbox(ctx context.Context, authorID, cursor, limit int64) ([]int64, error) {
	return t.rangeZSet(ctx, OutboxKey(authorID), cursor, limit)
}

// RangeOutboxBatch 用 pipeline 一次性读取多个大 V 的发件箱。
//
// 对应文档 §1.6 时序图里的「Pipeline 批量 ZREVRANGEBYSCORE outbox:{bigv}」,
// 也就是拉的那一路。
//
// 这是读扩散那一路的成本所在: 关注了 N 个大 V 就要读 N 个 key。
// 因此上层必须限制单次归并的大 V 数量(见 config.FeedConfig.MaxBigVPerRead),
// 否则读放大会失控。
func (t *Timeline) RangeOutboxBatch(ctx context.Context, authorIDs []int64, cursor, limit int64) (map[int64][]int64, error) {
	result := make(map[int64][]int64, len(authorIDs))
	if len(authorIDs) == 0 {
		return result, nil
	}
	if limit <= 0 {
		return nil, fmt.Errorf("limit 必须大于 0, 当前 %d", limit)
	}

	opt := rangeOption(cursor, limit)
	pipe := t.cli.Pipeline()
	cmds := make(map[int64]*redis.StringSliceCmd, len(authorIDs))
	for _, aid := range authorIDs {
		if aid <= 0 {
			continue
		}
		cmds[aid] = pipe.ZRevRangeByScore(ctx, OutboxKey(aid), opt)
	}
	if _, err := pipe.Exec(ctx); err != nil && !errors.Is(err, redis.Nil) {
		return nil, fmt.Errorf("批量读取大 V 发件箱失败: %w", err)
	}

	for aid, cmd := range cmds {
		members, err := cmd.Result()
		if err != nil && !errors.Is(err, redis.Nil) {
			// 单个大 V 读失败不影响整体: 时间线少一路内容, 好过整个接口报错
			continue
		}
		ids, err := parseIDs(members)
		if err != nil {
			return nil, err
		}
		if len(ids) > 0 {
			result[aid] = ids
		}
	}
	return result, nil
}

// rangeZSet 是按游标倒序取 ZSET member 的通用实现。
func (t *Timeline) rangeZSet(ctx context.Context, key string, cursor, limit int64) ([]int64, error) {
	if limit <= 0 {
		return nil, fmt.Errorf("limit 必须大于 0, 当前 %d", limit)
	}
	members, err := t.cli.ZRevRangeByScore(ctx, key, rangeOption(cursor, limit)).Result()
	if err != nil && !errors.Is(err, redis.Nil) {
		return nil, fmt.Errorf("读取时间线 %s 失败: %w", key, err)
	}
	return parseIDs(members)
}

// rangeOption 构造倒序游标查询条件。
//
// 游标是「上一页最后一条的 ID」, 用 "(" 前缀表示开区间, 保证不会把游标那条
// 重复返回。cursor <= 0 时从 +inf 开始, 也就是第一页。
func rangeOption(cursor, limit int64) *redis.ZRangeBy {
	max := "+inf"
	if cursor > 0 {
		max = "(" + strconv.FormatInt(cursor, 10)
	}
	return &redis.ZRangeBy{Min: "-inf", Max: max, Offset: 0, Count: limit}
}

// parseIDs 把 member 字符串批量转成 int64。
func parseIDs(members []string) ([]int64, error) {
	ids := make([]int64, 0, len(members))
	for _, m := range members {
		id, err := strconv.ParseInt(m, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("时间线中存在非法 member %q: %w", m, err)
		}
		ids = append(ids, id)
	}
	return ids, nil
}

// InboxLen 返回收件箱当前长度, 用于验证裁剪是否生效、排查大 Key。
func (t *Timeline) InboxLen(ctx context.Context, userID int64) (int64, error) {
	n, err := t.cli.ZCard(ctx, InboxKey(userID)).Result()
	if err != nil {
		return 0, fmt.Errorf("查询用户 %d 收件箱长度失败: %w", userID, err)
	}
	return n, nil
}

// Reset 清空所有时间线数据, 仅供 demo 反复实验使用。
//
// 用 SCAN 而不是 KEYS: KEYS 会阻塞 Redis 直到遍历完整个键空间,
// 在任何有真实数据量的实例上都是事故。
func (t *Timeline) Reset(ctx context.Context) (int, error) {
	deleted := 0
	for _, pattern := range []string{"feed:inbox:*", "feed:outbox:*"} {
		var cursor uint64
		for {
			keys, next, err := t.cli.Scan(ctx, cursor, pattern, 500).Result()
			if err != nil {
				return deleted, fmt.Errorf("扫描 %s 失败: %w", pattern, err)
			}
			if len(keys) > 0 {
				if err := t.cli.Del(ctx, keys...).Err(); err != nil {
					return deleted, fmt.Errorf("删除时间线 key 失败: %w", err)
				}
				deleted += len(keys)
			}
			if next == 0 {
				break
			}
			cursor = next
		}
	}
	return deleted, nil
}
