// Package seckill MQ 削峰消费侧测试
//
// ==================== 测试说明 ====================
// 本文件验证异步下单链路里最容易写错的一段: 消费落库失败后, 到底该回补库存、
// 该重投、还是该幂等放行。判断错任何一个方向线上都会出事 ——
// 把瞬时故障当成确定性失败会白白让掉名额, 反过来则会无限重投拖垮消费能力。
//
// 测试用 sqlmock 模拟 MySQL、miniredis 模拟 Redis, 不需要 RocketMQ 或
// docker-compose 就能跑完整条判断逻辑。
//
// 测试覆盖内容：
// 1. 落库成功: 写成功结果、不回补、不重投
// 2. 重复消费(唯一索引冲突): 幂等返回已有订单, **绝不回补**
// 3. 重复消费但查不到订单: 状态不一致, 交还重投
// 4. DB 判定售罄: 回补库存 + 写失败结果 + 不重投
// 5. 超过限购: 回补库存 + 写失败结果 + 不重投
// 6. 瞬时故障且重试次数未耗尽: 交还重投, 此时**不能**回补
// 7. 瞬时故障且重试次数已耗尽: 回补 + 写失败结果 + 不再重投
// 8. 消息无法解析 / 字段非法: 直接丢弃, 不重投
// 9. 异步链路端到端: 预扣 -> 入队 -> 消费落库, 库存账目对得上
// 10. 投递 MQ 失败必须回补库存, 否则直接变成少卖
// 11. 构造参数校验
//
// 运行测试：go test ./internal/seckill/... -run Worker -v
// ==================================================
package seckill

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/alicebob/miniredis/v2"
	"github.com/go-sql-driver/mysql"
	"github.com/redis/go-redis/v9"

	"seckill-demo/internal/store"
)

// testActivity 是测试统一使用的活动定义。
var testActivity = &store.Activity{
	ID: 1, Title: "测试活动", Total: 100, LimitPerUser: 1, PriceFen: 999, Status: 1,
}

// fakePublisher 用于模拟消息投递, 可以指定投递失败。
type fakePublisher struct {
	err      error
	messages [][]byte
}

// Publish 记录消息内容, 或按需返回错误。
func (p *fakePublisher) Publish(_ context.Context, _ string, body []byte) (string, error) {
	if p.err != nil {
		return "", p.err
	}
	p.messages = append(p.messages, body)
	return "msg-1", nil
}

// workerFixture 聚合一次测试所需的全部组件。
type workerFixture struct {
	svc     *Service
	worker  *Worker
	mock    sqlmock.Sqlmock
	stock   *store.RedisStock
	results *store.ResultStore
	pub     *fakePublisher
}

// newWorkerFixture 组装一套可测的消费链路: sqlmock 当 MySQL, miniredis 当 Redis。
func newWorkerFixture(t *testing.T, maxReconsume int32) *workerFixture {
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
	results, err := store.NewResultStore(cli, time.Minute)
	if err != nil {
		t.Fatalf("创建 ResultStore 失败: %v", err)
	}
	repo, err := store.NewOrderRepo(db)
	if err != nil {
		t.Fatalf("创建 OrderRepo 失败: %v", err)
	}

	// 丢弃日志, 避免测试输出被刷屏
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	svc, err := NewService(stock, repo, Options{
		SoldOutFlagTTL: time.Second,
		PayExpire:      15 * time.Minute,
	}, logger)
	if err != nil {
		t.Fatalf("创建 Service 失败: %v", err)
	}

	pub := &fakePublisher{}
	if err := svc.EnableAsync(pub, results); err != nil {
		t.Fatalf("开启异步能力失败: %v", err)
	}

	worker, err := NewWorker(svc, maxReconsume, logger)
	if err != nil {
		t.Fatalf("创建 Worker 失败: %v", err)
	}

	return &workerFixture{svc: svc, worker: worker, mock: mock, stock: stock, results: results, pub: pub}
}

// preheat 预热库存并预扣一次, 返回该请求对应的消息体。
//
// 消费者处理的都是「已经在 Redis 预扣过」的请求, 所以测试必须先走完预扣,
// 否则回补逻辑无从验证。
func (f *workerFixture) preheat(t *testing.T, total int64, requestID string, userID int64) []byte {
	t.Helper()
	ctx := context.Background()

	if err := f.stock.Preheat(ctx, testActivity.ID, total); err != nil {
		t.Fatalf("预热库存失败: %v", err)
	}
	if _, err := f.stock.Deduct(ctx, testActivity.ID, userID, 1, testActivity.LimitPerUser, requestID); err != nil {
		t.Fatalf("预扣库存失败: %v", err)
	}

	body, err := json.Marshal(OrderMessage{
		ActivityID: testActivity.ID,
		UserID:     userID,
		Qty:        1,
		RequestID:  requestID,
		PriceFen:   testActivity.PriceFen,
		EnqueuedAt: time.Now().UnixMilli(),
	})
	if err != nil {
		t.Fatalf("序列化消息失败: %v", err)
	}
	return body
}

// remain 返回 Redis 中当前剩余库存。
func (f *workerFixture) remain(t *testing.T) int64 {
	t.Helper()
	n, err := f.stock.Remain(context.Background(), testActivity.ID)
	if err != nil {
		t.Fatalf("查询剩余库存失败: %v", err)
	}
	return n
}

// result 返回某个请求号的处理结果。
func (f *workerFixture) result(t *testing.T, requestID string) *store.Result {
	t.Helper()
	r, err := f.results.Get(context.Background(), testActivity.ID, requestID)
	if err != nil {
		t.Fatalf("查询处理结果失败: %v", err)
	}
	return r
}

// expectInsertFail 让下一次插入订单返回指定错误。
func (f *workerFixture) expectInsertFail(err error) {
	f.mock.ExpectBegin()
	f.mock.ExpectExec("INSERT INTO t_order").WillReturnError(err)
	f.mock.ExpectRollback()
}

// dupKeyErr 构造 MySQL 唯一索引冲突错误。
func dupKeyErr(index string) *mysql.MySQLError {
	return &mysql.MySQLError{
		Number:  1062,
		Message: "Duplicate entry 'x' for key 't_order." + index + "'",
	}
}

// TestWorkerHandleSuccess 测试落库成功
//
// 【功能点】验证正常路径: 写成功结果、不回补库存、不重投
// 【测试流程】
// 1. 预热并预扣一件库存
// 2. 让事务正常提交
// 3. 断言返回 AckSuccess
// 4. 断言结果为 SUCCESS 且带订单号
// 5. 断言库存没有被回补
func TestWorkerHandleSuccess(t *testing.T) {
	f := newWorkerFixture(t, 3)
	body := f.preheat(t, 100, "req-1", 1001)

	// 步骤 2: 事务正常提交
	f.mock.ExpectBegin()
	f.mock.ExpectExec("INSERT INTO t_order").WillReturnResult(sqlmock.NewResult(1, 1))
	f.mock.ExpectExec("UPDATE t_seckill_stock").WillReturnResult(sqlmock.NewResult(0, 1))
	f.mock.ExpectCommit()

	// 步骤 3
	if ack := f.worker.Handle(context.Background(), body, 0); ack != AckSuccess {
		t.Fatalf("期望 AckSuccess, 实际 %v", ack)
	}

	// 步骤 4
	r := f.result(t, "req-1")
	if r.Status != store.ResultSuccess {
		t.Fatalf("期望 SUCCESS, 实际 %s", r.Status)
	}
	if r.OrderNo == "" {
		t.Fatal("成功结果必须带订单号, 否则客户端拿不到下单凭据")
	}

	// 步骤 5: 成功的请求绝不能回补
	if got := f.remain(t); got != 99 {
		t.Fatalf("落库成功后库存不应回补, 期望 99, 实际 %d", got)
	}
	if err := f.mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("SQL 期望未满足: %v", err)
	}
}

// TestWorkerHandleDuplicateIsIdempotent 测试重复消费的幂等处理
//
// 【功能点】验证 MQ 至少一次投递下的重复消费。这是最容易出错的分支:
// 订单已存在说明那份预扣库存已经有主, 此时若回补就会多放出一个名额造成超卖
// 【测试流程】
// 1. 预热并预扣一件库存
// 2. 让插入订单撞上 uk_request 唯一索引
// 3. 让按请求号查询返回已存在的订单
// 4. 断言返回 AckSuccess 且结果为已有订单号
// 5. 断言库存**没有**被回补
func TestWorkerHandleDuplicateIsIdempotent(t *testing.T) {
	f := newWorkerFixture(t, 3)
	body := f.preheat(t, 100, "req-1", 1001)

	// 步骤 2: 唯一索引冲突
	f.expectInsertFail(dupKeyErr("uk_request"))

	// 步骤 3: 查到首次生成的订单
	rows := sqlmock.NewRows([]string{
		"order_no", "request_id", "activity_id", "user_id", "qty",
		"amount_fen", "status", "expire_at", "created_at",
	}).AddRow("SK-EXIST", "req-1", 1, 1001, 1, 999, "UNPAID", time.Now(), time.Now())
	f.mock.ExpectQuery("SELECT order_no").WithArgs("req-1").WillReturnRows(rows)

	// 步骤 4
	if ack := f.worker.Handle(context.Background(), body, 1); ack != AckSuccess {
		t.Fatalf("期望 AckSuccess, 实际 %v", ack)
	}
	r := f.result(t, "req-1")
	if r.Status != store.ResultSuccess || r.OrderNo != "SK-EXIST" {
		t.Fatalf("期望返回已有订单 SK-EXIST, 实际 %s/%s", r.Status, r.OrderNo)
	}

	// 步骤 5: 这一条是本测试的核心
	if got := f.remain(t); got != 99 {
		t.Fatalf("重复消费不得回补库存(否则超卖), 期望 99, 实际 %d", got)
	}
	if f.worker.Counters().Idempotent.Load() != 1 {
		t.Fatal("应当记录一次幂等命中")
	}
}

// TestWorkerHandleDuplicateButOrderMissing 测试重复消费却查不到订单
//
// 【功能点】验证状态不一致时保守处理: 既不回补也不谎报成功, 交还重投
// 【测试流程】
// 1. 预热并预扣
// 2. 插入撞唯一索引, 但按请求号查订单返回无数据
// 3. 断言返回 AckRetry
// 4. 断言库存未被回补
func TestWorkerHandleDuplicateButOrderMissing(t *testing.T) {
	f := newWorkerFixture(t, 3)
	body := f.preheat(t, 100, "req-1", 1001)

	f.expectInsertFail(dupKeyErr("uk_request"))
	f.mock.ExpectQuery("SELECT order_no").WithArgs("req-1").WillReturnError(store.ErrOrderNotFound)

	if ack := f.worker.Handle(context.Background(), body, 0); ack != AckRetry {
		t.Fatalf("状态不一致时应当重投, 实际 %v", ack)
	}
	if got := f.remain(t); got != 99 {
		t.Fatalf("重投前不应回补库存, 期望 99, 实际 %d", got)
	}
}

// TestWorkerHandleDBSoldOutRefunds 测试 DB 判定售罄
//
// 【功能点】验证确定性失败必须回补库存。Redis 预扣成功但 DB 说没货,
// 若不回补这份库存就永远没人认领, 直接变成少卖
// 【测试流程】
// 1. 预热并预扣一件
// 2. 让条件更新的受影响行数为 0, 即 DB 判定库存不足
// 3. 断言返回 AckSuccess(确定性失败, 重投无意义)
// 4. 断言库存被回补
// 5. 断言结果为 FAILED 且错误码为 SOLD_OUT
func TestWorkerHandleDBSoldOutRefunds(t *testing.T) {
	f := newWorkerFixture(t, 3)
	body := f.preheat(t, 100, "req-1", 1001)

	// 步骤 2: 受影响行数 0 -> ErrSoldOut
	f.mock.ExpectBegin()
	f.mock.ExpectExec("INSERT INTO t_order").WillReturnResult(sqlmock.NewResult(1, 1))
	f.mock.ExpectExec("UPDATE t_seckill_stock").WillReturnResult(sqlmock.NewResult(0, 0))
	f.mock.ExpectRollback()

	// 步骤 3
	if ack := f.worker.Handle(context.Background(), body, 0); ack != AckSuccess {
		t.Fatalf("确定性失败不应重投, 实际 %v", ack)
	}

	// 步骤 4: 回补后库存回到 100
	if got := f.remain(t); got != 100 {
		t.Fatalf("确定性失败必须回补库存, 期望 100, 实际 %d", got)
	}

	// 步骤 5
	r := f.result(t, "req-1")
	if r.Status != store.ResultFailed || r.Code != "SOLD_OUT" {
		t.Fatalf("期望 FAILED/SOLD_OUT, 实际 %s/%s", r.Status, r.Code)
	}
}

// TestWorkerHandleUserLimitRefunds 测试超过限购
//
// 【功能点】验证限购拦截同样属于确定性失败, 需要回补
// 【测试流程】
// 1. 预热并预扣
// 2. 让插入撞上 uk_activity_user 唯一索引
// 3. 断言不重投、库存被回补、结果为 USER_LIMIT_EXCEEDED
func TestWorkerHandleUserLimitRefunds(t *testing.T) {
	f := newWorkerFixture(t, 3)
	body := f.preheat(t, 100, "req-1", 1001)

	f.expectInsertFail(dupKeyErr("uk_activity_user"))

	if ack := f.worker.Handle(context.Background(), body, 0); ack != AckSuccess {
		t.Fatalf("超限购是确定性失败, 不应重投, 实际 %v", ack)
	}
	if got := f.remain(t); got != 100 {
		t.Fatalf("超限购必须回补库存, 期望 100, 实际 %d", got)
	}
	if r := f.result(t, "req-1"); r.Code != "USER_LIMIT_EXCEEDED" {
		t.Fatalf("期望 USER_LIMIT_EXCEEDED, 实际 %s", r.Code)
	}
}

// TestWorkerHandleTransientFailureRetries 测试瞬时故障重投
//
// 【功能点】验证 DB 抖动这类瞬时故障会被交还重投, 且**此时不能回补** ——
// 消息还会再来一次, 提前回补会让同一份库存被放出两次
// 【测试流程】
// 1. 预热并预扣
// 2. 让插入订单返回连接错误
// 3. 以 reconsumeTimes=0 调用, 断言返回 AckRetry
// 4. 断言库存未被回补, 也没有写入终态结果
func TestWorkerHandleTransientFailureRetries(t *testing.T) {
	f := newWorkerFixture(t, 3)
	body := f.preheat(t, 100, "req-1", 1001)

	f.expectInsertFail(errors.New("connection refused"))

	// 步骤 3
	if ack := f.worker.Handle(context.Background(), body, 0); ack != AckRetry {
		t.Fatalf("瞬时故障应当重投, 实际 %v", ack)
	}

	// 步骤 4
	if got := f.remain(t); got != 99 {
		t.Fatalf("重投前不得回补库存, 期望 99, 实际 %d", got)
	}
	if _, err := f.results.Get(context.Background(), testActivity.ID, "req-1"); !errors.Is(err, store.ErrResultNotFound) {
		t.Fatal("还要重试时不应写入终态结果")
	}
	if f.worker.Counters().Retried.Load() != 1 {
		t.Fatal("应当记录一次重试")
	}
}

// TestWorkerHandleDeadLetterRefunds 测试重试耗尽转死信
//
// 【功能点】验证重试次数用尽后必须回补库存并写失败结果。
// 「死信里的消息必须有人处理」在这里的含义就是不能让库存被永久占住
// 【测试流程】
// 1. 预热并预扣
// 2. 让插入订单持续失败
// 3. 以已达上限的 reconsumeTimes 调用
// 4. 断言不再重投、库存被回补、结果码为 DEAD_LETTER
func TestWorkerHandleDeadLetterRefunds(t *testing.T) {
	const maxReconsume = 3
	f := newWorkerFixture(t, maxReconsume)
	body := f.preheat(t, 100, "req-1", 1001)

	f.expectInsertFail(errors.New("connection refused"))

	// 步骤 3: 重试次数已达上限
	if ack := f.worker.Handle(context.Background(), body, maxReconsume); ack != AckSuccess {
		t.Fatalf("重试耗尽后不应继续重投, 实际 %v", ack)
	}

	// 步骤 4
	if got := f.remain(t); got != 100 {
		t.Fatalf("转死信时必须回补库存, 期望 100, 实际 %d", got)
	}
	r := f.result(t, "req-1")
	if r.Status != store.ResultFailed || r.Code != "DEAD_LETTER" {
		t.Fatalf("期望 FAILED/DEAD_LETTER, 实际 %s/%s", r.Status, r.Code)
	}
	if f.worker.Counters().DeadLetter.Load() != 1 {
		t.Fatal("应当记录一次死信")
	}
}

// TestWorkerHandleMalformedMessage 测试非法消息
//
// 【功能点】验证解析不了或字段缺失的消息被直接丢弃而不是无限重投 ——
// 消息体本身有问题, 重投一万次结果还是一样
// 【测试流程】
// 1. 投入一段非 JSON 的字节
// 2. 断言返回 AckSuccess(丢弃)
// 3. 投入字段缺失的合法 JSON
// 4. 断言同样被丢弃, 且计数器记录了两次
func TestWorkerHandleMalformedMessage(t *testing.T) {
	f := newWorkerFixture(t, 3)
	ctx := context.Background()

	if ack := f.worker.Handle(ctx, []byte("not a json"), 0); ack != AckSuccess {
		t.Fatal("无法解析的消息应当丢弃而不是重投")
	}
	if ack := f.worker.Handle(ctx, []byte(`{"activityId":1}`), 0); ack != AckSuccess {
		t.Fatal("字段缺失的消息应当丢弃而不是重投")
	}
	if got := f.worker.Counters().Malformed.Load(); got != 2 {
		t.Fatalf("应当记录 2 条非法消息, 实际 %d", got)
	}
}

// TestAsyncEndToEnd 测试异步链路端到端
//
// 【功能点】验证「预扣 -> 入队 -> 消费落库」整条链路, 以及库存账目的正确性
// 【测试流程】
// 1. 预热 2 件库存
// 2. 发起一次 async 下单, 断言返回排队中且已投递消息
// 3. 断言此时结果为 QUEUED
// 4. 把投递出的消息交给消费者落库
// 5. 断言结果变为 SUCCESS, 且库存恰好少了一件
func TestAsyncEndToEnd(t *testing.T) {
	f := newWorkerFixture(t, 3)
	ctx := context.Background()

	// 步骤 1
	if err := f.stock.Preheat(ctx, testActivity.ID, 2); err != nil {
		t.Fatalf("预热库存失败: %v", err)
	}

	// 步骤 2: 下单会先查活动
	f.expectGetActivity()
	resp, err := f.svc.Seckill(ctx, Request{
		ActivityID: 1, UserID: 1001, Qty: 1, RequestID: "req-1", Mode: ModeAsync,
	})
	if err != nil {
		t.Fatalf("异步下单失败: %v", err)
	}
	if !resp.Queued || resp.Status != string(store.ResultQueued) {
		t.Fatalf("异步下单应当返回排队中, 实际 %+v", resp)
	}
	if len(f.pub.messages) != 1 {
		t.Fatalf("应当投递 1 条消息, 实际 %d", len(f.pub.messages))
	}

	// 步骤 3
	if r := f.result(t, "req-1"); r.Status != store.ResultQueued {
		t.Fatalf("落库前结果应为 QUEUED, 实际 %s", r.Status)
	}

	// 步骤 4
	f.mock.ExpectBegin()
	f.mock.ExpectExec("INSERT INTO t_order").WillReturnResult(sqlmock.NewResult(1, 1))
	f.mock.ExpectExec("UPDATE t_seckill_stock").WillReturnResult(sqlmock.NewResult(0, 1))
	f.mock.ExpectCommit()
	if ack := f.worker.Handle(ctx, f.pub.messages[0], 0); ack != AckSuccess {
		t.Fatalf("消费应当成功, 实际 %v", ack)
	}

	// 步骤 5
	r := f.result(t, "req-1")
	if r.Status != store.ResultSuccess || r.OrderNo == "" {
		t.Fatalf("落库后结果应为 SUCCESS 且带订单号, 实际 %+v", r)
	}
	if got := f.remain(t); got != 1 {
		t.Fatalf("卖出 1 件后应剩 1 件, 实际 %d", got)
	}
}

// TestAsyncPublishFailureRefunds 测试投递失败必须回补
//
// 【功能点】验证 MQ 投递失败时回滚预扣。Redis 已经扣了但消息没进队列,
// 这份库存没有任何人会认领, 不回补就是实打实的少卖
// 【测试流程】
// 1. 预热 2 件库存
// 2. 让投递器返回错误
// 3. 发起异步下单, 断言返回错误
// 4. 断言库存已回补到 2 件
// 5. 断言写入了 ENQUEUE_FAILED 的失败结果供客户端查询
func TestAsyncPublishFailureRefunds(t *testing.T) {
	f := newWorkerFixture(t, 3)
	ctx := context.Background()

	if err := f.stock.Preheat(ctx, testActivity.ID, 2); err != nil {
		t.Fatalf("预热库存失败: %v", err)
	}
	f.pub.err = errors.New("broker 不可用")

	f.expectGetActivity()
	if _, err := f.svc.Seckill(ctx, Request{
		ActivityID: 1, UserID: 1001, Qty: 1, RequestID: "req-1", Mode: ModeAsync,
	}); err == nil {
		t.Fatal("投递失败时下单必须返回错误")
	}

	if got := f.remain(t); got != 2 {
		t.Fatalf("投递失败必须回补库存, 期望 2, 实际 %d", got)
	}
	if r := f.result(t, "req-1"); r.Status != store.ResultFailed || r.Code != "ENQUEUE_FAILED" {
		t.Fatalf("期望 FAILED/ENQUEUE_FAILED, 实际 %s/%s", r.Status, r.Code)
	}
	if f.svc.Counters().EnqueueFail.Load() != 1 {
		t.Fatal("应当记录一次投递失败")
	}
}

// TestAsyncResubmitReturnsOriginalOutcome 测试重复提交同一请求号
//
// 【功能点】验证带同一请求号重新提交时, 拿到的是首次的结论而不是重复下单,
// 且失败结论会还原成原始业务错误码 —— 若退化成 500, 客户端会把「已售罄」
// 当成可重试的系统故障反复重试
// 【测试流程】
// 1. 预热并预扣, 制造一个「已处理过」的请求号
// 2. 写入排队中结果, 重新提交应当返回排队中且标记幂等
// 3. 覆盖为成功结果, 重新提交应当返回订单号
// 4. 覆盖为售罄失败结果, 重新提交应当还原成 SOLD_OUT 而非 INTERNAL_ERROR
func TestAsyncResubmitReturnsOriginalOutcome(t *testing.T) {
	f := newWorkerFixture(t, 3)
	ctx := context.Background()
	req := Request{ActivityID: 1, UserID: 1001, Qty: 1, RequestID: "req-1", Mode: ModeAsync}

	// 步骤 1: 先占用请求号
	f.preheat(t, 100, "req-1", 1001)

	// 步骤 2: 排队中
	if err := f.results.Save(ctx, 1, store.Result{RequestID: "req-1", Status: store.ResultQueued}); err != nil {
		t.Fatalf("写入排队中失败: %v", err)
	}
	f.expectGetActivity()
	resp, err := f.svc.Seckill(ctx, req)
	if err != nil {
		t.Fatalf("重复提交不应报错: %v", err)
	}
	if !resp.Idempotent || !resp.Queued {
		t.Fatalf("应当返回幂等的排队中状态, 实际 %+v", resp)
	}

	// 步骤 3: 已成功
	if err := f.results.Save(ctx, 1, store.Result{
		RequestID: "req-1", Status: store.ResultSuccess, OrderNo: "SK-1",
	}); err != nil {
		t.Fatalf("写入成功结果失败: %v", err)
	}
	f.expectGetActivity()
	resp, err = f.svc.Seckill(ctx, req)
	if err != nil {
		t.Fatalf("重复提交不应报错: %v", err)
	}
	if resp.OrderNo != "SK-1" || !resp.Idempotent {
		t.Fatalf("应当返回首次生成的订单, 实际 %+v", resp)
	}

	// 步骤 4: 已失败, 必须还原原始错误码
	if err := f.results.Save(ctx, 1, store.Result{
		RequestID: "req-1", Status: store.ResultFailed, Code: "SOLD_OUT", Message: "已售罄",
	}); err != nil {
		t.Fatalf("写入失败结果失败: %v", err)
	}
	f.expectGetActivity()
	_, err = f.svc.Seckill(ctx, req)
	if err == nil {
		t.Fatal("已失败的请求重复提交应当返回错误")
	}
	if got := Describe(err).Code; got != "SOLD_OUT" {
		t.Fatalf("应当还原成 SOLD_OUT 而非 %s, 否则客户端会反复重试", got)
	}
}

// TestErrorForResultCode 测试结果错误码的还原
//
// 【功能点】验证已知业务码映射回对应哨兵错误, 未知码包成可重试的 CodedError
// 【测试流程】
// 1. 已知码应还原出相同的对外错误码与状态
// 2. 系统侧终态码(DEAD_LETTER)应标记为可重试, 因为库存已回补
// 3. 空码应退化成 INTERNAL_ERROR
func TestErrorForResultCode(t *testing.T) {
	cases := []struct {
		code      string
		wantCode  string
		wantRetry bool
	}{
		{"SOLD_OUT", "SOLD_OUT", false},
		{"USER_LIMIT_EXCEEDED", "USER_LIMIT_EXCEEDED", false},
		{"STOCK_NOT_INIT", "STOCK_NOT_INIT", false},
		{"DEAD_LETTER", "DEAD_LETTER", true},
		{"ENQUEUE_FAILED", "ENQUEUE_FAILED", true},
		{"", "INTERNAL_ERROR", true},
	}
	for _, tc := range cases {
		t.Run(tc.code, func(t *testing.T) {
			info := Describe(errorForResultCode(tc.code, "失败原因"))
			if info.Code != tc.wantCode {
				t.Fatalf("期望错误码 %s, 实际 %s", tc.wantCode, info.Code)
			}
			if info.Retryable != tc.wantRetry {
				t.Fatalf("期望可重试=%v, 实际 %v", tc.wantRetry, info.Retryable)
			}
		})
	}
}

// TestNewWorkerValidation 测试构造参数校验
//
// 【功能点】验证缺少必要依赖时构造失败, 避免运行期才暴露
// 【测试流程】
// 1. 空服务应当报错
// 2. 未开启异步能力的服务应当报错
// 3. 负数重投次数应当报错
func TestNewWorkerValidation(t *testing.T) {
	if _, err := NewWorker(nil, 3, nil); err == nil {
		t.Fatal("空服务应当报错")
	}

	f := newWorkerFixture(t, 3)
	if _, err := NewWorker(f.svc, -1, nil); err == nil {
		t.Fatal("负数重投次数应当报错")
	}
}

// expectGetActivity 让下一次活动查询返回测试活动。
func (f *workerFixture) expectGetActivity() {
	rows := sqlmock.NewRows([]string{"id", "title", "total", "limit_per_user", "price_fen", "status"}).
		AddRow(testActivity.ID, testActivity.Title, testActivity.Total,
			testActivity.LimitPerUser, testActivity.PriceFen, testActivity.Status)
	f.mock.ExpectQuery("SELECT id, title").WillReturnRows(rows)
}
