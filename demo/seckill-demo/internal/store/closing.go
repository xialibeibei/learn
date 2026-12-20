package store

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"time"

	"github.com/redis/go-redis/v9"
)

//go:embed lua/due.lua
var dueScriptSrc string

// closingKey 返回超时关单延迟队列的 key。
//
// member = 订单号, score = 支付截止时间(毫秒)。
// 仍然带 {a:活动ID} 的 hash tag, 与库存 key 同槽。
func closingKey(activityID int64) string {
	return fmt.Sprintf("seckill:{a:%d}:closing", activityID)
}

// ClosingQueue 是超时关单的延迟队列, 用一个 ZSET 实现。
//
// 它的定位是**兜底**而不是主路径: 精准及时的关单靠 MQ 延迟消息, 但延迟消息
// 可能因为 broker 磁盘故障、消息被误删、消费者长时间宕机导致重试耗尽而丢掉。
// 一旦丢了, 订单就永远停在未支付, 那份库存也永远回补不回来 —— 变成实打实的少卖。
// 所以必须有一条不依赖 MQ 的扫描通道。
//
// 取出用的是**租约**语义而不是删除, 细节见 lua/due.lua 里的说明。
type ClosingQueue struct {
	cli *redis.Client
	due *redis.Script
}

// NewClosingQueue 创建关单延迟队列。
func NewClosingQueue(cli *redis.Client) (*ClosingQueue, error) {
	if cli == nil {
		return nil, errors.New("redis 客户端不能为空")
	}
	return &ClosingQueue{cli: cli, due: redis.NewScript(dueScriptSrc)}, nil
}

// Add 登记一个待关单的订单, 到期时间即支付截止时间。
//
// 重复登记同一订单号只会更新到期时间, 不会产生两条任务 —— ZSET 的 member 唯一。
// 这一点很关键: 下单成功后「登记关单」和「投递延迟消息」都可能被重试,
// 登记若不幂等就会出现同一订单被关两次的风险。
func (q *ClosingQueue) Add(ctx context.Context, activityID int64, orderNo string, dueAt time.Time) error {
	if activityID <= 0 {
		return fmt.Errorf("活动 id 非法: %d", activityID)
	}
	if orderNo == "" {
		return errors.New("订单号不能为空")
	}

	z := redis.Z{Score: float64(dueAt.UnixMilli()), Member: orderNo}
	if err := q.cli.ZAdd(ctx, closingKey(activityID), z).Err(); err != nil {
		return fmt.Errorf("登记关单任务失败: %w", err)
	}
	return nil
}

// Due 取出一批已到期的订单号, 并给它们打上租约。
//
// 租约期内这批订单不会被其他实例再次取到; 租约到期后若仍在队列里
// (说明上一次没处理成功), 会被重新取到, 相当于自动重试。
func (q *ClosingQueue) Due(ctx context.Context, activityID int64, batch int, lease time.Duration) ([]string, error) {
	if batch <= 0 {
		return nil, fmt.Errorf("批量大小必须大于 0, 当前 %d", batch)
	}
	if lease <= 0 {
		return nil, fmt.Errorf("租约时长必须大于 0, 当前 %s", lease)
	}

	res, err := q.due.Run(ctx, q.cli,
		[]string{closingKey(activityID)},
		time.Now().UnixMilli(), batch, lease.Milliseconds(),
	).StringSlice()
	if errors.Is(err, redis.Nil) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("取出到期关单任务失败: %w", err)
	}
	return res, nil
}

// Done 把订单从队列里移除, 表示已经处理到终态。
//
// 只有确认订单已进入终态(已支付 / 已关闭 / 不存在)才应调用。
// 处理失败时**不要**调用它, 留在队列里等租约到期后自动重试。
func (q *ClosingQueue) Done(ctx context.Context, activityID int64, orderNo string) error {
	if err := q.cli.ZRem(ctx, closingKey(activityID), orderNo).Err(); err != nil {
		return fmt.Errorf("移除关单任务失败: %w", err)
	}
	return nil
}

// Size 返回队列中待关单的任务数。
//
// 这个值是关单链路健康度的直接指标: 持续增长说明扫描跟不上或关单一直失败,
// 意味着有库存正在被占住无法回补。
func (q *ClosingQueue) Size(ctx context.Context, activityID int64) (int64, error) {
	n, err := q.cli.ZCard(ctx, closingKey(activityID)).Result()
	if err != nil {
		return 0, fmt.Errorf("查询关单队列长度失败: %w", err)
	}
	return n, nil
}

// Clear 清空关单队列, 仅供 demo 重置活动时使用。
func (q *ClosingQueue) Clear(ctx context.Context, activityID int64) error {
	if err := q.cli.Del(ctx, closingKey(activityID)).Err(); err != nil {
		return fmt.Errorf("清空关单队列失败: %w", err)
	}
	return nil
}
