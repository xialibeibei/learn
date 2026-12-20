package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"feed-demo/internal/model"
)

// VideoRepo 负责视频元数据的读写。
//
// 时间线里只存视频 ID, 标题、封面这些元数据在读取阶段批量回查。
// 这么做有两个原因:
//  1. 收件箱要冗余成千上万份, 只存 8 字节的 ID 才扛得住
//  2. 标题、封面、状态是会变的, 冗余进收件箱就得处理更新扩散, 得不偿失
type VideoRepo struct {
	db *sql.DB
}

// NewVideoRepo 创建视频仓储。
func NewVideoRepo(db *sql.DB) (*VideoRepo, error) {
	if db == nil {
		return nil, errors.New("数据库连接不能为空")
	}
	return &VideoRepo{db: db}, nil
}

// Create 写入一条待审核的视频。
func (r *VideoRepo) Create(ctx context.Context, v *model.Video) error {
	if v == nil || v.ID <= 0 || v.AuthorID <= 0 {
		return fmt.Errorf("视频参数非法: %+v", v)
	}

	const q = `INSERT INTO t_video (id, author_id, title, status, visibility) VALUES (?, ?, ?, ?, ?)`
	if _, err := r.db.ExecContext(ctx, q, v.ID, v.AuthorID, v.Title, v.Status, v.Visibility); err != nil {
		return fmt.Errorf("写入视频 %d 失败: %w", v.ID, err)
	}
	return nil
}

// Approve 把视频从「待审核」推进到「已发布」。
//
// 用带前置状态的条件更新, 而不是先查后改:
//
//	UPDATE ... SET status = 已发布 WHERE id = ? AND status = 待审核
//
// affected_rows = 0 就说明状态机的前置条件不满足(重复审核、已被删除),
// 这样并发调用两次审核也只会有一次成功, 扩散任务因此只会被创建一次。
func (r *VideoRepo) Approve(ctx context.Context, videoID int64) (*model.Video, error) {
	const q = `UPDATE t_video SET status = ? WHERE id = ? AND status = ?`

	res, err := r.db.ExecContext(ctx, q, model.VideoStatusPublished, videoID, model.VideoStatusPending)
	if err != nil {
		return nil, fmt.Errorf("审核视频 %d 失败: %w", videoID, err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return nil, fmt.Errorf("读取影响行数失败: %w", err)
	}
	if affected == 0 {
		// 区分「不存在」和「状态不对」, 两者的处理方式完全不同
		v, err := r.Get(ctx, videoID)
		if err != nil {
			return nil, err
		}
		return v, ErrVideoStatusConflict
	}
	return r.Get(ctx, videoID)
}

// UpdateStatus 直接改状态, 供「删除 / 下架」使用。
//
// 注意: 这里只改一行元数据, 不去动任何收件箱。
// 已经扩散出去的 ID 靠读取阶段的 Visible() 过滤掉, 这是唯一可行的做法。
func (r *VideoRepo) UpdateStatus(ctx context.Context, videoID int64, status int) error {
	res, err := r.db.ExecContext(ctx, `UPDATE t_video SET status = ? WHERE id = ?`, status, videoID)
	if err != nil {
		return fmt.Errorf("更新视频 %d 状态失败: %w", videoID, err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("读取影响行数失败: %w", err)
	}
	if affected == 0 {
		return ErrVideoNotFound
	}
	return nil
}

// Get 查询单条视频。
func (r *VideoRepo) Get(ctx context.Context, videoID int64) (*model.Video, error) {
	const q = `SELECT id, author_id, title, status, visibility, created_at FROM t_video WHERE id = ?`

	var v model.Video
	err := r.db.QueryRowContext(ctx, q, videoID).
		Scan(&v.ID, &v.AuthorID, &v.Title, &v.Status, &v.Visibility, &v.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrVideoNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("查询视频 %d 失败: %w", videoID, err)
	}
	return &v, nil
}

// ListByIDs 批量查询视频元数据, 返回 id -> 视频 的映射。
//
// 时间线读取时一定要用批量查询: 一页 20 条内容如果发 20 次单查,
// 就是典型的 N+1 问题, 在扇出归并的场景下会被进一步放大。
func (r *VideoRepo) ListByIDs(ctx context.Context, ids []int64) (map[int64]*model.Video, error) {
	result := make(map[int64]*model.Video, len(ids))
	if len(ids) == 0 {
		return result, nil
	}

	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(ids)), ",")
	q := fmt.Sprintf(
		`SELECT id, author_id, title, status, visibility, created_at FROM t_video WHERE id IN (%s)`,
		placeholders)

	args := make([]any, 0, len(ids))
	for _, id := range ids {
		args = append(args, id)
	}

	rows, err := r.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("批量查询视频失败: %w", err)
	}
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var v model.Video
		if err := rows.Scan(&v.ID, &v.AuthorID, &v.Title, &v.Status, &v.Visibility, &v.CreatedAt); err != nil {
			return nil, fmt.Errorf("扫描视频行失败: %w", err)
		}
		result[v.ID] = &v
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("遍历视频结果集失败: %w", err)
	}
	return result, nil
}

// ListPublishedByAuthor 查询作者最近发布的视频 ID, 倒序。
//
// 两个用途:
//  1. 新关注时回补历史内容
//  2. 发件箱在 Redis 中被淘汰后回源重建
func (r *VideoRepo) ListPublishedByAuthor(ctx context.Context, authorID, limit int64) ([]int64, error) {
	if limit <= 0 {
		return nil, fmt.Errorf("limit 必须大于 0, 当前 %d", limit)
	}

	const q = `SELECT id FROM t_video
	           WHERE  author_id = ? AND status = ? AND visibility = ?
	           ORDER BY id DESC LIMIT ?`

	rows, err := r.db.QueryContext(ctx, q, authorID, model.VideoStatusPublished, model.VisibilityPublic, limit)
	if err != nil {
		return nil, fmt.Errorf("查询作者 %d 的视频失败: %w", authorID, err)
	}
	defer func() { _ = rows.Close() }()

	ids := make([]int64, 0, limit)
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("扫描视频 id 失败: %w", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("遍历视频 id 结果集失败: %w", err)
	}
	return ids, nil
}
