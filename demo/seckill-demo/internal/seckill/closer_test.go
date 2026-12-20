// Package seckill 超时关单测试
//
// ==================== 测试说明 ====================
// 本文件验证超时关单链路。这条链路的核心不变式只有一条:
// **同一个订单的库存只能被回补一次**。
//
// 之所以容易写错, 是因为关单有两条并发通道(MQ 延迟消息 + ZSET 兜底扫描),
// 它们随时可能同时处理同一个订单。回补两次就是超卖, 一次都不回补就是少卖,
// 而「已支付的订单被关掉」比这两者更严重 —— 用户付了钱却没有货。
//
// 测试用 sqlmock 模拟 MySQL、miniredis 模拟 Redis, 不需要 RocketMQ 与
// docker-compose 就能覆盖全部分支。
//
// 测试覆盖内容：
// 1. 到期未支付订单被关单, 且 Redis 与队列都被正确清理
// 2. 已支付订单不会被关单, 更不会回补库存
// 3. 两条通道并发关同一单时, 库存只回补一次
// 4. 已被关闭的订单会补做一次幂等回补(防上一次中途宕机)
// 5. 未到期的订单不关单, 并按真实到期时间重排
// 6. 关单失败时任务保留在队列里等待重试
// 7. 兜底扫描能捞出到期任务并完成关单
// 8. 租约期内同一任务不会被重复取出
// 9. 关单消费者: 未到期时续投、失败时重投、耗尽后丢弃、非法消息丢弃
// 10. 登记关单任务时 MQ 失败仍有 ZSET 兜底; 两条都失败会被计数告警
// 11. 构造参数校验
//
// 运行测试：go test ./internal/seckill/... -run "Closer|Scanner|CloseWorker|Closing" -v
// ==================================================
package seckill

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"

	"seckill-demo/internal/store"
)

// 测试统一使用的订单标识。
const (
	testOrderNo   = "SK-CLOSE-1"
	testRequestID = "req-close-1"
	testUserID    = int64(1001)
)

// delayedMessage 记录一条被投递的延迟消息。
type delayedMessage struct {
	key   string
	body  []byte
	delay time.Duration
}

// fakeClosePublisher 模拟关单延迟消息的投递, 可指定失败。
type fakeClosePublisher struct {
	err  error
	sent []delayedMessage
}

// PublishDelay 记录投递内容, 或按需返回错误。
func (p *fakeClosePublisher) PublishDelay(_ context.Context, key string, body []byte, delay time.Duration) (string, error) {
	if p.err != nil {
		return "", p.err
	}
	p.sent = append(p.sent, delayedMessage{key: key, body: body, delay: delay})
	return "msg-close-1", nil
}

// closerFixture 聚合一次关单测试所需的组件。
type closerFixture struct {
	svc    *Service
	closer *Closer
	queue  *store.ClosingQueue
	stock  *store.RedisStock
	repo   *store.OrderRepo
	db     *sql.DB
	mock   sqlmock.Sqlmock
	pub    *fakeClosePublisher
	mr     *miniredis.Miniredis
	cli    *redis.Client
}

// newCloserFixture 组装一套可测的关单链路。
func newCloserFixture(t *testing.T) *closerFixture {
	t.Helper()

	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("创建 sqlmock 失败: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	mr := miniredis.RunT(t)
	cli := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = cli.Close() })

	stock, err := store.NewRedisStock(cli)
	if err != nil {
		t.Fatalf("创建 RedisStock 失败: %v", err)
	}
	queue, err := store.NewClosingQueue(cli)
	if err != nil {
		t.Fatalf("创建 ClosingQueue 失败: %v", err)
	}
	repo, err := store.NewOrderRepo(db)
	if err != nil {
		t.Fatalf("创建 OrderRepo 失败: %v", err)
	}

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	svc, err := NewService(stock, repo, Options{
		SoldOutFlagTTL: time.Second,
		PayExpire:      time.Minute,
	}, logger)
	if err != nil {
		t.Fatalf("创建 Service 失败: %v", err)
	}

	pub := &fakeClosePublisher{}
	if err := svc.EnableClosing(queue, pub); err != nil {
		t.Fatalf("开启关单能力失败: %v", err)
	}

	closer, err := NewCloser(svc, queue, logger)
	if err != nil {
		t.Fatalf("创建 Closer 失败: %v", err)
	}

	return &closerFixture{
		svc: svc, closer: closer, queue: queue,
		stock: stock, repo: repo, db: db, mock: mock,
		pub: pub, mr: mr, cli: cli,
	}
}

// preheatAndDeduct 预热库存并预扣一件, 模拟「订单已占用一份库存」的状态。
//
// 关单要回补的正是这一份预扣, 所以必须先真实地扣一次, 否则回补无从验证。
func (f *closerFixture) preheatAndDeduct(t *testing.T, total int64) {
	t.Helper()
	ctx := context.Background()

	if err := f.stock.Preheat(ctx, testActivity.ID, total); err != nil {
		t.Fatalf("预热库存失败: %v", err)
	}
	if _, err := f.stock.Deduct(ctx, testActivity.ID, testUserID, 1,
		testActivity.LimitPerUser, testRequestID); err != nil {
		t.Fatalf("预扣库存失败: %v", err)
	}
}

// remain 返回 Redis 中当前剩余库存。
func (f *closerFixture) remain(t *testing.T) int64 {
	t.Helper()
	n, err := f.stock.Remain(context.Background(), testActivity.ID)
	if err != nil {
		t.Fatalf("查询剩余库存失败: %v", err)
	}
	return n
}

// queueSize 返回待关单队列长度。
func (f *closerFixture) queueSize(t *testing.T) int64 {
	t.Helper()
	n, err := f.queue.Size(context.Background(), testActivity.ID)
	if err != nil {
		t.Fatalf("查询队列长度失败: %v", err)
	}
	return n
}

// expectCloseOrder 编排一次 CloseOrder 的 SQL 交互。
//
// status 是订单在库中的当前状态, affected 是条件更新的受影响行数:
// affected = 1 表示本次调用抢到了关单权, 会继续回补 DB 库存并提交;
// affected = 0 表示订单已是终态或尚未到期, 事务回滚。
func (f *closerFixture) expectCloseOrder(status string, expireAt time.Time, affected int64) {
	f.mock.ExpectBegin()
	rows := sqlmock.NewRows([]string{
		"order_no", "request_id", "activity_id", "user_id", "qty",
		"amount_fen", "status", "expire_at", "created_at",
	}).AddRow(testOrderNo, testRequestID, testActivity.ID, testUserID, 1,
		testActivity.PriceFen, status, expireAt, time.Now())
	f.mock.ExpectQuery("SELECT order_no").WithArgs(testOrderNo).WillReturnRows(rows)
	f.mock.ExpectExec("UPDATE t_order").WillReturnResult(sqlmock.NewResult(0, affected))

	if affected > 0 {
		f.mock.ExpectExec("UPDATE t_seckill_stock").WillReturnResult(sqlmock.NewResult(0, 1))
		f.mock.ExpectCommit()
		return
	}
	f.mock.ExpectRollback()
}

// TestCloserClosesExpiredOrder 测试到期未支付订单被关单
//
// 【功能点】验证关单主路径: 改状态、回补 DB 库存、回补 Redis 预扣、清掉队列任务
// 【测试流程】
// 1. 预热 10 件并预扣 1 件, 登记关单任务
// 2. 编排 SQL: 订单为未支付, 条件更新命中 1 行
// 3. 执行关单, 断言结论为 CLOSED
// 4. 断言 Redis 库存已回补
// 5. 断言任务已从队列移除
func TestCloserClosesExpiredOrder(t *testing.T) {
	f := newCloserFixture(t)
	ctx := context.Background()
	expireAt := time.Now().Add(-time.Minute)

	// 步骤 1
	f.preheatAndDeduct(t, 10)
	if err := f.queue.Add(ctx, testActivity.ID, testOrderNo, expireAt); err != nil {
		t.Fatalf("登记关单任务失败: %v", err)
	}

	// 步骤 2
	f.expectCloseOrder(store.OrderStatusUnpaid, expireAt, 1)

	// 步骤 3
	outcome, err := f.closer.Settle(ctx, testActivity.ID, testOrderNo)
	if err != nil {
		t.Fatalf("关单失败: %v", err)
	}
	if outcome != OutcomeClosed {
		t.Fatalf("期望 CLOSED, 实际 %s", outcome)
	}

	// 步骤 4
	if got := f.remain(t); got != 10 {
		t.Fatalf("关单后必须回补 Redis 库存, 期望 10, 实际 %d", got)
	}

	// 步骤 5
	if got := f.queueSize(t); got != 0 {
		t.Fatalf("终态任务应当被移除, 期望 0, 实际 %d", got)
	}
	if err := f.mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("SQL 期望未满足: %v", err)
	}
}

// TestCloserNeverClosesPaidOrder 测试已支付订单不会被关单
//
// 【功能点】验证最严重的一类错误不会发生: 已支付订单被关掉并回补库存。
// 真发生了就是用户付了钱、库存却又被放给别人, 属于资金与库存双重事故
// 【测试流程】
// 1. 预热 10 件并预扣 1 件
// 2. 编排 SQL: 订单已支付, 条件更新命中 0 行
// 3. 断言结论为 ALREADY_PAID
// 4. 断言库存**没有**被回补
func TestCloserNeverClosesPaidOrder(t *testing.T) {
	f := newCloserFixture(t)
	ctx := context.Background()

	f.preheatAndDeduct(t, 10)
	f.expectCloseOrder(store.OrderStatusPaid, time.Now().Add(-time.Minute), 0)

	outcome, _, err := f.closer.Close(ctx, testOrderNo)
	if err != nil {
		t.Fatalf("关单尝试不应报错: %v", err)
	}
	if outcome != OutcomeAlreadyPaid {
		t.Fatalf("期望 ALREADY_PAID, 实际 %s", outcome)
	}

	// 这一条是本测试的核心
	if got := f.remain(t); got != 9 {
		t.Fatalf("已支付订单绝不能回补库存, 期望 9, 实际 %d", got)
	}
	if f.closer.Counters().RedisRefund.Load() != 0 {
		t.Fatal("已支付订单不应发生任何回补")
	}
}

// TestCloserRefundsOnlyOnceUnderTwoChannels 测试两条通道并发关同一单
//
// 【功能点】验证「只有拿到 Closed = true 的一方回补库存」这条不变式。
// 这是超时关单里最关键的一个测试: 延迟消息与兜底扫描随时可能同时处理同一订单,
// 若两边都回补, 库存就凭空多出一份, 直接超卖
// 【测试流程】
// 1. 预热 10 件并预扣 1 件
// 2. 第一次关单: 条件更新命中 1 行, 回补生效
// 3. 第二次关单: 订单已是关闭态, 命中 0 行
// 4. 断言两次都不报错, 且库存总共只回补了一次
func TestCloserRefundsOnlyOnceUnderTwoChannels(t *testing.T) {
	f := newCloserFixture(t)
	ctx := context.Background()
	expireAt := time.Now().Add(-time.Minute)

	f.preheatAndDeduct(t, 10)

	// 步骤 2: 第一条通道抢到关单权
	f.expectCloseOrder(store.OrderStatusUnpaid, expireAt, 1)
	first, _, err := f.closer.Close(ctx, testOrderNo)
	if err != nil {
		t.Fatalf("首次关单失败: %v", err)
	}
	if first != OutcomeClosed {
		t.Fatalf("首次应当关单成功, 实际 %s", first)
	}

	// 步骤 3: 第二条通道来晚了
	f.expectCloseOrder(store.OrderStatusClosed, expireAt, 0)
	second, _, err := f.closer.Close(ctx, testOrderNo)
	if err != nil {
		t.Fatalf("二次关单不应报错: %v", err)
	}
	if second != OutcomeAlreadyClosed {
		t.Fatalf("二次应当返回 ALREADY_CLOSED, 实际 %s", second)
	}

	// 步骤 4: 库存只能回补一次
	if got := f.remain(t); got != 10 {
		t.Fatalf("库存只能回补一次, 期望 10, 实际 %d", got)
	}
	if got := f.closer.Counters().RedisRefund.Load(); got != 1 {
		t.Fatalf("实际生效的回补应当只有 1 次, 实际 %d", got)
	}
}

// TestCloserRetriesRedisRefundWhenAlreadyClosed 测试已关闭订单仍补做回补
//
// 【功能点】验证「DB 已关单但 Redis 还没回补」这个中间态能被修复。
// 上一次关单可能在事务提交后、回补 Redis 前宕机, 此后任何重试都拿不到
// Closed = true; 若这里不补做一次, 那份预扣就永远回补不回来了
// 【测试流程】
// 1. 预热 10 件并预扣 1 件, 但不执行首次回补(模拟上一次中途宕机)
// 2. 编排 SQL: 订单已是关闭态, 条件更新命中 0 行
// 3. 断言结论为 ALREADY_CLOSED
// 4. 断言 Redis 库存被补回来了
func TestCloserRetriesRedisRefundWhenAlreadyClosed(t *testing.T) {
	f := newCloserFixture(t)
	ctx := context.Background()

	// 步骤 1: DB 侧已关单, Redis 侧还欠一次回补
	f.preheatAndDeduct(t, 10)

	// 步骤 2
	f.expectCloseOrder(store.OrderStatusClosed, time.Now().Add(-time.Minute), 0)

	// 步骤 3
	outcome, _, err := f.closer.Close(ctx, testOrderNo)
	if err != nil {
		t.Fatalf("关单尝试不应报错: %v", err)
	}
	if outcome != OutcomeAlreadyClosed {
		t.Fatalf("期望 ALREADY_CLOSED, 实际 %s", outcome)
	}

	// 步骤 4
	if got := f.remain(t); got != 10 {
		t.Fatalf("应当补做一次回补, 期望 10, 实际 %d", got)
	}
}

// TestCloserRequeuesNotDueOrder 测试未到期订单被重排
//
// 【功能点】验证投递早了的关单请求不会误关订单, 而是按真实到期时间重排。
// 延迟消息只有 18 个固定级别, 投早是常态, 必须靠这一步兜住
// 【测试流程】
// 1. 登记一个到期时间在未来的任务
// 2. 编排 SQL: 订单仍是未支付, 但因未到期条件更新命中 0 行
// 3. 断言结论为 NOT_DUE
// 4. 断言任务仍在队列里, 且不回补库存
func TestCloserRequeuesNotDueOrder(t *testing.T) {
	f := newCloserFixture(t)
	ctx := context.Background()
	expireAt := time.Now().Add(30 * time.Minute)

	f.preheatAndDeduct(t, 10)
	if err := f.queue.Add(ctx, testActivity.ID, testOrderNo, time.Now().Add(-time.Second)); err != nil {
		t.Fatalf("登记关单任务失败: %v", err)
	}

	f.expectCloseOrder(store.OrderStatusUnpaid, expireAt, 0)

	outcome, err := f.closer.Settle(ctx, testActivity.ID, testOrderNo)
	if err != nil {
		t.Fatalf("关单尝试不应报错: %v", err)
	}
	if outcome != OutcomeNotDue {
		t.Fatalf("期望 NOT_DUE, 实际 %s", outcome)
	}
	if outcome.Terminal() {
		t.Fatal("未到期不是终态, 不能把任务移除")
	}

	// 任务必须留下, 否则这单再也不会被关
	if got := f.queueSize(t); got != 1 {
		t.Fatalf("未到期的任务应当保留, 期望 1, 实际 %d", got)
	}
	if got := f.remain(t); got != 9 {
		t.Fatalf("未到期不得回补库存, 期望 9, 实际 %d", got)
	}
}

// TestCloserKeepsTaskOnFailure 测试关单失败时任务保留
//
// 【功能点】验证关单出错时任务不会被移除。关单是回补库存的最后一环,
// 它自己丢任务会导致库存永久被占住, 所以失败时必须留在队列里等重试
// 【测试流程】
// 1. 登记一个已到期的任务
// 2. 让开启事务直接失败
// 3. 断言 Settle 返回错误
// 4. 断言任务仍在队列里
func TestCloserKeepsTaskOnFailure(t *testing.T) {
	f := newCloserFixture(t)
	ctx := context.Background()

	if err := f.queue.Add(ctx, testActivity.ID, testOrderNo, time.Now().Add(-time.Minute)); err != nil {
		t.Fatalf("登记关单任务失败: %v", err)
	}
	f.mock.ExpectBegin().WillReturnError(errors.New("connection refused"))

	if _, err := f.closer.Settle(ctx, testActivity.ID, testOrderNo); err == nil {
		t.Fatal("关单失败时应当返回错误")
	}
	if got := f.queueSize(t); got != 1 {
		t.Fatalf("失败的任务必须保留以便重试, 期望 1, 实际 %d", got)
	}
	if f.closer.Counters().Failed.Load() != 1 {
		t.Fatal("应当记录一次关单失败")
	}
}

// TestCloserHandlesMissingOrder 测试订单不存在
//
// 【功能点】验证订单不存在时视为终态并清理任务, 而不是无限重试
// 【测试流程】
// 1. 登记任务
// 2. 让订单查询返回无数据
// 3. 断言结论为 NOT_FOUND 且任务被移除
func TestCloserHandlesMissingOrder(t *testing.T) {
	f := newCloserFixture(t)
	ctx := context.Background()

	if err := f.queue.Add(ctx, testActivity.ID, testOrderNo, time.Now().Add(-time.Minute)); err != nil {
		t.Fatalf("登记关单任务失败: %v", err)
	}
	f.mock.ExpectBegin()
	f.mock.ExpectQuery("SELECT order_no").WithArgs(testOrderNo).WillReturnError(store.ErrOrderNotFound)
	f.mock.ExpectRollback()

	outcome, err := f.closer.Settle(ctx, testActivity.ID, testOrderNo)
	if err != nil {
		t.Fatalf("订单不存在不应作为错误上抛: %v", err)
	}
	if outcome != OutcomeNotFound {
		t.Fatalf("期望 NOT_FOUND, 实际 %s", outcome)
	}
	if got := f.queueSize(t); got != 0 {
		t.Fatalf("不存在的订单应当从队列移除, 期望 0, 实际 %d", got)
	}
}

// TestScannerClosesDueOrders 测试兜底扫描完成关单
//
// 【功能点】验证不依赖 MQ 的扫描通道能独立完成关单 ——
// 这条通道是整个关单链路正确性的最终保证
// 【测试流程】
// 1. 预热并预扣, 登记一个已到期任务
// 2. 编排 SQL: 条件更新命中 1 行
// 3. 触发一次扫描, 断言取出 1 条任务
// 4. 断言库存已回补且队列已清空
func TestScannerClosesDueOrders(t *testing.T) {
	f := newCloserFixture(t)
	ctx := context.Background()
	expireAt := time.Now().Add(-time.Minute)

	f.preheatAndDeduct(t, 10)
	if err := f.queue.Add(ctx, testActivity.ID, testOrderNo, expireAt); err != nil {
		t.Fatalf("登记关单任务失败: %v", err)
	}

	scanner := f.newScanner(t)
	f.expectCloseOrder(store.OrderStatusUnpaid, expireAt, 1)

	n, err := scanner.ScanOnce(ctx)
	if err != nil {
		t.Fatalf("扫描失败: %v", err)
	}
	if n != 1 {
		t.Fatalf("应当取出 1 条到期任务, 实际 %d", n)
	}
	if got := f.remain(t); got != 10 {
		t.Fatalf("扫描关单后应回补库存, 期望 10, 实际 %d", got)
	}
	if got := f.queueSize(t); got != 0 {
		t.Fatalf("队列应被清空, 实际 %d", got)
	}
}

// TestScannerSkipsFutureTasks 测试未到期任务不会被取出
//
// 【功能点】验证扫描只捞已到期的任务, 否则会把还能付款的订单提前关掉
// 【测试流程】
// 1. 登记一个到期时间在未来的任务
// 2. 触发扫描, 断言什么都没取到
func TestScannerSkipsFutureTasks(t *testing.T) {
	f := newCloserFixture(t)
	ctx := context.Background()

	if err := f.queue.Add(ctx, testActivity.ID, testOrderNo, time.Now().Add(time.Hour)); err != nil {
		t.Fatalf("登记关单任务失败: %v", err)
	}

	n, err := f.newScanner(t).ScanOnce(ctx)
	if err != nil {
		t.Fatalf("扫描失败: %v", err)
	}
	if n != 0 {
		t.Fatalf("未到期任务不应被取出, 实际取出 %d 条", n)
	}
}

// TestScannerLeasePreventsDoubleProcessing 测试租约避免重复处理
//
// 【功能点】验证取任务用的是租约而不是删除: 处理失败时任务留在队列里,
// 但租约期内不会被再次取到, 从而避免多实例并发处理同一订单白做无用功
// 【测试流程】
// 1. 登记一个已到期任务
// 2. 让关单失败, 触发第一次扫描
// 3. 断言任务仍在队列里
// 4. 立刻再扫一次, 断言取不到(租约未到期)
func TestScannerLeasePreventsDoubleProcessing(t *testing.T) {
	f := newCloserFixture(t)
	ctx := context.Background()
	scanner := f.newScanner(t)

	if err := f.queue.Add(ctx, testActivity.ID, testOrderNo, time.Now().Add(-time.Minute)); err != nil {
		t.Fatalf("登记关单任务失败: %v", err)
	}

	// 步骤 2: 关单失败, 任务保留
	f.mock.ExpectBegin().WillReturnError(errors.New("connection refused"))
	if n, err := scanner.ScanOnce(ctx); err != nil || n != 1 {
		t.Fatalf("首次扫描应当取出 1 条, 实际 n=%d err=%v", n, err)
	}
	if got := f.queueSize(t); got != 1 {
		t.Fatalf("失败任务应当保留, 期望 1, 实际 %d", got)
	}

	// 步骤 4: 租约期内取不到
	n, err := scanner.ScanOnce(ctx)
	if err != nil {
		t.Fatalf("二次扫描失败: %v", err)
	}
	if n != 0 {
		t.Fatalf("租约期内不应重复取出, 实际取出 %d 条", n)
	}
}

// TestCloseWorkerRequeuesNotDueMessage 测试关单消息未到期时续投
//
// 【功能点】验证 18 个固定延迟级别覆盖不到的时长通过续投补足。
// 支付时限超过 2 小时时, 单条延迟消息根本表达不了, 只能靠续投
// 【测试流程】
// 1. 预扣库存, 编排 SQL 让条件更新命中 0 行(未到期)
// 2. 投入一条到期时间在未来的关单消息
// 3. 断言消息被 ACK(不重投)
// 4. 断言产生了一条新的延迟消息, 且延迟接近剩余时长
func TestCloseWorkerRequeuesNotDueMessage(t *testing.T) {
	f := newCloserFixture(t)
	ctx := context.Background()
	worker := f.newCloseWorker(t, 3)
	expireAt := time.Now().Add(3 * time.Hour)

	f.preheatAndDeduct(t, 10)
	f.expectCloseOrder(store.OrderStatusUnpaid, expireAt, 0)

	body := mustMarshalClose(t, CloseMessage{
		ActivityID: testActivity.ID, OrderNo: testOrderNo, ExpireAt: expireAt.UnixMilli(),
	})
	if ack := worker.Handle(ctx, body, 0); ack != AckSuccess {
		t.Fatalf("未到期应当续投而不是重投, 实际 %v", ack)
	}

	if len(f.pub.sent) != 1 {
		t.Fatalf("应当续投 1 条延迟消息, 实际 %d", len(f.pub.sent))
	}
	if d := f.pub.sent[0].delay; d < 2*time.Hour {
		t.Fatalf("续投的延迟应接近剩余时长, 实际 %s", d)
	}
	if worker.Counters().Requeued.Load() != 1 {
		t.Fatal("应当记录一次续投")
	}
}

// TestCloseWorkerRetriesThenDrops 测试关单消息的重试与放弃
//
// 【功能点】验证失败先重投、耗尽后丢弃。丢弃在这里是安全的, 因为 ZSET
// 兜底任务从未被移除, 租约到期后扫描会接管 —— 所以这条链路不需要死信队列
// 【测试流程】
// 1. 让关单持续失败
// 2. 以未达上限的重投次数调用, 断言返回 AckRetry
// 3. 以已达上限的重投次数调用, 断言返回 AckSuccess(放弃)
// 4. 断言 ZSET 任务始终保留
func TestCloseWorkerRetriesThenDrops(t *testing.T) {
	const maxReconsume = 3
	f := newCloserFixture(t)
	ctx := context.Background()
	worker := f.newCloseWorker(t, maxReconsume)

	if err := f.queue.Add(ctx, testActivity.ID, testOrderNo, time.Now().Add(-time.Minute)); err != nil {
		t.Fatalf("登记关单任务失败: %v", err)
	}
	body := mustMarshalClose(t, CloseMessage{
		ActivityID: testActivity.ID, OrderNo: testOrderNo,
		ExpireAt: time.Now().Add(-time.Minute).UnixMilli(),
	})

	// 步骤 2
	f.mock.ExpectBegin().WillReturnError(errors.New("connection refused"))
	if ack := worker.Handle(ctx, body, 0); ack != AckRetry {
		t.Fatalf("未达上限应当重投, 实际 %v", ack)
	}

	// 步骤 3
	f.mock.ExpectBegin().WillReturnError(errors.New("connection refused"))
	if ack := worker.Handle(ctx, body, maxReconsume); ack != AckSuccess {
		t.Fatalf("耗尽后应当放弃而不是继续重投, 实际 %v", ack)
	}

	// 步骤 4: 兜底通道还在, 所以放弃是安全的
	if got := f.queueSize(t); got != 1 {
		t.Fatalf("兜底任务必须保留, 期望 1, 实际 %d", got)
	}
	if worker.Counters().Dropped.Load() != 1 {
		t.Fatal("应当记录一次放弃")
	}
}

// TestCloseWorkerDropsMalformedMessage 测试非法关单消息被丢弃
//
// 【功能点】验证格式错误的消息直接丢弃。重投无意义, 而且 ZSET 里还有同一份任务
// 【测试流程】
// 1. 投入非 JSON 字节, 断言被丢弃
// 2. 投入字段缺失的合法 JSON, 断言同样被丢弃
// 3. 断言计数器记录了两次
func TestCloseWorkerDropsMalformedMessage(t *testing.T) {
	f := newCloserFixture(t)
	ctx := context.Background()
	worker := f.newCloseWorker(t, 3)

	if ack := worker.Handle(ctx, []byte("not a json"), 0); ack != AckSuccess {
		t.Fatal("无法解析的消息应当丢弃")
	}
	if ack := worker.Handle(ctx, []byte(`{"activityId":1}`), 0); ack != AckSuccess {
		t.Fatal("字段缺失的消息应当丢弃")
	}
	if got := worker.Counters().Malformed.Load(); got != 2 {
		t.Fatalf("应当记录 2 条非法消息, 实际 %d", got)
	}
}

// TestRegisterClosingFallsBackToScanner 测试登记关单时 MQ 失败仍有兜底
//
// 【功能点】验证延迟消息投递失败不影响正确性: ZSET 任务已登记, 扫描会接管
// 【测试流程】
// 1. 让延迟消息投递失败
// 2. 登记一个订单的关单任务
// 3. 断言 ZSET 里有任务, 且未计入「登记全失败」
func TestRegisterClosingFallsBackToScanner(t *testing.T) {
	f := newCloserFixture(t)
	ctx := context.Background()
	f.pub.err = errors.New("broker 不可用")

	f.svc.registerClosing(ctx, &store.Order{
		OrderNo: testOrderNo, RequestID: testRequestID,
		ActivityID: testActivity.ID, UserID: testUserID, Qty: 1,
		ExpireAt: time.Now().Add(time.Minute),
	})

	if got := f.queueSize(t); got != 1 {
		t.Fatalf("MQ 失败时 ZSET 必须兜住, 期望 1, 实际 %d", got)
	}
	if got := f.svc.Counters().CloseUnregistered.Load(); got != 0 {
		t.Fatalf("只有两条通道都失败才算未登记, 实际 %d", got)
	}
	if got := f.svc.Counters().CloseRegistered.Load(); got != 1 {
		t.Fatalf("应当记录一次登记成功, 实际 %d", got)
	}
}

// TestRegisterClosingCountsTotalFailure 测试两条通道都失败会被计数
//
// 【功能点】验证两条通道都登记失败时会被单独计数。这个指标大于 0 意味着
// 有订单永远不会被关单, 库存被永久占住, 必须靠 DB 扫表兜底修复
// 【测试流程】
// 1. 让 Redis 与 MQ 同时不可用
// 2. 登记关单任务
// 3. 断言计入了「登记全失败」
func TestRegisterClosingCountsTotalFailure(t *testing.T) {
	f := newCloserFixture(t)
	ctx := context.Background()

	f.pub.err = errors.New("broker 不可用")
	f.mr.SetError("redis 不可用")

	f.svc.registerClosing(ctx, &store.Order{
		OrderNo: testOrderNo, RequestID: testRequestID,
		ActivityID: testActivity.ID, UserID: testUserID, Qty: 1,
		ExpireAt: time.Now().Add(time.Minute),
	})

	if got := f.svc.Counters().CloseUnregistered.Load(); got != 1 {
		t.Fatalf("两条通道都失败应当计数告警, 实际 %d", got)
	}
}

// TestClosingComponentValidation 测试关单组件的构造校验
//
// 【功能点】验证缺少依赖或参数非法时构造失败, 而不是运行期才暴露
// 【测试流程】
// 1. Closer 缺少服务或队列应报错
// 2. CloseWorker 缺少执行器或重投次数为负应报错
// 3. Scanner 的租约不长于扫描间隔应报错(否则任务会被重复取出)
func TestClosingComponentValidation(t *testing.T) {
	f := newCloserFixture(t)

	// 步骤 1
	if _, err := NewCloser(nil, f.queue, nil); err == nil {
		t.Fatal("缺少服务应当报错")
	}
	if _, err := NewCloser(f.svc, nil, nil); err == nil {
		t.Fatal("缺少队列应当报错")
	}

	// 步骤 2
	if _, err := NewCloseWorker(nil, f.pub, 3, nil); err == nil {
		t.Fatal("缺少执行器应当报错")
	}
	if _, err := NewCloseWorker(f.closer, f.pub, -1, nil); err == nil {
		t.Fatal("负数重投次数应当报错")
	}

	// 步骤 3
	bad := ScannerConfig{ActivityID: 1, Interval: time.Second, Batch: 10, Lease: time.Second}
	if _, err := NewScanner(f.closer, f.queue, bad, nil); err == nil {
		t.Fatal("租约不长于扫描间隔应当报错")
	}
}

// newScanner 构造一个便于测试的扫描器: 间隔极短, 租约足够长。
func (f *closerFixture) newScanner(t *testing.T) *Scanner {
	t.Helper()
	s, err := NewScanner(f.closer, f.queue, ScannerConfig{
		ActivityID: testActivity.ID,
		Interval:   10 * time.Millisecond,
		Batch:      10,
		Lease:      time.Minute,
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("创建 Scanner 失败: %v", err)
	}
	return s
}

// newCloseWorker 构造关单消息消费者。
func (f *closerFixture) newCloseWorker(t *testing.T, maxReconsume int32) *CloseWorker {
	t.Helper()
	w, err := NewCloseWorker(f.closer, f.pub, maxReconsume,
		slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("创建 CloseWorker 失败: %v", err)
	}
	return w
}

// mustMarshalClose 序列化关单消息, 失败即终止测试。
func mustMarshalClose(t *testing.T, msg CloseMessage) []byte {
	t.Helper()
	body, err := json.Marshal(msg)
	if err != nil {
		t.Fatalf("序列化关单消息失败: %v", err)
	}
	return body
}
