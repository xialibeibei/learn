package seckill

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync/atomic"
	"time"

	"seckill-demo/internal/store"
)

// maxBatchesPerRound 限制单轮扫描最多连续取几批。
//
// 不设上限会有两个问题: 积压很多时这个循环会长时间占住 Redis 和数据库,
// 挤占正常下单的资源; 而且循环期间无法及时响应退出信号。
// 取不满一批就说明已经排空, 通常一轮一批就够。
const maxBatchesPerRound = 10

// ScannerCounters 是兜底扫描的观测计数。
type ScannerCounters struct {
	Rounds atomic.Int64 // 扫描轮次
	Picked atomic.Int64 // 取出的到期任务数(含重复取到的)
	Failed atomic.Int64 // 关单失败次数, 会在下一轮租约到期后重试
	DueErr atomic.Int64 // 取任务本身失败的次数, 通常是 Redis 故障
}

// ScannerConfig 是兜底扫描的配置。
type ScannerConfig struct {
	// ActivityID 是要扫描的活动, demo 里只有一个活动所以写死一个;
	// 真实系统应改为扫描「进行中活动列表」或按活动分片给多个实例。
	ActivityID int64
	// Interval 是扫描间隔, 它直接决定关单的最坏延迟
	Interval time.Duration
	// Batch 是单批取出的任务数
	Batch int
	// Lease 是租约时长, 必须明显大于单批的处理耗时。
	//
	// 太短会导致任务还在处理就被另一个实例取走, 两边并发关同一单;
	// 虽然 DB 条件更新能保证不会重复回补, 但白白浪费一次处理。
	// 太长则实例宕机后要等更久才能被接管。
	Lease time.Duration
}

// Scanner 是超时关单的兜底扫描器, 周期性地从 ZSET 里捞出到期订单并关单。
//
// 它存在的唯一理由是: MQ 不可靠。延迟消息可能因为 broker 故障、消息误删、
// 消费者长时间宕机导致重试耗尽而丢掉, 一旦丢了那份库存就永远回补不回来。
// 关单是回补库存的最后一环, 它自己不能有单点。
//
// 反过来说, 只有这条通道也能正确工作, 代价是关单延迟等于扫描间隔。
type Scanner struct {
	closer *Closer
	queue  *store.ClosingQueue
	cfg    ScannerConfig

	logger   *slog.Logger
	counters ScannerCounters
}

// NewScanner 创建兜底扫描器。
func NewScanner(closer *Closer, queue *store.ClosingQueue, cfg ScannerConfig, logger *slog.Logger) (*Scanner, error) {
	if closer == nil {
		return nil, errors.New("关单执行器不能为空")
	}
	if queue == nil {
		return nil, errors.New("关单队列不能为空")
	}
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	if logger == nil {
		logger = slog.Default()
	}
	return &Scanner{closer: closer, queue: queue, cfg: cfg, logger: logger}, nil
}

// Counters 返回扫描器计数器。
func (s *Scanner) Counters() *ScannerCounters { return &s.counters }

// Run 启动扫描循环, 阻塞直到 ctx 被取消。
//
// 启动时先立刻扫一轮, 不等第一个 tick: 进程重启后队列里很可能已经积压了
// 一批到期任务, 干等一个间隔会让这些库存多占住一个间隔的时间。
func (s *Scanner) Run(ctx context.Context) {
	s.logger.Info("关单兜底扫描已启动",
		slog.Int64("activityID", s.cfg.ActivityID),
		slog.String("interval", s.cfg.Interval.String()),
		slog.Int("batch", s.cfg.Batch))

	s.round(ctx)

	ticker := time.NewTicker(s.cfg.Interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			s.logger.Info("关单兜底扫描已停止")
			return
		case <-ticker.C:
			s.round(ctx)
		}
	}
}

// round 执行一轮扫描: 连续取批直到排空或达到本轮批次上限。
func (s *Scanner) round(ctx context.Context) {
	s.counters.Rounds.Add(1)
	for i := 0; i < maxBatchesPerRound; i++ {
		n, err := s.ScanOnce(ctx)
		if err != nil {
			s.counters.DueErr.Add(1)
			s.logger.Error("取出到期关单任务失败",
				slog.Int64("activityID", s.cfg.ActivityID),
				slog.String("err", err.Error()))
			return
		}
		// 没取满说明队列里已经没有到期任务了
		if n < s.cfg.Batch {
			return
		}
		if ctx.Err() != nil {
			return
		}
	}
	s.logger.Warn("本轮扫描已达批次上限, 仍有到期任务积压",
		slog.Int64("activityID", s.cfg.ActivityID))
}

// ScanOnce 扫描并处理一批到期任务, 返回取出的任务数。
//
// 单独导出是为了让集成测试能确定性地触发一次扫描, 而不用等 ticker。
func (s *Scanner) ScanOnce(ctx context.Context) (int, error) {
	orders, err := s.queue.Due(ctx, s.cfg.ActivityID, s.cfg.Batch, s.cfg.Lease)
	if err != nil {
		return 0, err
	}
	if len(orders) == 0 {
		return 0, nil
	}
	s.counters.Picked.Add(int64(len(orders)))

	for _, orderNo := range orders {
		if ctx.Err() != nil {
			// 剩下的任务留在队列里, 租约到期后自然被重新取到
			break
		}
		if _, err := s.closer.Settle(ctx, s.cfg.ActivityID, orderNo); err != nil {
			// 单个失败不中断整批: 它已经被打上租约, 到期后会被重新取到
			s.counters.Failed.Add(1)
		}
	}
	return len(orders), nil
}

// validate 校验扫描配置。
func (c *ScannerConfig) validate() error {
	if c.ActivityID <= 0 {
		return fmt.Errorf("closing.activityId 非法: %d", c.ActivityID)
	}
	if c.Interval <= 0 {
		return fmt.Errorf("closing.scanInterval 必须大于 0, 当前 %s", c.Interval)
	}
	if c.Batch <= 0 {
		return fmt.Errorf("closing.scanBatch 必须大于 0, 当前 %d", c.Batch)
	}
	if c.Lease <= 0 {
		return fmt.Errorf("closing.scanLease 必须大于 0, 当前 %s", c.Lease)
	}
	if c.Lease <= c.Interval {
		// 租约不长于扫描间隔, 上一轮还没处理完就会被下一轮重复取到
		return fmt.Errorf("closing.scanLease(%s) 必须大于 closing.scanInterval(%s)", c.Lease, c.Interval)
	}
	return nil
}
