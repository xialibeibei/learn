package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// 支付流水状态。
const (
	// PaymentStatusSuccess 正常入账的支付
	PaymentStatusSuccess = "SUCCESS"
	// PaymentStatusAbnormal 异常单: 钱收到了但订单已经关闭。
	//
	// 这类记录**不能**被静默丢弃, 也不能靠改订单状态糊过去 ——
	// 库存已经回补给别人了, 唯一正确的处置是退款或补货, 由人工或退款流程接管。
	PaymentStatusAbnormal = "ABNORMAL"
)

// ErrAmountMismatch 渠道金额与订单应付金额不符。
//
// 这是攻击的典型特征, 也可能是渠道配置错误。无论哪种, 都必须拒绝入账并告警,
// 绝不能「按渠道金额记账」把订单标记成已付。
var ErrAmountMismatch = errors.New("支付金额与订单金额不符")

// ErrTradeConflict 同一订单出现了两笔不同的渠道交易。
//
// 说明用户被重复扣款了(比如渠道侧重复下单)。订单已经是已支付, 不需要再改状态,
// 但多收的那笔钱必须退回去, 所以要单独区分出来告警。
var ErrTradeConflict = errors.New("同一订单存在多笔渠道交易")

// Payment 是一笔支付流水。
type Payment struct {
	OrderNo        string
	Channel        string
	ChannelTradeNo string
	AmountFen      int64
	Status         string
	PaidAt         time.Time
	NotifyCount    int
	Remark         string
}

// SettleInput 是一次入账请求。
type SettleInput struct {
	OrderNo        string
	Channel        string
	ChannelTradeNo string
	AmountFen      int64
	PaidAt         time.Time
}

// SettleResult 是一次入账的结果。
type SettleResult struct {
	// Applied 为 true 说明**本次调用**把订单从未支付推进到了已支付。
	//
	// 与关单的 CloseResult.Closed 是同一个思路: 只有拿到这个 true 的一方
	// 才该去触发后续动作(发货、通知、积分), 否则渠道重推几次就发几次货。
	Applied bool
	// PrevStatus 是入账前订单的状态
	PrevStatus string
	// Abnormal 为 true 说明订单已关闭却收到了支付成功, 需要退款或补货
	Abnormal bool
	// Order 是入账前的订单快照
	Order *Order
}

// PaymentRepo 负责支付流水的持久化与订单状态推进。
type PaymentRepo struct {
	db *sql.DB
}

// NewPaymentRepo 创建支付仓储。
func NewPaymentRepo(db *sql.DB) (*PaymentRepo, error) {
	if db == nil {
		return nil, errors.New("数据库连接不能为空")
	}
	return &PaymentRepo{db: db}, nil
}

// Settle 把一笔渠道支付入账, 并按状态机推进订单。
//
// 完整流程:
//  1. 开启事务, 用 SELECT ... FOR UPDATE 锁住订单行
//  2. 校验金额, 不符直接拒绝
//  3. 按订单当前状态分流:
//     UNPAID  记流水 + 推进为已支付
//     PAID    重复回调, 只累加通知次数; 交易号不同则是重复扣款
//     CLOSED  异常单, 记 ABNORMAL 流水但**不改订单状态**
//  4. 提交
//
// 这里用悲观锁而不是条件更新, 是因为分流逻辑需要先读到状态才能决定怎么写,
// 而支付回调的 QPS 比下单低好几个数量级, 完全付得起这个锁的代价。
// 下单路径就不能这么写 —— 那里是热点行, 悲观锁会直接把吞吐打死。
func (r *PaymentRepo) Settle(ctx context.Context, in SettleInput) (res *SettleResult, err error) {
	if err := in.validate(); err != nil {
		return nil, err
	}

	// 步骤 1: 开启事务并锁行
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("开启支付事务失败: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()

	const selectSQL = `SELECT order_no, request_id, activity_id, user_id, qty, amount_fen, status, expire_at, created_at
	                   FROM t_order WHERE order_no = ? FOR UPDATE`
	var o Order
	err = tx.QueryRowContext(ctx, selectSQL, in.OrderNo).Scan(
		&o.OrderNo, &o.RequestID, &o.ActivityID, &o.UserID, &o.Qty,
		&o.AmountFen, &o.Status, &o.ExpireAt, &o.CreatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrOrderNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("查询待入账订单失败: %w", err)
	}

	// 步骤 2: 金额校验
	if in.AmountFen != o.AmountFen {
		return nil, fmt.Errorf("%w: 渠道 %d 分, 订单应付 %d 分",
			ErrAmountMismatch, in.AmountFen, o.AmountFen)
	}

	// 步骤 3: 按状态分流
	switch o.Status {
	case OrderStatusUnpaid:
		res, err = r.applyPayment(ctx, tx, in, &o)
	case OrderStatusPaid:
		res, err = r.handleDuplicateNotify(ctx, tx, in, &o)
	default:
		res, err = r.recordAbnormal(ctx, tx, in, &o)
	}
	if err != nil {
		return nil, err
	}

	// 步骤 4: 提交
	if err = tx.Commit(); err != nil {
		return nil, fmt.Errorf("提交支付事务失败: %w", err)
	}
	committed = true
	return res, nil
}

// applyPayment 正常入账: 记流水并把订单推进为已支付。
func (r *PaymentRepo) applyPayment(ctx context.Context, tx *sql.Tx, in SettleInput, o *Order) (*SettleResult, error) {
	if err := CheckTransition(o.OrderNo, o.Status, OrderStatusPaid); err != nil {
		return nil, err
	}

	if err := insertPayment(ctx, tx, in, PaymentStatusSuccess, ""); err != nil {
		return nil, err
	}

	// 条件里仍然带 status = 'UNPAID'。行锁已经拿到了, 按理说不会有并发,
	// 但多这一句的代价是零, 换来的是「即便锁被绕过也不会写坏状态」
	const updSQL = `UPDATE t_order SET status = ?, paid_at = ?
	                WHERE order_no = ? AND status = ?`
	updRes, err := tx.ExecContext(ctx, updSQL, OrderStatusPaid, in.PaidAt, in.OrderNo, OrderStatusUnpaid)
	if err != nil {
		return nil, fmt.Errorf("推进订单为已支付失败: %w", err)
	}
	affected, err := updRes.RowsAffected()
	if err != nil {
		return nil, fmt.Errorf("读取受影响行数失败: %w", err)
	}
	if affected == 0 {
		// 行锁在手还更新不到, 说明状态被别的路径改了, 保守起见回滚
		return nil, fmt.Errorf("订单 %s 状态已变更, 本次入账放弃", in.OrderNo)
	}

	return &SettleResult{Applied: true, PrevStatus: OrderStatusUnpaid, Order: o}, nil
}

// handleDuplicateNotify 处理重复回调。
//
// 渠道会重推回调直到收到成功响应, 所以重复是常态而不是异常, **必须当成功返回**。
// 若这里报错, 渠道会一直重推, 最后进入渠道侧的告警队列。
func (r *PaymentRepo) handleDuplicateNotify(ctx context.Context, tx *sql.Tx, in SettleInput, o *Order) (*SettleResult, error) {
	const q = `SELECT channel_trade_no FROM t_payment WHERE order_no = ? FOR UPDATE`
	var existTradeNo string
	err := tx.QueryRowContext(ctx, q, in.OrderNo).Scan(&existTradeNo)
	if errors.Is(err, sql.ErrNoRows) {
		// 订单已支付却没有流水, 说明是别的路径改的状态(比如 demo 的 /pay 接口)。
		// 补记一条流水, 让对账能对上
		if err := insertPayment(ctx, tx, in, PaymentStatusSuccess, "补记: 订单已支付但缺流水"); err != nil {
			return nil, err
		}
		return &SettleResult{Applied: false, PrevStatus: OrderStatusPaid, Order: o}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("查询已有支付流水失败: %w", err)
	}

	// 同一笔交易重推: 累加通知次数即可
	if existTradeNo == in.ChannelTradeNo {
		const bump = `UPDATE t_payment SET notify_count = notify_count + 1 WHERE order_no = ?`
		if _, err := tx.ExecContext(ctx, bump, in.OrderNo); err != nil {
			return nil, fmt.Errorf("累加回调次数失败: %w", err)
		}
		return &SettleResult{Applied: false, PrevStatus: OrderStatusPaid, Order: o}, nil
	}

	// 交易号不同: 同一订单被扣了两次钱, 多收的必须退回去
	return nil, fmt.Errorf("%w: 订单 %s 已有交易 %s, 又收到 %s",
		ErrTradeConflict, in.OrderNo, existTradeNo, in.ChannelTradeNo)
}

// recordAbnormal 记录异常单: 订单已关闭却收到了支付成功。
//
// 这是秒杀里最难受的一种情况, 成因通常是「关单时渠道查不通, 或者根本没查」:
// 订单被关掉、库存回补给了别人, 而用户那边钱确实付了。
//
// 处置原则是**绝不改订单状态**。状态机里 CLOSED 是终态, 强行改成 PAID
// 会让同一份库存对应两张有效订单, 把库存问题变成发货问题。
// 正确做法是记下异常单, 由退款流程退钱, 或者由客服协调补货。
func (r *PaymentRepo) recordAbnormal(ctx context.Context, tx *sql.Tx, in SettleInput, o *Order) (*SettleResult, error) {
	remark := fmt.Sprintf("订单状态为 %s 时收到支付成功, 需退款或补货", o.Status)
	if err := insertPayment(ctx, tx, in, PaymentStatusAbnormal, remark); err != nil {
		return nil, err
	}
	return &SettleResult{Applied: false, PrevStatus: o.Status, Abnormal: true, Order: o}, nil
}

// insertPayment 写入一条支付流水, 已存在时视为幂等命中。
func insertPayment(ctx context.Context, tx *sql.Tx, in SettleInput, status, remark string) error {
	const q = `INSERT INTO t_payment
	           (order_no, channel, channel_trade_no, amount_fen, status, paid_at, notify_count, remark)
	           VALUES (?, ?, ?, ?, ?, ?, 1, ?)`

	var remarkArg any
	if remark != "" {
		remarkArg = remark
	}

	_, err := tx.ExecContext(ctx, q,
		in.OrderNo, in.Channel, in.ChannelTradeNo, in.AmountFen, status, in.PaidAt, remarkArg)
	if err == nil {
		return nil
	}
	// 唯一索引冲突说明这笔已经记过账了, 属于幂等命中而非失败
	if isDuplicateKey(err, "uk_order_no") || isDuplicateKey(err, "uk_channel_trade") {
		return nil
	}
	return fmt.Errorf("写入支付流水失败: %w", err)
}

// GetPayment 按订单号查询支付流水。
func (r *PaymentRepo) GetPayment(ctx context.Context, orderNo string) (*Payment, error) {
	const q = `SELECT order_no, channel, channel_trade_no, amount_fen, status, paid_at, notify_count,
	                  COALESCE(remark, '')
	           FROM t_payment WHERE order_no = ?`

	var p Payment
	err := r.db.QueryRowContext(ctx, q, orderNo).Scan(
		&p.OrderNo, &p.Channel, &p.ChannelTradeNo, &p.AmountFen,
		&p.Status, &p.PaidAt, &p.NotifyCount, &p.Remark,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrPaymentNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("查询支付流水失败: %w", err)
	}
	return &p, nil
}

// ErrPaymentNotFound 支付流水不存在。
var ErrPaymentNotFound = errors.New("支付流水不存在")

// validate 校验入账参数。
func (in *SettleInput) validate() error {
	if in.OrderNo == "" {
		return errors.New("订单号不能为空")
	}
	if in.Channel == "" {
		return errors.New("支付渠道不能为空")
	}
	if in.ChannelTradeNo == "" {
		return errors.New("渠道交易号不能为空")
	}
	if in.AmountFen <= 0 {
		return fmt.Errorf("支付金额必须大于 0, 当前 %d", in.AmountFen)
	}
	if in.PaidAt.IsZero() {
		return errors.New("支付时间不能为空")
	}
	return nil
}
