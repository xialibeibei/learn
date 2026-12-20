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

// maxPagesPerSweep 限制单轮扫表最多翻几页。
//
// 扫表比扫 ZSET 重得多, 不设上限的话一次积压就能把数据库压住,
// 而这个通道本来只是修复用的, 抢占正常下单的资源得不偿失。
// 没翻完的部分下一轮会继续, 游标从头开始也不会漏。
const maxPagesPerSweep = 20

// SweeperCounters 是 DB 扫表兜底的观测计数。
type SweeperCounters struct {
	Sweeps  atomic.Int64 // 实际执行的扫描轮次(抢不到锁的不计)
	Skipped atomic.Int64 // 因抢不到锁而跳过的轮次
	Found   atomic.Int64 // 扫到的漏网订单数
	Closed  atomic.Int64 // 其中成功关单的数量
	Failed  atomic.Int64 // 关单失败的数量
	Errors  atomic.Int64 // 扫表本身出错的次数
}

// SweeperConfig 是 DB 扫表兜底的配置。
type SweeperConfig struct {
	ActivityID int64
	// Interval 是扫表间隔。它应当明显长于 ZSET 的扫描间隔:
	// 这个通道是修复用的, 不该和正常关单通道抢资源
	Interval time.Duration
	// Batch 是单页行数
	Batch int
	// Grace 是宽限期: 只处理「到期时间早于 now-Grace」的订单。
	//
	// 这一条是这个通道能安静待着的关键。刚到期的订单正由延迟消息和 ZSET
	// 扫描处理着, 扫表若也去抢, 每一轮都会扫出一大堆正在被处理的订单,
	// 白白浪费数据库资源, 还让 Found 这个告警指标彻底失去意义。
	Grace time.Duration
	// LockTTL 是扫表锁的有效期, 需略大于单轮扫描耗时
	LockTTL time.Duration
}

// DBSweeper 是超时关单的第三条通道: 直接扫订单表找漏网的超时订单。
//
// 前两条通道(延迟消息、ZSET 扫描)都依赖「下单成功后登记了关单任务」这个前提。
// 但登记本身也会失败 —— 订单事务已经提交, 紧接着 Redis 和 MQ 同时不可用,
// 这单就没有任何通道认领了, 那份库存会被永久占住。
// 只有直接查订单表才能找到这类订单, 所以必须有这条通道。
//
// **正常情况下它应该什么都扫不到。** Found 持续大于 0 就是告警信号,
// 说明前两条通道在漏任务, 要去查 closeUnregistered 计数与 Redis/MQ 的可用性。
type DBSweeper struct {
	closer *Closer
	repo   *store.OrderRepo
	lock   *store.SweepLock
	cfg    SweeperConfig

	logger   *slog.Logger
	counters SweeperCounters
}

// NewDBSweeper 创建 DB 扫表兜底器。
func NewDBSweeper(closer *Closer, repo *store.OrderRepo, lock *store.SweepLock, cfg SweeperConfig, logger *slog.Logger) (*DBSweeper, error) {
	if closer == nil {
		return nil, errors.New("关单执行器不能为空")
	}
	if repo == nil {
		return nil, errors.New("订单仓储不能为空")
	}
	if lock == nil {
		return nil, errors.New("扫表锁不能为空")
	}
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	if logger == nil {
		logger = slog.Default()
	}
	return &DBSweeper{closer: closer, repo: repo, lock: lock, cfg: cfg, logger: logger}, nil
}

// Counters 返回扫表计数器。
func (s *DBSweeper) Counters() *SweeperCounters { return &s.counters }

// Run 启动扫表循环, 阻塞直到 ctx 被取消。
//
// 与 ZSET 扫描不同, 这里**不在启动时立刻扫一轮**: 进程刚起来时前两条通道
// 还没来得及处理积压, 立刻扫表只会扫出一堆马上就会被正常关掉的订单。
func (s *DBSweeper) Run(ctx context.Context) {
	s.logger.Info("关单 DB 扫表兜底已启动",
		slog.Int64("activityID", s.cfg.ActivityID),
		slog.String("interval", s.cfg.Interval.String()),
		slog.String("grace", s.cfg.Grace.String()))

	ticker := time.NewTicker(s.cfg.Interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			s.logger.Info("关单 DB 扫表兜底已停止")
			return
		case <-ticker.C:
			if _, err := s.SweepOnce(ctx); err != nil && ctx.Err() == nil {
				s.counters.Errors.Add(1)
				s.logger.Error("扫表兜底失败",
					slog.Int64("activityID", s.cfg.ActivityID),
					slog.String("err", err.Error()))
			}
		}
	}
}

// SweepOnce 执行一轮扫表, 返回扫到的漏网订单数。
//
// 完整流程:
//  1. 抢扫表锁, 抢不到说明别的实例正在扫, 本轮跳过
//  2. 按游标翻页查出超过宽限期仍未支付的订单
//  3. 逐个走统一的关单逻辑
//  4. 扫到订单即告警: 正常情况下这里应该是空的
//
// 单独导出是为了让测试能确定性地触发一次扫描。
func (s *DBSweeper) SweepOnce(ctx context.Context) (int, error) {
	// 步骤 1: 抢锁
	acquired, err := s.lock.TryAcquire(ctx)
	if err != nil {
		return 0, err
	}
	if !acquired {
		s.counters.Skipped.Add(1)
		return 0, nil
	}
	defer func() {
		// 用独立的 context 释放锁: ctx 可能已经因为进程退出而取消,
		// 那样连 DEL 都发不出去, 锁只能干等到 TTL 过期
		releaseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
		defer cancel()
		if err := s.lock.Release(releaseCtx); err != nil {
			s.logger.Warn("释放扫表锁失败, 将等待自动过期",
				slog.String("err", err.Error()))
		}
	}()

	s.counters.Sweeps.Add(1)
	before := time.Now().Add(-s.cfg.Grace)

	// 步骤 2 & 3: 翻页处理
	var (
		cursor store.ExpiredOrderRef
		total  int
	)
	for page := 0; page < maxPagesPerSweep; page++ {
		refs, err := s.repo.ListExpiredUnpaid(ctx, s.cfg.ActivityID, before, cursor, s.cfg.Batch)
		if err != nil {
			return total, err
		}
		if len(refs) == 0 {
			break
		}
		total += len(refs)
		s.counters.Found.Add(int64(len(refs)))

		for _, ref := range refs {
			if ctx.Err() != nil {
				return total, ctx.Err()
			}
			s.settle(ctx, ref)
		}

		// 游标推进到本页最后一条。关掉的行下一页自然不会再出现,
		// 关不掉的行(比如刚被支付)靠游标跳过, 不会原地打转
		cursor = refs[len(refs)-1]
		if len(refs) < s.cfg.Batch {
			break
		}
	}

	// 步骤 4: 扫到就是异常
	if total > 0 {
		s.logger.Warn("扫表兜底发现漏网的超时订单, 请检查关单任务登记是否正常",
			slog.Int64("activityID", s.cfg.ActivityID),
			slog.Int("count", total))
	}
	return total, nil
}

// settle 对一条漏网订单执行关单。
//
// 复用 Closer.Settle 而不是直接调 Close, 是为了顺带修复队列状态:
// 万一 ZSET 里其实还留着这条任务, Settle 会在终态时把它移除;
// 若发现订单还没到期(时钟漂移等), 也会按真实到期时间重新登记。
func (s *DBSweeper) settle(ctx context.Context, ref store.ExpiredOrderRef) {
	outcome, err := s.closer.Settle(ctx, s.cfg.ActivityID, ref.OrderNo)
	if err != nil {
		s.counters.Failed.Add(1)
		return
	}
	if outcome == OutcomeClosed {
		s.counters.Closed.Add(1)
	}
}

// validate 校验扫表配置。
func (c *SweeperConfig) validate() error {
	if c.ActivityID <= 0 {
		return fmt.Errorf("closing.dbSweep.activityId 非法: %d", c.ActivityID)
	}
	if c.Interval <= 0 {
		return fmt.Errorf("closing.dbSweep.interval 必须大于 0, 当前 %s", c.Interval)
	}
	if c.Batch <= 0 {
		return fmt.Errorf("closing.dbSweep.batch 必须大于 0, 当前 %d", c.Batch)
	}
	if c.Grace <= 0 {
		return fmt.Errorf("closing.dbSweep.grace 必须大于 0, 当前 %s", c.Grace)
	}
	if c.LockTTL <= 0 {
		return fmt.Errorf("closing.dbSweep.lockTTL 必须大于 0, 当前 %s", c.LockTTL)
	}
	return nil
}
