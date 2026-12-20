package im

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"im-demo/internal/gateway"
	"im-demo/internal/store"
)

// PendingStore 是重推 worker 的存储依赖。
type PendingStore interface {
	ListPendingPush(ctx context.Context, before time.Time, maxPush int, limit int64) ([]*store.PendingPush, error)
	MarkPushed(ctx context.Context, keys []store.InboxKey) error
}

// RedeliverOptions 是重推 worker 的参数。
type RedeliverOptions struct {
	// Interval 是扫描间隔
	Interval time.Duration
	// AckTimeout 是推送后等待 Delivery ACK 的时长, 超过就认为这次推送没到
	AckTimeout time.Duration
	// MaxPushCount 是同一条消息最多推几次
	MaxPushCount int
	// BatchSize 是每轮最多处理多少条
	BatchSize int64
}

// Redeliver 是重推 worker: 定期捞出「推了但没等到 Delivery ACK」的消息再推一次。
//
// 整个类型就是文档 §2.4「③ 服务端 -> 接收方」第一条那半句话的实现:
// 「...超时未收到则重推(有限次), 仍失败就等对方主动拉」。
// 「有限次」是 MaxPushCount, 「等对方主动拉」是它放弃之后什么都不做:
// 消息留在收件箱里, 由 [store.Store.Sync] 兜底。
//
// 它补的是这一段链路的漏洞: 服务端把消息交给了长连接, 但客户端在写入本地库之前
// 就崩了 / 网络断了 / 连接是个半开的僵尸。服务端不重推的话, 这条消息要一直等到
// 客户端下次主动 sync 才会出现, 在用户看来就是「消息延迟了好几分钟」。
//
// 但它同样只是加速手段。重推次数用完之后消息**不会被删掉**, 它安静地躺在
// 收件箱里, 等 sync 把它捞走 —— 这是最后一道防线, 也是唯一不会失效的一道。
type Redeliver struct {
	store  PendingStore
	pusher Pusher
	opts   RedeliverOptions
	logger *slog.Logger
	wg     sync.WaitGroup
}

// NewRedeliver 创建重推 worker。
func NewRedeliver(pending PendingStore, pusher Pusher, opts RedeliverOptions, logger *slog.Logger) (*Redeliver, error) {
	if pending == nil {
		return nil, errors.New("存储依赖不能为空")
	}
	if pusher == nil {
		return nil, errors.New("推送依赖不能为空")
	}
	if opts.Interval <= 0 {
		return nil, fmt.Errorf("扫描间隔必须大于 0, 当前 %s", opts.Interval)
	}
	if opts.AckTimeout <= 0 {
		return nil, fmt.Errorf("ACK 超时必须大于 0, 当前 %s", opts.AckTimeout)
	}
	if opts.MaxPushCount <= 0 {
		return nil, fmt.Errorf("最大推送次数必须大于 0, 当前 %d", opts.MaxPushCount)
	}
	if opts.BatchSize <= 0 {
		return nil, fmt.Errorf("批大小必须大于 0, 当前 %d", opts.BatchSize)
	}
	if logger == nil {
		logger = slog.Default()
	}
	return &Redeliver{store: pending, pusher: pusher, opts: opts, logger: logger}, nil
}

// Stats 是一轮扫描的统计。
type Stats struct {
	// Scanned 是本轮捞出的待重推条数
	Scanned int
	// Pushed 是真正推出去的条数
	Pushed int
	// Offline 是因为对方不在线而没推出去的条数, 它们继续等 sync
	Offline int
}

// Start 启动后台循环。
func (r *Redeliver) Start(ctx context.Context) {
	r.wg.Add(1)
	go func() {
		defer r.wg.Done()
		ticker := time.NewTicker(r.opts.Interval)
		defer ticker.Stop()

		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				stats, err := r.RunOnce(ctx)
				if err != nil {
					// 扫描失败不退出循环: 数据库抖一下不该让重推能力永久失效
					r.logger.Error("重推扫描失败", slog.String("err", err.Error()))
					continue
				}
				if stats.Pushed > 0 {
					r.logger.Info("重推完成",
						slog.Int("scanned", stats.Scanned),
						slog.Int("pushed", stats.Pushed),
						slog.Int("offline", stats.Offline))
				}
			}
		}
	}()
}

// Wait 等待后台循环退出。
func (r *Redeliver) Wait() { r.wg.Wait() }

// RunOnce 执行一轮扫描重推。
//
// 完整流程:
//  1. 捞出未送达、推送次数没用完、且距上次推送已超过 ackTimeout 的记录
//  2. 逐条推送, 只有真正写出去的才计入
//  3. 批量累加推送次数与推送时间
//
// 步骤 3 用批量更新而不是逐条更新: 一轮可能有几百条, 逐条发 UPDATE 会让
// 重推本身变成数据库压力的来源, 那就本末倒置了。
func (r *Redeliver) RunOnce(ctx context.Context) (Stats, error) {
	var stats Stats

	// 步骤 1
	before := time.Now().Add(-r.opts.AckTimeout)
	pending, err := r.store.ListPendingPush(ctx, before, r.opts.MaxPushCount, r.opts.BatchSize)
	if err != nil {
		return stats, err
	}
	stats.Scanned = len(pending)
	if len(pending) == 0 {
		return stats, nil
	}

	// 步骤 2
	keys := make([]store.InboxKey, 0, len(pending))
	for _, p := range pending {
		res, err := r.pusher.Push(ctx, p.UserID, &gateway.Envelope{
			Type:    gateway.EventMessage,
			Seq:     p.Seq,
			Message: p.Message,
			SentAt:  time.Now().UnixMilli(),
		})
		if err != nil {
			r.logger.Warn("重推失败", slog.Int64("userId", p.UserID), slog.String("err", err.Error()))
			continue
		}
		if !res.Delivered() {
			// 人不在线, 不累加次数。否则离线用户的重推额度会被空转耗光,
			// 等他真正上线时反而不会收到主动推送。
			stats.Offline++
			continue
		}
		stats.Pushed++
		keys = append(keys, store.InboxKey{UserID: p.UserID, Seq: p.Seq})
	}

	// 步骤 3
	if len(keys) > 0 {
		if err := r.store.MarkPushed(ctx, keys); err != nil {
			return stats, err
		}
	}
	return stats, nil
}
