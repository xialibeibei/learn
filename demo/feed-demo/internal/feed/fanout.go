package feed

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"feed-demo/internal/model"
	"feed-demo/internal/store"
)

// FanoutTimeline 是扩散所需的时间线写入能力。
type FanoutTimeline interface {
	PushInboxBatch(ctx context.Context, userIDs []int64, videoID int64) (int, error)
}

// FanoutRelation 是扩散所需的粉丝分页能力。
type FanoutRelation interface {
	ListFansPage(ctx context.Context, authorID, afterID, limit int64, onlyActive bool) ([]int64, error)
}

// FanoutTasks 是扩散任务的领取与进度维护能力。
type FanoutTasks interface {
	Claim(ctx context.Context, staleAfter time.Duration) (*model.FanoutTask, error)
	SaveProgress(ctx context.Context, taskID, cursorID, doneCount int64) error
	Finish(ctx context.Context, taskID, doneCount int64) error
	Fail(ctx context.Context, taskID int64, maxRetry int) (bool, error)
}

// FanoutOptions 是扩散 worker 的可调参数。
type FanoutOptions struct {
	// Workers 是并发处理任务的协程数
	Workers int
	// BatchSize 是每批拉取的粉丝数, 同时也是一次 pipeline 的命令批量
	BatchSize int64
	// BatchInterval 是批与批之间的固定间隔, 也就是扩散限速。
	// 不限速时, 一个百万粉账号的扩散会瞬间打满 Redis 分片, 拖垮全站读取。
	BatchInterval time.Duration
	// PollInterval 是无任务时的轮询间隔
	PollInterval time.Duration
	// MaxRetry 是任务失败后的最大重试次数
	MaxRetry int
	// OnlyActiveFans 决定是否只扩散给活跃粉丝
	OnlyActiveFans bool
	// StaleAfter 用于回收僵尸任务: 进行中的任务超过这个时长没有进展,
	// 就认为处理它的 worker 已经挂了, 允许别的 worker 从断点接手
	StaleAfter time.Duration
}

// Fanout 是写扩散的执行器。
//
// 对应文档 short-video-platform.md §1.5「发布链路：怎么保证扩散任务不丢」,
// 具体是流程图里「分页拉取粉丝列表 -> 过滤非活跃粉丝 -> Pipeline 批量 ZADD」
// 那个循环。下面六条难点与该节「几个必须注意的点」那张表逐行对应:
//
//	分批   —— 一次性把几千万粉丝拉进内存会直接 OOM        (表: 分批 + 游标)
//	游标   —— 用主键游标翻页, 不能用 OFFSET, 否则越翻越慢  (表: 分批 + 游标)
//	断点   —— 每批完成后落库, 崩溃后从断点继续而不是从头重来 (表: 断点续传)
//	限速   —— 批与批之间留间隔, 避免大扇出任务打满 Redis    (表: 扩散限速)
//	幂等   —— ZADD 天然幂等, 所以重试、重跑都不会产生重复内容 (表: 幂等)
//	过滤   —— 跳过僵尸粉丝, 省下的是实打实的写入和内存      (表: 优先级队列的简化版)
//
// 表里「审核后才扩散」那一条不在本类型, 在 [Service.Approve]。
type Fanout struct {
	timeline FanoutTimeline
	relation FanoutRelation
	tasks    FanoutTasks
	opt      FanoutOptions
	logger   *slog.Logger

	wg sync.WaitGroup
}

// NewFanout 创建扩散执行器。
func NewFanout(
	timeline FanoutTimeline,
	relation FanoutRelation,
	tasks FanoutTasks,
	opt FanoutOptions,
	logger *slog.Logger,
) (*Fanout, error) {
	if timeline == nil || relation == nil || tasks == nil {
		return nil, errors.New("扩散依赖不能为空")
	}
	if opt.Workers <= 0 {
		return nil, fmt.Errorf("workers 必须大于 0, 当前 %d", opt.Workers)
	}
	if opt.BatchSize <= 0 {
		return nil, fmt.Errorf("batchSize 必须大于 0, 当前 %d", opt.BatchSize)
	}
	if opt.PollInterval <= 0 {
		return nil, errors.New("pollInterval 必须大于 0")
	}
	if opt.StaleAfter <= 0 {
		opt.StaleAfter = time.Minute
	}
	if logger == nil {
		logger = slog.Default()
	}
	return &Fanout{timeline: timeline, relation: relation, tasks: tasks, opt: opt, logger: logger}, nil
}

// Start 启动固定数量的 worker 协程, ctx 取消后各协程会自行退出。
func (f *Fanout) Start(ctx context.Context) {
	for i := 0; i < f.opt.Workers; i++ {
		f.wg.Add(1)
		go func(id int) {
			defer f.wg.Done()
			f.loop(ctx, id)
		}(i)
	}
	f.logger.Info("扩散 worker 已启动",
		slog.Int("workers", f.opt.Workers),
		slog.Int64("batchSize", f.opt.BatchSize),
		slog.String("batchInterval", f.opt.BatchInterval.String()),
		slog.Bool("onlyActiveFans", f.opt.OnlyActiveFans))
}

// Wait 等待所有 worker 退出, 用于优雅关闭。
func (f *Fanout) Wait() { f.wg.Wait() }

// loop 是单个 worker 的主循环: 有任务就处理, 没任务就退避轮询。
func (f *Fanout) loop(ctx context.Context, workerID int) {
	timer := time.NewTimer(f.opt.PollInterval)
	defer timer.Stop()

	for {
		select {
		case <-ctx.Done():
			f.logger.Info("扩散 worker 退出", slog.Int("workerId", workerID))
			return
		default:
		}

		handled, err := f.RunOnce(ctx)
		if err != nil && !errors.Is(err, context.Canceled) {
			f.logger.Error("处理扩散任务出错",
				slog.Int("workerId", workerID), slog.String("err", err.Error()))
		}
		if handled {
			// 刚处理完一条, 立刻尝试下一条, 不必等轮询间隔
			continue
		}

		// 没任务时退避, 避免空转打满 CPU 和数据库
		timer.Reset(f.opt.PollInterval)
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
	}
}

// RunOnce 领取并处理一条扩散任务, 返回是否真的处理了任务。
//
// 完整流程:
//  1. 领取任务, 没有则直接返回
//  2. 从断点开始逐批扩散
//  3. 成功则标记完成, 失败则按重试策略回退
//
// 单独暴露这个方法是为了让测试可以精确控制节奏, 不必依赖后台协程的时序。
func (f *Fanout) RunOnce(ctx context.Context) (bool, error) {
	// 步骤 1
	task, err := f.tasks.Claim(ctx, f.opt.StaleAfter)
	if errors.Is(err, store.ErrTaskNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}

	// 步骤 2
	start := time.Now()
	done, cursor, err := f.spread(ctx, task)

	// 步骤 3
	if err != nil {
		// 无论成败都先把已完成的进度落库, 这样重试时能从断点继续
		if saveErr := f.tasks.SaveProgress(ctx, task.ID, cursor, done); saveErr != nil {
			f.logger.Warn("保存断点失败", slog.Int64("taskId", task.ID), slog.String("err", saveErr.Error()))
		}
		if errors.Is(err, context.Canceled) {
			// 服务正在关闭, 任务留在「进行中」, 由 StaleAfter 机制回收后继续
			return true, nil
		}
		exhausted, failErr := f.tasks.Fail(ctx, task.ID, f.opt.MaxRetry)
		if failErr != nil {
			return true, failErr
		}
		if exhausted {
			// 重试耗尽的任务必须暴露出来, 而不是默默重试到天荒地老
			f.logger.Error("扩散任务重试耗尽, 需人工介入",
				slog.Int64("taskId", task.ID),
				slog.Int64("videoId", task.VideoID),
				slog.Int64("doneCount", done))
		}
		return true, fmt.Errorf("扩散视频 %d 失败(已完成 %d 个): %w", task.VideoID, done, err)
	}

	if err := f.tasks.Finish(ctx, task.ID, done); err != nil {
		return true, err
	}
	f.logger.Info("扩散完成",
		slog.Int64("videoId", task.VideoID),
		slog.Int64("authorId", task.AuthorID),
		slog.Int64("fans", done),
		slog.String("cost", time.Since(start).String()))
	return true, nil
}

// spread 从断点开始逐批扩散, 返回已完成数量与最后的游标。
//
// 完整流程:
//  1. 按主键游标拉一批粉丝(可选只取活跃粉丝)
//  2. 拉空说明扩散完毕
//  3. pipeline 批量写入这批粉丝的收件箱
//  4. 推进游标、累加计数并落库断点
//  5. 按配置的间隔限速后进入下一批
func (f *Fanout) spread(ctx context.Context, task *model.FanoutTask) (int64, int64, error) {
	done := task.DoneCount
	cursor := task.CursorID

	for {
		select {
		case <-ctx.Done():
			return done, cursor, ctx.Err()
		default:
		}

		// 步骤 1
		fans, err := f.relation.ListFansPage(ctx, task.AuthorID, cursor, f.opt.BatchSize, f.opt.OnlyActiveFans)
		if err != nil {
			return done, cursor, err
		}

		// 步骤 2
		if len(fans) == 0 {
			return done, cursor, nil
		}

		// 步骤 3
		n, err := f.timeline.PushInboxBatch(ctx, fans, task.VideoID)
		if err != nil {
			// 已成功的部分也要计入: ZADD 幂等, 重试时重复写这批是安全的,
			// 但游标不能推进, 否则会漏掉这批里写失败的粉丝
			return done + int64(n), cursor, err
		}

		// 步骤 4
		cursor = fans[len(fans)-1]
		done += int64(n)
		if err := f.tasks.SaveProgress(ctx, task.ID, cursor, done); err != nil {
			return done, cursor, err
		}

		// 步骤 5
		if f.opt.BatchInterval > 0 {
			select {
			case <-ctx.Done():
				return done, cursor, ctx.Err()
			case <-time.After(f.opt.BatchInterval):
			}
		}
	}
}
