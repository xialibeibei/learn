package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/go-sql-driver/mysql"
)

// mysqlErrDuplicateEntry 是 MySQL 唯一键冲突的错误码。
const mysqlErrDuplicateEntry = 1062

// Order 秒杀订单。
type Order struct {
	OrderNo    string
	RequestID  string
	ActivityID int64
	UserID     int64
	Qty        int64
	AmountFen  int64
	Status     string
	ExpireAt   time.Time
	CreatedAt  time.Time
}

// Activity 秒杀活动。
type Activity struct {
	ID           int64
	Title        string
	Total        int64
	LimitPerUser int64
	PriceFen     int64
	Status       int
}

// Stats 用于活动结束后的三方对账。
type Stats struct {
	ActivityID int64 `json:"activityId"`
	Total      int64 `json:"total"`
	DBRemain   int64 `json:"dbRemain"`
	OrderCount int64 `json:"orderCount"`
	SoldQty    int64 `json:"soldQty"`
}

// OrderRepo 负责订单与库存的持久化, 是秒杀三层防线中的第二层。
//
// MySQL 在整套设计里是**唯一的真相源**: 即便 Redis 挂了、key 被淘汰、
// 脚本有 bug, 只要这一层的条件更新还在, 库存就不会被卖成负数。
type OrderRepo struct {
	db *sql.DB
}

// NewOrderRepo 创建订单仓储。
func NewOrderRepo(db *sql.DB) (*OrderRepo, error) {
	if db == nil {
		return nil, errors.New("数据库连接不能为空")
	}
	return &OrderRepo{db: db}, nil
}

// GetActivity 查询活动信息。
func (r *OrderRepo) GetActivity(ctx context.Context, activityID int64) (*Activity, error) {
	const q = `SELECT id, title, total, limit_per_user, price_fen, status
	           FROM t_seckill_activity WHERE id = ?`

	var a Activity
	err := r.db.QueryRowContext(ctx, q, activityID).
		Scan(&a.ID, &a.Title, &a.Total, &a.LimitPerUser, &a.PriceFen, &a.Status)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("活动 %d 不存在", activityID)
	}
	if err != nil {
		return nil, fmt.Errorf("查询活动 %d 失败: %w", activityID, err)
	}
	return &a, nil
}

// CreateOrder 在一个本地事务内创建订单并扣减库存。
//
// 这是整套方案里最关键的一段代码, 完整流程:
//  1. 开启事务
//  2. 先插订单: request_id 唯一索引保证请求幂等,
//     (activity_id, user_id) 唯一索引兜底限购
//  3. 再做条件扣减 UPDATE ... WHERE stock >= qty, 用受影响行数判断成败
//  4. 任一步失败则回滚, 库存与订单要么都成立要么都不成立
//
// 两个刻意的设计选择:
//   - 扣库存放在事务的**最后一步**。行锁从 UPDATE 开始一直持有到 COMMIT,
//     越晚加锁, 热点行的锁持有时间越短, 单行吞吐越高。
//   - 条件里只写 stock >= qty, **不使用 version 乐观锁**。单字段增减本身
//     就是原子的条件更新, 加 version 只会让大量本可成功的请求因版本不匹配
//     而失败重试。
func (r *OrderRepo) CreateOrder(ctx context.Context, o *Order) (err error) {
	if o == nil {
		return errors.New("订单不能为空")
	}
	if err = o.validate(); err != nil {
		return err
	}

	// 步骤 1: 开启事务
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("开启事务失败: %w", err)
	}
	defer func() {
		if err != nil {
			// 回滚失败通常意味着连接已断, 这里不覆盖原始错误
			_ = tx.Rollback()
		}
	}()

	// 步骤 2: 插入订单, 由唯一索引承担幂等与限购的最终保证
	const insertSQL = `INSERT INTO t_order
		(order_no, request_id, activity_id, user_id, qty, amount_fen, status, expire_at, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`
	if _, err = tx.ExecContext(ctx, insertSQL,
		o.OrderNo, o.RequestID, o.ActivityID, o.UserID, o.Qty,
		o.AmountFen, o.Status, o.ExpireAt, o.CreatedAt,
	); err != nil {
		switch {
		case isDuplicateKey(err, "uk_request"):
			err = ErrDuplicateRequest
		case isDuplicateKey(err, "uk_activity_user"):
			err = ErrUserLimitExceeded
		default:
			err = fmt.Errorf("插入订单失败: %w", err)
		}
		return err
	}

	// 步骤 3: 条件扣减库存, 放在事务最后一步以缩短热点行锁的持有时间
	const deductSQL = `UPDATE t_seckill_stock
		SET stock = stock - ?
		WHERE activity_id = ? AND bucket_id = 0 AND stock >= ?`
	res, err := tx.ExecContext(ctx, deductSQL, o.Qty, o.ActivityID, o.Qty)
	if err != nil {
		return fmt.Errorf("扣减库存失败: %w", err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("读取受影响行数失败: %w", err)
	}
	// 受影响行数为 0 说明 stock >= qty 不成立, 即库存不足
	if affected == 0 {
		err = ErrSoldOut
		return err
	}

	// 步骤 4: 提交
	if err = tx.Commit(); err != nil {
		return fmt.Errorf("提交事务失败: %w", err)
	}
	return nil
}

// CreateOrderNaive 是**故意写错**的实现, 只用于演示超卖是怎么发生的。
//
// 它模拟最常见的错误写法: 先 SELECT 查库存, 在应用层判断够不够,
// 再无条件 UPDATE 扣减。这三步不是原子的, 并发下多个请求会同时读到
// 同一个「还有库存」的快照, 于是一起扣, 库存被扣成负数。
//
// 生产代码里绝对不要这么写。
func (r *OrderRepo) CreateOrderNaive(ctx context.Context, o *Order) error {
	if o == nil {
		return errors.New("订单不能为空")
	}
	if err := o.validate(); err != nil {
		return err
	}

	// 步骤 1: 先查库存(非加锁读, 拿到的是快照)
	var stock int64
	const selectSQL = `SELECT stock FROM t_seckill_stock WHERE activity_id = ? AND bucket_id = 0`
	if err := r.db.QueryRowContext(ctx, selectSQL, o.ActivityID).Scan(&stock); err != nil {
		return fmt.Errorf("查询库存失败: %w", err)
	}

	// 步骤 2: 在应用层判断 —— 竞态就发生在这里
	if stock < o.Qty {
		return ErrSoldOut
	}

	// 步骤 3: 无条件扣减, 不带 stock >= qty 条件, 于是可以扣成负数
	const updateSQL = `UPDATE t_seckill_stock SET stock = stock - ? WHERE activity_id = ? AND bucket_id = 0`
	if _, err := r.db.ExecContext(ctx, updateSQL, o.Qty, o.ActivityID); err != nil {
		return fmt.Errorf("扣减库存失败: %w", err)
	}

	const insertSQL = `INSERT INTO t_order
		(order_no, request_id, activity_id, user_id, qty, amount_fen, status, expire_at, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`
	if _, err := r.db.ExecContext(ctx, insertSQL,
		o.OrderNo, o.RequestID, o.ActivityID, o.UserID, o.Qty,
		o.AmountFen, o.Status, o.ExpireAt, o.CreatedAt,
	); err != nil {
		if isDuplicateKey(err, "uk_request") {
			return ErrDuplicateRequest
		}
		if isDuplicateKey(err, "uk_activity_user") {
			return ErrUserLimitExceeded
		}
		return fmt.Errorf("插入订单失败: %w", err)
	}
	return nil
}

// CloseResult 是一次关单尝试的结果。
type CloseResult struct {
	// Closed 为 true 说明**本次调用**把订单从未支付改成了已关闭。
	//
	// 这个字段是整个超时关单里最重要的一个信号: 只有它为 true 的那一方
	// 才有资格回补库存。多个关单通道(延迟消息 + 兜底扫描)可能同时处理
	// 同一个订单, 谁抢到这个 true 谁回补, 重复回补就是超卖。
	Closed bool
	// PrevStatus 是关单前订单的状态
	PrevStatus string
	// Order 关单前的订单快照
	Order *Order
}

// CloseOrder 超时关单: 把未支付且已过期的订单置为已关闭, 并在同一事务内回补 DB 库存。
//
// 完整流程:
//  1. 开启事务
//  2. 查订单快照, 拿到活动 id 与数量
//  3. 条件更新订单状态, 条件里同时限定 status = 'UNPAID' 与 expire_at <= NOW()
//  4. 受影响行数为 0 则不是本次关的单, 回滚并把真实状态回给调用方判断
//  5. 受影响行数为 1 则回补库存并提交
//
// 两个刻意的设计选择:
//   - 条件里带 `expire_at <= NOW()`。少了这一句, 一条投递早了的延迟消息就会把
//     还没到期的订单提前关掉, 用户正在付款却被关单。
//   - 关单与回补库存必须在**同一个事务**里。分成两步的话, 关单成功而回补失败时
//     订单已经是关闭态, 后续任何重试都拿不到 Closed = true, 那份库存就永久蒸发了。
func (r *OrderRepo) CloseOrder(ctx context.Context, orderNo string) (res *CloseResult, err error) {
	if orderNo == "" {
		return nil, errors.New("订单号不能为空")
	}

	// 步骤 1: 开启事务
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("开启事务失败: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()

	// 步骤 2: 查订单快照
	const selectSQL = `SELECT order_no, request_id, activity_id, user_id, qty, amount_fen, status, expire_at, created_at
	                   FROM t_order WHERE order_no = ?`
	var o Order
	err = tx.QueryRowContext(ctx, selectSQL, orderNo).Scan(
		&o.OrderNo, &o.RequestID, &o.ActivityID, &o.UserID, &o.Qty,
		&o.AmountFen, &o.Status, &o.ExpireAt, &o.CreatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrOrderNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("查询待关单订单失败: %w", err)
	}

	// 步骤 3: 条件关单。expire_at 的判断放在 SQL 里而不是应用层,
	// 否则并发下仍可能把刚刚支付成功的订单关掉
	const closeSQL = `UPDATE t_order
		SET status = ?, closed_at = NOW()
		WHERE order_no = ? AND status = ? AND expire_at <= NOW()`
	upd, err := tx.ExecContext(ctx, closeSQL, OrderStatusClosed, orderNo, OrderStatusUnpaid)
	if err != nil {
		return nil, fmt.Errorf("关单失败: %w", err)
	}
	affected, err := upd.RowsAffected()
	if err != nil {
		return nil, fmt.Errorf("读取受影响行数失败: %w", err)
	}

	// 步骤 4: 不是本次关的单
	if affected == 0 {
		return &CloseResult{Closed: false, PrevStatus: o.Status, Order: &o}, nil
	}

	// 步骤 5: 回补库存并提交
	const refundSQL = `UPDATE t_seckill_stock
		SET stock = stock + ?
		WHERE activity_id = ? AND bucket_id = 0`
	if _, err = tx.ExecContext(ctx, refundSQL, o.Qty, o.ActivityID); err != nil {
		return nil, fmt.Errorf("回补 DB 库存失败: %w", err)
	}
	if err = tx.Commit(); err != nil {
		return nil, fmt.Errorf("提交关单事务失败: %w", err)
	}
	committed = true

	return &CloseResult{Closed: true, PrevStatus: OrderStatusUnpaid, Order: &o}, nil
}

// GetOrder 按订单号查询订单。
func (r *OrderRepo) GetOrder(ctx context.Context, orderNo string) (*Order, error) {
	const q = `SELECT order_no, request_id, activity_id, user_id, qty, amount_fen, status, expire_at, created_at
	           FROM t_order WHERE order_no = ?`

	var o Order
	err := r.db.QueryRowContext(ctx, q, orderNo).Scan(
		&o.OrderNo, &o.RequestID, &o.ActivityID, &o.UserID, &o.Qty,
		&o.AmountFen, &o.Status, &o.ExpireAt, &o.CreatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrOrderNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("按订单号查询订单失败: %w", err)
	}
	return &o, nil
}

// GetOrderByRequestID 按请求号查询订单, 用于幂等命中时返回首次生成的订单。
func (r *OrderRepo) GetOrderByRequestID(ctx context.Context, requestID string) (*Order, error) {
	const q = `SELECT order_no, request_id, activity_id, user_id, qty, amount_fen, status, expire_at, created_at
	           FROM t_order WHERE request_id = ?`

	var o Order
	err := r.db.QueryRowContext(ctx, q, requestID).Scan(
		&o.OrderNo, &o.RequestID, &o.ActivityID, &o.UserID, &o.Qty,
		&o.AmountFen, &o.Status, &o.ExpireAt, &o.CreatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrOrderNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("按请求号查询订单失败: %w", err)
	}
	return &o, nil
}

// ExpiredOrderRef 是扫表命中的一条超时未支付订单, 只带推进游标所需的最小字段。
//
// 刻意不返回完整订单: 关单时 CloseOrder 会在事务里重新查一次快照,
// 这里多带的字段在那一刻就已经过期了, 拿来用反而危险。
type ExpiredOrderRef struct {
	OrderNo  string
	ExpireAt time.Time
}

// ListExpiredUnpaid 按 (expire_at, order_no) 顺序翻页查出超时未支付的订单。
//
// after 是上一页的最后一条, 零值表示从头开始。用游标而不是 OFFSET 有两个原因:
//  1. OFFSET 在深翻页时要扫过并丢弃前面所有行, 代价随页数线性上涨
//  2. 关单会把行移出 UNPAID, 用 OFFSET 会导致后续页整体前移而漏扫
//
// 游标必须带 order_no 做次级排序键。秒杀里成千上万个订单会落在同一秒,
// 而 expire_at 只有秒级精度, 只按 expire_at 翻页会在这一批上原地打转。
//
// 索引 idx_expire(status, expire_at, order_no) 正好覆盖 WHERE、ORDER BY 与
// 回表字段, 不会产生 filesort。activity_id 是索引外的过滤条件, 需要回表 ——
// 多活动系统应改用 (activity_id, status, expire_at, order_no)。
func (r *OrderRepo) ListExpiredUnpaid(
	ctx context.Context, activityID int64, before time.Time,
	after ExpiredOrderRef, limit int,
) ([]ExpiredOrderRef, error) {
	if limit <= 0 {
		return nil, fmt.Errorf("批量大小必须大于 0, 当前 %d", limit)
	}

	const q = `SELECT order_no, expire_at FROM t_order
	           WHERE activity_id = ? AND status = ? AND expire_at <= ?
	             AND (expire_at > ? OR (expire_at = ? AND order_no > ?))
	           ORDER BY expire_at, order_no
	           LIMIT ?`

	rows, err := r.db.QueryContext(ctx, q,
		activityID, OrderStatusUnpaid, before,
		after.ExpireAt, after.ExpireAt, after.OrderNo,
		limit,
	)
	if err != nil {
		return nil, fmt.Errorf("扫描超时未支付订单失败: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var refs []ExpiredOrderRef
	for rows.Next() {
		var ref ExpiredOrderRef
		if err := rows.Scan(&ref.OrderNo, &ref.ExpireAt); err != nil {
			return nil, fmt.Errorf("读取超时订单失败: %w", err)
		}
		refs = append(refs, ref)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("遍历超时订单失败: %w", err)
	}
	return refs, nil
}

// GetStats 汇总活动的对账数据: 总库存、DB 剩余库存、订单数、已售数量。
func (r *OrderRepo) GetStats(ctx context.Context, activityID int64) (*Stats, error) {
	st := &Stats{ActivityID: activityID}

	const q = `SELECT a.total, s.stock,
	                  (SELECT COUNT(*)             FROM t_order o WHERE o.activity_id = a.id),
	                  (SELECT COALESCE(SUM(o.qty), 0) FROM t_order o WHERE o.activity_id = a.id)
	           FROM t_seckill_activity a
	           JOIN t_seckill_stock s ON s.activity_id = a.id AND s.bucket_id = 0
	           WHERE a.id = ?`

	err := r.db.QueryRowContext(ctx, q, activityID).
		Scan(&st.Total, &st.DBRemain, &st.OrderCount, &st.SoldQty)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("活动 %d 不存在", activityID)
	}
	if err != nil {
		return nil, fmt.Errorf("查询对账数据失败: %w", err)
	}
	return st, nil
}

// Reset 把活动恢复到初始状态, 仅供 demo 反复压测使用, 生产环境不应存在此方法。
func (r *OrderRepo) Reset(ctx context.Context, activityID int64) error {
	if _, err := r.db.ExecContext(ctx, `DELETE FROM t_order WHERE activity_id = ?`, activityID); err != nil {
		return fmt.Errorf("清理订单失败: %w", err)
	}
	const resetStock = `UPDATE t_seckill_stock s
	                    JOIN t_seckill_activity a ON a.id = s.activity_id
	                    SET s.stock = a.total
	                    WHERE s.activity_id = ? AND s.bucket_id = 0`
	if _, err := r.db.ExecContext(ctx, resetStock, activityID); err != nil {
		return fmt.Errorf("重置库存失败: %w", err)
	}
	return nil
}

// validate 校验订单必填字段。
func (o *Order) validate() error {
	if o.OrderNo == "" {
		return errors.New("订单号不能为空")
	}
	if o.RequestID == "" {
		return errors.New("请求号不能为空")
	}
	if o.ActivityID <= 0 {
		return fmt.Errorf("活动 id 非法: %d", o.ActivityID)
	}
	if o.UserID <= 0 {
		return fmt.Errorf("用户 id 非法: %d", o.UserID)
	}
	if o.Qty <= 0 {
		return fmt.Errorf("购买数量必须大于 0, 当前 %d", o.Qty)
	}
	return nil
}

// isDuplicateKey 判断是否为指定唯一索引的冲突错误。
//
// MySQL 的 1062 错误信息里会带上冲突的索引名, 形如:
//
//	Duplicate entry 'req-1' for key 't_order.uk_request'
//
// 通过索引名区分冲突来源, 才能判断这是「重复请求」还是「超过限购」。
func isDuplicateKey(err error, keyName string) bool {
	var mysqlErr *mysql.MySQLError
	if !errors.As(err, &mysqlErr) || mysqlErr.Number != mysqlErrDuplicateEntry {
		return false
	}
	return strings.Contains(mysqlErr.Message, keyName)
}
