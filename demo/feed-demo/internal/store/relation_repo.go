package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"feed-demo/internal/model"
)

// RelationRepo 负责关系链的读写。
//
// 真实系统里关注表要存两份冗余:
//
//	t_follow 按 follower_id 分片, 回答「我关注了谁」
//	t_fan    按 followee_id 分片, 回答「谁关注了我」
//
// 因为这两个查询的分片键正好相反, 单靠一张表无论怎么分片都会有一侧变成
// 跨分片扫描。写入时两张表一起写, 用本地事务或最终一致保证。
type RelationRepo struct {
	db *sql.DB
}

// NewRelationRepo 创建关系链仓储。
func NewRelationRepo(db *sql.DB) (*RelationRepo, error) {
	if db == nil {
		return nil, errors.New("数据库连接不能为空")
	}
	return &RelationRepo{db: db}, nil
}

// GetAuthor 按 id 查询作者信息, 不存在时返回 ErrAuthorNotFound。
func (r *RelationRepo) GetAuthor(ctx context.Context, id int64) (*model.Author, error) {
	const q = `SELECT id, nickname, fans_count, active_flag FROM t_user WHERE id = ?`

	var a model.Author
	var active int
	err := r.db.QueryRowContext(ctx, q, id).Scan(&a.ID, &a.Nickname, &a.FansCount, &active)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrAuthorNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("查询用户 %d 失败: %w", id, err)
	}
	a.Active = active == 1
	return &a, nil
}

// ListFansPage 按主键游标分页拉取粉丝 ID。
//
// 对应文档 §1.5 表格的「分批 + 游标」一行:
// 「粉丝列表按 `id > lastId LIMIT 1000` 游标翻页, 绝不能 OFFSET」,
// 以及流程图里「分页拉取粉丝列表 -> 过滤非活跃粉丝」这两个节点(onlyActive 参数)。
//
// 参数 afterID 是上一批的最后一个 follower_id, 传 0 表示从头开始。
//
// 这里坚决不用 LIMIT/OFFSET: 大 V 有几千万粉丝, OFFSET 10000000 会让 MySQL
// 先扫描并丢弃前一千万行, 越翻越慢, 最后直接超时。
// 主键游标 `follower_id > ?` 可以直接定位, 每批耗时恒定。
func (r *RelationRepo) ListFansPage(ctx context.Context, authorID, afterID, limit int64, onlyActive bool) ([]int64, error) {
	if authorID <= 0 {
		return nil, fmt.Errorf("作者 id 非法: %d", authorID)
	}
	if limit <= 0 {
		return nil, fmt.Errorf("limit 必须大于 0, 当前 %d", limit)
	}

	q := `SELECT follower_id FROM t_fan WHERE followee_id = ? AND follower_id > ?`
	if onlyActive {
		// 过滤僵尸粉丝: 给半年不登录的用户写收件箱, 写入和内存全是白费。
		// 这些用户回归登录时再用拉模型现场回补即可。
		q += ` AND active_flag = 1`
	}
	q += ` ORDER BY follower_id LIMIT ?`

	rows, err := r.db.QueryContext(ctx, q, authorID, afterID, limit)
	if err != nil {
		return nil, fmt.Errorf("分页查询作者 %d 的粉丝失败: %w", authorID, err)
	}
	defer func() { _ = rows.Close() }()

	ids := make([]int64, 0, limit)
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("扫描粉丝 id 失败: %w", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("遍历粉丝结果集失败: %w", err)
	}
	return ids, nil
}

// ListBigVFollowees 查询「我关注的大 V」, 也就是读扩散那一路的数据源。
//
// 对应文档 §1.6 时序图里的「SMEMBERS follow:bigv:{uid}」那一步。
// 图里画的是 Redis SET, 本方法先给出 DB 版本, 缓存版本见 [CachedRelation]。
//
// limit 是必须的: 关注了 500 个大 V 的用户如果每次刷新都归并 500 个发件箱,
// 读放大会直接把服务打垮。按粉丝数倒序取前 N 个是一种简单有效的取舍。
//
// 生产环境应当把这个结果缓存到 Redis SET(feed:bigv:{uid}), 关注/取关时失效,
// 而不是每次读时间线都 join 一次数据库。
func (r *RelationRepo) ListBigVFollowees(ctx context.Context, userID, fansThreshold, limit int64) ([]int64, error) {
	if userID <= 0 {
		return nil, fmt.Errorf("用户 id 非法: %d", userID)
	}
	if limit <= 0 {
		return nil, fmt.Errorf("limit 必须大于 0, 当前 %d", limit)
	}

	const q = `SELECT f.followee_id
	           FROM   t_follow f
	           JOIN   t_user u ON u.id = f.followee_id
	           WHERE  f.follower_id = ? AND u.fans_count >= ?
	           ORDER BY u.fans_count DESC
	           LIMIT  ?`

	rows, err := r.db.QueryContext(ctx, q, userID, fansThreshold, limit)
	if err != nil {
		return nil, fmt.Errorf("查询用户 %d 关注的大 V 失败: %w", userID, err)
	}
	defer func() { _ = rows.Close() }()

	ids := make([]int64, 0, limit)
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("扫描大 V id 失败: %w", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("遍历大 V 结果集失败: %w", err)
	}
	return ids, nil
}

// ListNormalFollowees 查询「我关注的普通作者」, 也就是大 V 之外的那一部分。
//
// 用途是收件箱的**现场重建**:
//   - 长期不活跃的用户不会被写扩散, 回归登录时收件箱是空的
//   - 收件箱是缓存型数据, 被 LRU 淘汰后也需要重建
//
// 两种情况都用同一个办法解决: 临时切换成拉模型, 把关注的普通作者的发件箱
// 归并一次写回收件箱, 之后恢复推模型。大 V 不在此列, 因为读取时本来就会
// 实时归并他们的发件箱, 重复写进收件箱只是浪费。
func (r *RelationRepo) ListNormalFollowees(ctx context.Context, userID, fansThreshold, limit int64) ([]int64, error) {
	if userID <= 0 {
		return nil, fmt.Errorf("用户 id 非法: %d", userID)
	}
	if limit <= 0 {
		return nil, fmt.Errorf("limit 必须大于 0, 当前 %d", limit)
	}

	const q = `SELECT f.followee_id
	           FROM   t_follow f
	           JOIN   t_user u ON u.id = f.followee_id
	           WHERE  f.follower_id = ? AND u.fans_count < ?
	           ORDER BY f.followee_id
	           LIMIT  ?`

	rows, err := r.db.QueryContext(ctx, q, userID, fansThreshold, limit)
	if err != nil {
		return nil, fmt.Errorf("查询用户 %d 关注的普通作者失败: %w", userID, err)
	}
	defer func() { _ = rows.Close() }()

	ids := make([]int64, 0, limit)
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("扫描作者 id 失败: %w", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("遍历作者结果集失败: %w", err)
	}
	return ids, nil
}

// IsFollowing 判断 followerID 是否关注了 followeeID, 用于读时的可见性过滤。
func (r *RelationRepo) IsFollowing(ctx context.Context, followerID, followeeID int64) (bool, error) {
	const q = `SELECT 1 FROM t_follow WHERE follower_id = ? AND followee_id = ?`

	var one int
	err := r.db.QueryRowContext(ctx, q, followerID, followeeID).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("查询关注关系失败: %w", err)
	}
	return true, nil
}

// Follow 建立关注关系。
//
// 完整流程:
//  1. 开启事务
//  2. 写 t_follow(我关注了谁), 冲突说明重复关注, 返回 ErrAlreadyFollowed
//  3. 写 t_fan(谁关注了我), 冗余关注者的活跃标记, 供扩散时过滤
//  4. 被关注者粉丝数 +1 —— 这个计数决定他是否被判定为大 V
//  5. 提交
//
// 注意 fans_count 是热点行: 大 V 被大量关注时这一行会成为写热点。
// 生产环境应当把它拆成独立的计数表, 或用 Redis 计数 + 定时回写。
func (r *RelationRepo) Follow(ctx context.Context, followerID, followeeID int64) error {
	if followerID <= 0 || followeeID <= 0 {
		return fmt.Errorf("关注参数非法: follower=%d followee=%d", followerID, followeeID)
	}
	if followerID == followeeID {
		return errors.New("不能关注自己")
	}

	// 步骤 1
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("开启事务失败: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	// 步骤 2: INSERT IGNORE + 唯一主键 = 幂等
	res, err := tx.ExecContext(ctx,
		`INSERT IGNORE INTO t_follow (follower_id, followee_id) VALUES (?, ?)`,
		followerID, followeeID)
	if err != nil {
		return fmt.Errorf("写入关注表失败: %w", err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("读取关注表影响行数失败: %w", err)
	}
	if affected == 0 {
		return ErrAlreadyFollowed
	}

	// 步骤 3: 把关注者的活跃标记冗余进粉丝表, 扩散时可以直接过滤而不用回查用户表
	if _, err := tx.ExecContext(ctx,
		`INSERT IGNORE INTO t_fan (followee_id, follower_id, active_flag)
		 SELECT ?, ?, active_flag FROM t_user WHERE id = ?`,
		followeeID, followerID, followerID); err != nil {
		return fmt.Errorf("写入粉丝表失败: %w", err)
	}

	// 步骤 4
	if _, err := tx.ExecContext(ctx,
		`UPDATE t_user SET fans_count = fans_count + 1 WHERE id = ?`, followeeID); err != nil {
		return fmt.Errorf("更新粉丝数失败: %w", err)
	}

	// 步骤 5
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("提交关注事务失败: %w", err)
	}
	return nil
}

// Unfollow 取消关注。
//
// 只删关系, **不去清理已经扩散到收件箱里的历史内容**:
// 一条一条删的代价远大于收益, 读取时按当前关系过滤即可。
func (r *RelationRepo) Unfollow(ctx context.Context, followerID, followeeID int64) error {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("开启事务失败: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	res, err := tx.ExecContext(ctx,
		`DELETE FROM t_follow WHERE follower_id = ? AND followee_id = ?`, followerID, followeeID)
	if err != nil {
		return fmt.Errorf("删除关注关系失败: %w", err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("读取影响行数失败: %w", err)
	}
	if affected == 0 {
		// 本来就没关注, 幂等返回成功
		return nil
	}

	if _, err := tx.ExecContext(ctx,
		`DELETE FROM t_fan WHERE followee_id = ? AND follower_id = ?`, followeeID, followerID); err != nil {
		return fmt.Errorf("删除粉丝关系失败: %w", err)
	}
	// 用 GREATEST 兜底, 避免任何异常路径把粉丝数减成负数
	if _, err := tx.ExecContext(ctx,
		`UPDATE t_user SET fans_count = GREATEST(fans_count - 1, 0) WHERE id = ?`, followeeID); err != nil {
		return fmt.Errorf("更新粉丝数失败: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("提交取关事务失败: %w", err)
	}
	return nil
}
