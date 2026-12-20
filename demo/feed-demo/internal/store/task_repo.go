package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"feed-demo/internal/model"
)

// TaskRepo 负责扩散任务的持久化。
//
// 对应文档 short-video-platform.md §1.5 开头那句判断:
// 「发布是典型的『本地事务 + 下游动作』场景, 直接在业务代码里 `发布成功后
// for 循环写 Redis` 有两个致命问题: 接口会超时, 进程重启任务就丢了」。
// 下面三条就是这句话的展开。任务表同时也是 §1.8「扩散中途失败」那一行的落点
// ——「靠任务表的断点 + 定时扫描重试; 扩散任务表要有状态和重试次数」。
//
// 为什么扩散一定要落任务表, 而不是在发布接口里直接 for 循环写收件箱:
//  1. 大 V 有几千万粉丝, 同步扩散会让发布接口直接超时
//  2. 进程重启、发布失败时, 内存里的循环进度就没了, 粉丝永远收不到
//  3. 有了任务表才能做断点续传、重试、限速和进度观测
//
// 生产环境通常是「本地消息表 + MQ + 消费者」的组合, 这里用「任务表 + 轮询
// worker」把同一套语义压缩成最小可运行形态, 省掉一个中间件依赖。
type TaskRepo struct {
	db *sql.DB
}

// NewTaskRepo 创建扩散任务仓储。
func NewTaskRepo(db *sql.DB) (*TaskRepo, error) {
	if db == nil {
		return nil, errors.New("数据库连接不能为空")
	}
	return &TaskRepo{db: db}, nil
}

// Create 创建一条待处理的扩散任务。
//
// video_id 上有唯一索引, 因此重复调用(比如审核回调被重投)不会产生两条任务,
// 返回 ErrDuplicateTask 让调用方按幂等成功处理。
func (r *TaskRepo) Create(ctx context.Context, videoID, authorID int64) error {
	if videoID <= 0 || authorID <= 0 {
		return fmt.Errorf("任务参数非法: videoID=%d authorID=%d", videoID, authorID)
	}

	const q = `INSERT IGNORE INTO t_fanout_task (video_id, author_id, status) VALUES (?, ?, ?)`
	res, err := r.db.ExecContext(ctx, q, videoID, authorID, model.TaskStatusPending)
	if err != nil {
		return fmt.Errorf("创建视频 %d 的扩散任务失败: %w", videoID, err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("读取影响行数失败: %w", err)
	}
	if affected == 0 {
		return ErrDuplicateTask
	}
	return nil
}

// Claim 领取一条待处理的扩散任务, 没有可领取的任务时返回 ErrTaskNotFound。
//
// 完整流程:
//  1. 开启事务
//  2. SELECT ... FOR UPDATE SKIP LOCKED 抢占一行, 多个 worker 不会抢到同一条
//  3. 把状态置为「进行中」并刷新 updated_at(相当于续租)
//  4. 提交并返回任务(含断点游标)
//
// 两个关键点:
//   - SKIP LOCKED 让并发 worker 直接跳过已被别人锁住的行, 而不是排队等锁,
//     这是 MySQL 8 做任务队列的标准姿势
//   - staleAfter 用来回收「僵尸任务」: worker 崩溃后任务会一直停在「进行中」,
//     超过这个时长就允许别的 worker 重新领取, 从 cursor_id 继续
func (r *TaskRepo) Claim(ctx context.Context, staleAfter time.Duration) (*model.FanoutTask, error) {
	// 步骤 1
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("开启事务失败: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	// 步骤 2
	const selectQ = `SELECT id, video_id, author_id, cursor_id, done_count, status, retry
	                 FROM   t_fanout_task
	                 WHERE  status = ?
	                    OR (status = ? AND updated_at < DATE_SUB(NOW(), INTERVAL ? SECOND))
	                 ORDER BY id
	                 LIMIT  1
	                 FOR UPDATE SKIP LOCKED`

	staleSeconds := int64(staleAfter / time.Second)
	if staleSeconds <= 0 {
		staleSeconds = 60
	}

	var t model.FanoutTask
	err = tx.QueryRowContext(ctx, selectQ,
		model.TaskStatusPending, model.TaskStatusRunning, staleSeconds).
		Scan(&t.ID, &t.VideoID, &t.AuthorID, &t.CursorID, &t.DoneCount, &t.Status, &t.Retry)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrTaskNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("领取扩散任务失败: %w", err)
	}

	// 步骤 3
	if _, err := tx.ExecContext(ctx,
		`UPDATE t_fanout_task SET status = ?, updated_at = NOW() WHERE id = ?`,
		model.TaskStatusRunning, t.ID); err != nil {
		return nil, fmt.Errorf("标记任务 %d 为进行中失败: %w", t.ID, err)
	}

	// 步骤 4
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("提交领取事务失败: %w", err)
	}
	t.Status = model.TaskStatusRunning
	return &t, nil
}

// SaveProgress 保存断点。
//
// 对应文档 §1.5 表格的「断点续传」一行:
// 「每批完成后把 lastFollowerId 写回任务表, worker 崩溃后从断点继续, 而不是从头重来」。
//
// 每处理完一批粉丝就调用一次。这条 UPDATE 看似频繁, 但它是崩溃恢复的唯一
// 依据 —— 少了它, worker 一崩就要从第一个粉丝重新扩散。
// 同时刷新 updated_at, 相当于向 Claim 的僵尸检测续租。
func (r *TaskRepo) SaveProgress(ctx context.Context, taskID, cursorID, doneCount int64) error {
	const q = `UPDATE t_fanout_task SET cursor_id = ?, done_count = ?, updated_at = NOW() WHERE id = ?`
	if _, err := r.db.ExecContext(ctx, q, cursorID, doneCount, taskID); err != nil {
		return fmt.Errorf("保存任务 %d 的断点失败: %w", taskID, err)
	}
	return nil
}

// Finish 把任务标记为完成。
func (r *TaskRepo) Finish(ctx context.Context, taskID, doneCount int64) error {
	const q = `UPDATE t_fanout_task SET status = ?, done_count = ?, updated_at = NOW() WHERE id = ?`
	if _, err := r.db.ExecContext(ctx, q, model.TaskStatusDone, doneCount, taskID); err != nil {
		return fmt.Errorf("完成任务 %d 失败: %w", taskID, err)
	}
	return nil
}

// Fail 处理任务失败, 返回该任务是否已被判定为最终失败。
//
// 重试次数没用尽就退回「待处理」, 下一轮会被重新领取并从断点继续;
// 用尽后置为「失败」并停止重试 —— 无限重试只会让一个坏任务持续消耗资源,
// 这类任务必须暴露给告警而不是默默重试。
func (r *TaskRepo) Fail(ctx context.Context, taskID int64, maxRetry int) (bool, error) {
	const q = `UPDATE t_fanout_task
	           SET    retry = retry + 1,
	                  status = IF(retry + 1 > ?, ?, ?),
	                  updated_at = NOW()
	           WHERE  id = ?`

	if _, err := r.db.ExecContext(ctx, q, maxRetry, model.TaskStatusFailed, model.TaskStatusPending, taskID); err != nil {
		return false, fmt.Errorf("标记任务 %d 失败状态时出错: %w", taskID, err)
	}

	var status int
	if err := r.db.QueryRowContext(ctx, `SELECT status FROM t_fanout_task WHERE id = ?`, taskID).Scan(&status); err != nil {
		return false, fmt.Errorf("查询任务 %d 状态失败: %w", taskID, err)
	}
	return status == model.TaskStatusFailed, nil
}

// GetByVideoID 按视频 id 查询扩散任务, 用于观察扩散进度。
func (r *TaskRepo) GetByVideoID(ctx context.Context, videoID int64) (*model.FanoutTask, error) {
	const q = `SELECT id, video_id, author_id, cursor_id, done_count, status, retry, created_at, updated_at
	           FROM   t_fanout_task WHERE video_id = ?`

	var t model.FanoutTask
	err := r.db.QueryRowContext(ctx, q, videoID).
		Scan(&t.ID, &t.VideoID, &t.AuthorID, &t.CursorID, &t.DoneCount, &t.Status, &t.Retry, &t.CreatedAt, &t.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrTaskNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("查询视频 %d 的扩散任务失败: %w", videoID, err)
	}
	return &t, nil
}
