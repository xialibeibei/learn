// Package seckill 支付链路测试
//
// ==================== 测试说明 ====================
// 本文件验证支付回调、主动查单补偿, 以及关单前的渠道对账。
//
// 这条链路真正的难点不在于「收到回调把订单改成已付」, 而在于处理各种
// 「本地状态与渠道事实不一致」的局面。最贵的一种是:
//
//	用户付了钱 -> 回调丢了 -> 本地仍是未支付 -> 超时关单回补库存 -> 库存卖给别人
//	-> 钱收了、货没了, 只能退款赔笑脸
//
// 防住它的办法是关单前必须查渠道, 并且**先让渠道关闭交易, 再动本地状态**。
// 查不通时宁可不关单 —— 少卖几件远比资损加客诉便宜。
//
// 测试用 sqlmock 模拟 MySQL、miniredis 同时模拟 Redis 与支付渠道。
//
// 测试覆盖内容：
// 1. 验签失败的回调被拒绝并计数
// 2. 时间戳过旧的回调被当重放拒绝
// 3. 合法回调完成入账并摘掉关单任务
// 4. 非支付成功的回调被忽略
// 5. 主动查单补回丢失的回调
// 6. 关单前查到已支付时补记并拒绝关单
// 7. 关单前未支付时先请求渠道关闭交易, 关闭后用户无法再付款
// 8. 渠道查不通时暂缓关单, 库存不回补、任务不丢
// 9. 端到端: 丢失回调的订单在关单前被救回, 库存不回补
// 10. 关单消费者遇到渠道未确认时交回 MQ 重投
// 11. 支付服务构造参数校验
//
// 运行测试：go test ./internal/seckill/... -run "Notify|Payment|Channel" -v
// ==================================================
package seckill

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"

	"seckill-demo/internal/payment"
	"seckill-demo/internal/store"
)

// payTestSecret 是测试用验签密钥。
const payTestSecret = "seckill-test-secret-0123456789"

// paymentFixture 在关单夹具之上再装配一套支付链路。
//
// 复用 closerFixture 是刻意的: 支付与关单共享同一个 MySQL 与 Redis,
// 只有放在一起才能验证「关单前对账」这类跨模块的行为。
type paymentFixture struct {
	*closerFixture
	pay     *PaymentService
	gateway *payment.MockGateway
	signer  *payment.Signer
}

// newPaymentFixture 组装一套可测的支付链路。
func newPaymentFixture(t *testing.T) *paymentFixture {
	t.Helper()

	base := newCloserFixture(t)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	payments, err := store.NewPaymentRepo(base.db)
	if err != nil {
		t.Fatalf("创建 PaymentRepo 失败: %v", err)
	}
	signer, err := payment.NewSigner(payTestSecret)
	if err != nil {
		t.Fatalf("创建签名器失败: %v", err)
	}
	gateway, err := payment.NewMockGateway(base.cli, time.Hour)
	if err != nil {
		t.Fatalf("创建模拟渠道失败: %v", err)
	}

	paySvc, err := NewPaymentService(PaymentServiceConfig{
		Payments: payments,
		Orders:   base.repo,
		Gateway:  gateway,
		Signer:   signer,
		Queue:    base.queue,
		MaxSkew:  5 * time.Minute,
		Logger:   logger,
	})
	if err != nil {
		t.Fatalf("创建 PaymentService 失败: %v", err)
	}

	return &paymentFixture{
		closerFixture: base,
		pay:           paySvc,
		gateway:       gateway,
		signer:        signer,
	}
}

// notify 构造一条已签名的支付成功回调。
func (f *paymentFixture) notify(tradeNo string, amountFen int64) *payment.Notify {
	n := &payment.Notify{
		OrderNo:        testOrderNo,
		ChannelTradeNo: tradeNo,
		AmountFen:      amountFen,
		Status:         string(payment.ChannelSuccess),
		TimestampMilli: time.Now().UnixMilli(),
	}
	n.Sign = f.signer.Sign(n)
	return n
}

// expectSettleApplied 编排一次「未支付 -> 已支付」的入账 SQL 交互。
func (f *paymentFixture) expectSettleApplied() {
	f.mock.ExpectBegin()
	f.expectOrderRow(store.OrderStatusUnpaid)
	f.mock.ExpectExec("INSERT INTO t_payment").WillReturnResult(sqlmock.NewResult(1, 1))
	f.mock.ExpectExec("UPDATE t_order").WillReturnResult(sqlmock.NewResult(0, 1))
	f.mock.ExpectCommit()
}

// expectOrderRow 编排一次订单查询, 返回指定状态的订单行。
func (f *paymentFixture) expectOrderRow(status string) {
	rows := sqlmock.NewRows([]string{
		"order_no", "request_id", "activity_id", "user_id", "qty",
		"amount_fen", "status", "expire_at", "created_at",
	}).AddRow(testOrderNo, testRequestID, testActivity.ID, testUserID, int64(1),
		testActivity.PriceFen, status, time.Now().Add(-time.Minute), time.Now())
	f.mock.ExpectQuery("SELECT order_no").WithArgs(testOrderNo).WillReturnRows(rows)
}

// TestHandleNotifyRejectsBadSign 测试验签失败的回调被拒绝
//
// 【功能点】验证未通过验签的回调不会触及数据库
// 【测试流程】
// 1. 构造回调后篡改金额, 使签名失效
// 2. 处理回调
// 3. 断言返回 ErrInvalidSign 且计数器记录
func TestHandleNotifyRejectsBadSign(t *testing.T) {
	f := newPaymentFixture(t)

	// 步骤 1
	n := f.notify("MOCK-1", testActivity.PriceFen)
	n.AmountFen = 1

	// 步骤 2: 这里没有编排任何 SQL, 一旦实现里先查库再验签就会失败
	_, err := f.pay.HandleNotify(context.Background(), n)

	// 步骤 3
	if !errors.Is(err, payment.ErrInvalidSign) {
		t.Fatalf("期望验签失败, 实际 %v", err)
	}
	if got := f.pay.Counters().SignFailed.Load(); got != 1 {
		t.Fatalf("验签失败计数期望 1, 实际 %d", got)
	}
}

// TestHandleNotifyRejectsStaleTimestamp 测试过旧回调被当重放拒绝
//
// 【功能点】验证光有验签挡不住重放, 必须再加一层新鲜度校验 ——
// 攻击者原样重发一个合法回调, 签名当然是对的
// 【测试流程】
// 1. 构造一条一小时前的回调并正确签名
// 2. 处理回调
// 3. 断言被拒绝且计入 Stale
func TestHandleNotifyRejectsStaleTimestamp(t *testing.T) {
	f := newPaymentFixture(t)

	// 步骤 1
	n := f.notify("MOCK-1", testActivity.PriceFen)
	n.TimestampMilli = time.Now().Add(-time.Hour).UnixMilli()
	n.Sign = f.signer.Sign(n)

	// 步骤 2
	_, err := f.pay.HandleNotify(context.Background(), n)

	// 步骤 3
	if err == nil {
		t.Fatal("过旧的回调必须被拒绝")
	}
	if got := f.pay.Counters().Stale.Load(); got != 1 {
		t.Fatalf("重放计数期望 1, 实际 %d", got)
	}
}

// TestHandleNotifyAppliesPayment 测试合法回调完成入账
//
// 【功能点】验证入账成功后关单任务被摘掉, 避免兜底扫描做无用功
// 【测试流程】
// 1. 登记一条关单任务
// 2. 编排入账 SQL
// 3. 处理回调, 断言结论为 APPLIED
// 4. 断言关单任务已被移除
func TestHandleNotifyAppliesPayment(t *testing.T) {
	f := newPaymentFixture(t)
	ctx := context.Background()

	// 步骤 1
	if err := f.queue.Add(ctx, testActivity.ID, testOrderNo, time.Now().Add(-time.Minute)); err != nil {
		t.Fatalf("登记关单任务失败: %v", err)
	}

	// 步骤 2
	f.expectSettleApplied()

	// 步骤 3
	outcome, err := f.pay.HandleNotify(ctx, f.notify("MOCK-1", testActivity.PriceFen))
	if err != nil {
		t.Fatalf("处理回调失败: %v", err)
	}
	if outcome != NotifyApplied {
		t.Fatalf("期望 APPLIED, 实际 %s", outcome)
	}

	// 步骤 4
	if got := f.queueSize(t); got != 0 {
		t.Fatalf("支付成功后关单任务应被摘掉, 实际剩余 %d", got)
	}
}

// TestHandleNotifyIgnoresNonSuccess 测试非支付成功的回调被忽略
//
// 【功能点】验证只有支付成功才会触发入账
// 【测试流程】
// 1. 构造一条状态为 CLOSED 的回调
// 2. 处理回调
// 3. 断言结论为 IGNORED 且未产生任何 SQL
func TestHandleNotifyIgnoresNonSuccess(t *testing.T) {
	f := newPaymentFixture(t)

	// 步骤 1
	n := f.notify("MOCK-1", testActivity.PriceFen)
	n.Status = string(payment.ChannelClosed)
	n.Sign = f.signer.Sign(n)

	// 步骤 2
	outcome, err := f.pay.HandleNotify(context.Background(), n)

	// 步骤 3
	if err != nil {
		t.Fatalf("非成功回调不应报错, 实际 %v", err)
	}
	if outcome != NotifyIgnored {
		t.Fatalf("期望 IGNORED, 实际 %s", outcome)
	}
}

// TestQueryAndSettleRecoversLostNotify 测试主动查单补回丢失的回调
//
// 【功能点】验证回调之外的第二条通道能独立把支付补回来
// 【测试流程】
// 1. 只在渠道侧收款, 不推回调
// 2. 主动查单
// 3. 断言完成入账且计入 QueryApplied
func TestQueryAndSettleRecoversLostNotify(t *testing.T) {
	f := newPaymentFixture(t)
	ctx := context.Background()

	// 步骤 1
	if _, err := f.gateway.Pay(ctx, testOrderNo, testActivity.PriceFen); err != nil {
		t.Fatalf("模拟渠道收款失败: %v", err)
	}

	// 步骤 2
	f.expectSettleApplied()
	outcome, err := f.pay.QueryAndSettle(ctx, testOrderNo)
	if err != nil {
		t.Fatalf("主动查单失败: %v", err)
	}

	// 步骤 3
	if outcome != NotifyApplied {
		t.Fatalf("期望 APPLIED, 实际 %s", outcome)
	}
	if got := f.pay.Counters().QueryApplied.Load(); got != 1 {
		t.Fatalf("查单补偿计数期望 1, 实际 %d", got)
	}
}

// TestCheckBeforeCloseDetectsPaid 测试关单前查到已支付
//
// 【功能点】验证对账发现渠道已收款时会补记本地状态并拒绝关单
// 【测试流程】
// 1. 只在渠道侧收款
// 2. 执行关单前对账
// 3. 断言结论为 PAID
func TestCheckBeforeCloseDetectsPaid(t *testing.T) {
	f := newPaymentFixture(t)
	ctx := context.Background()

	// 步骤 1
	if _, err := f.gateway.Pay(ctx, testOrderNo, testActivity.PriceFen); err != nil {
		t.Fatalf("模拟渠道收款失败: %v", err)
	}

	// 步骤 2
	f.expectSettleApplied()
	decision, err := f.pay.CheckBeforeClose(ctx, testOrderNo)
	if err != nil {
		t.Fatalf("关单前对账失败: %v", err)
	}

	// 步骤 3
	if decision != DecisionPaid {
		t.Fatalf("期望 PAID, 实际 %s", decision)
	}
}

// TestCheckBeforeCloseClosesTradeFirst 测试关单前先请求渠道关闭交易
//
// 【功能点】验证「先关渠道再关本地」这条顺序真的被执行了。
// 只查不关的话, 查到未支付与本地关单之间的时间窗里用户仍可能付款成功,
// 那时库存已经回补给别人, 直接产生异常单
// 【测试流程】
// 1. 渠道侧没有任何交易记录
// 2. 执行关单前对账, 断言可以安全关单
// 3. 再次尝试在渠道侧付款, 断言被拒绝
func TestCheckBeforeCloseClosesTradeFirst(t *testing.T) {
	f := newPaymentFixture(t)
	ctx := context.Background()

	// 步骤 1、2
	decision, err := f.pay.CheckBeforeClose(ctx, testOrderNo)
	if err != nil {
		t.Fatalf("关单前对账失败: %v", err)
	}
	if decision != DecisionSafeToClose {
		t.Fatalf("期望 SAFE_TO_CLOSE, 实际 %s", decision)
	}

	// 步骤 3: 这一步才是本用例的重点 —— 对账之后渠道必须已经收不到钱了
	if _, err := f.gateway.Pay(ctx, testOrderNo, testActivity.PriceFen); err == nil {
		t.Fatal("对账放行关单后, 渠道必须拒绝再次收款")
	}
}

// TestCheckBeforeCloseHoldsWhenChannelDown 测试渠道查不通时暂缓关单
//
// 【功能点】验证「不知道」不会被当成「没付钱」
// 【测试流程】
// 1. 置渠道不可用
// 2. 执行关单前对账
// 3. 断言结论为 UNKNOWN
func TestCheckBeforeCloseHoldsWhenChannelDown(t *testing.T) {
	f := newPaymentFixture(t)

	// 步骤 1
	f.gateway.SetUnavailable(true)

	// 步骤 2
	decision, err := f.pay.CheckBeforeClose(context.Background(), testOrderNo)
	if err != nil {
		t.Fatalf("关单前对账不应直接报错: %v", err)
	}

	// 步骤 3
	if decision != DecisionUnknown {
		t.Fatalf("渠道查不通时期望 UNKNOWN, 实际 %s", decision)
	}
}

// TestCloserHoldsWhenChannelUnavailable 测试渠道故障期间不关单
//
// 【功能点】验证渠道不可用时既不改订单状态也不回补库存, 且任务留在队列里
// 【测试流程】
// 1. 预热并预扣一件, 登记关单任务
// 2. 置渠道不可用
// 3. 执行关单, 断言结论为 CHANNEL_PENDING
// 4. 断言库存没有被回补
// 5. 断言关单任务仍在队列里等待重试
func TestCloserHoldsWhenChannelUnavailable(t *testing.T) {
	f := newPaymentFixture(t)
	ctx := context.Background()
	expireAt := time.Now().Add(-time.Minute)

	// 步骤 1
	f.preheatAndDeduct(t, 10)
	if err := f.queue.Add(ctx, testActivity.ID, testOrderNo, expireAt); err != nil {
		t.Fatalf("登记关单任务失败: %v", err)
	}
	if err := f.closer.EnableChannelCheck(f.pay); err != nil {
		t.Fatalf("开启渠道对账失败: %v", err)
	}

	// 步骤 2
	f.gateway.SetUnavailable(true)

	// 步骤 3: 只会读一次订单, 不会有任何写操作
	f.expectOrderRow(store.OrderStatusUnpaid)
	outcome, err := f.closer.Settle(ctx, testActivity.ID, testOrderNo)
	if err != nil {
		t.Fatalf("关单失败: %v", err)
	}
	if outcome != OutcomeChannelPending {
		t.Fatalf("期望 CHANNEL_PENDING, 实际 %s", outcome)
	}

	// 步骤 4
	if got := f.remain(t); got != 9 {
		t.Fatalf("渠道未确认时不能回补库存, 期望剩余 9, 实际 %d", got)
	}

	// 步骤 5
	if got := f.queueSize(t); got != 1 {
		t.Fatalf("关单任务必须保留等待重试, 实际剩余 %d", got)
	}
}

// TestCloserRescuesLostNotifyBeforeClosing 测试丢失回调的订单在关单前被救回
//
// 【功能点】这是整条支付链路最值钱的一个用例, 端到端验证:
// 用户付了钱但回调丢了的订单, 不会被超时关单误关, 库存也不会被回补
// 【测试流程】
// 1. 预热并预扣一件, 登记关单任务
// 2. 用户在渠道付款成功, 但回调丢失(本地仍是未支付)
// 3. 关单流程启动, 对账时发现渠道已收款并补记
// 4. 断言结论为 ALREADY_PAID
// 5. 断言库存没有被回补 —— 这件货是这位用户的
// 6. 断言关单任务已被摘掉
func TestCloserRescuesLostNotifyBeforeClosing(t *testing.T) {
	f := newPaymentFixture(t)
	ctx := context.Background()
	expireAt := time.Now().Add(-time.Minute)

	// 步骤 1
	f.preheatAndDeduct(t, 10)
	if err := f.queue.Add(ctx, testActivity.ID, testOrderNo, expireAt); err != nil {
		t.Fatalf("登记关单任务失败: %v", err)
	}
	if err := f.closer.EnableChannelCheck(f.pay); err != nil {
		t.Fatalf("开启渠道对账失败: %v", err)
	}

	// 步骤 2: 只改渠道状态, 不推回调
	if _, err := f.gateway.Pay(ctx, testOrderNo, testActivity.PriceFen); err != nil {
		t.Fatalf("模拟渠道收款失败: %v", err)
	}

	// 步骤 3: 先读订单判断要不要问渠道, 再走一次补记入账
	f.expectOrderRow(store.OrderStatusUnpaid)
	f.expectSettleApplied()

	// 步骤 4
	outcome, err := f.closer.Settle(ctx, testActivity.ID, testOrderNo)
	if err != nil {
		t.Fatalf("关单失败: %v", err)
	}
	if outcome != OutcomeAlreadyPaid {
		t.Fatalf("期望 ALREADY_PAID, 实际 %s", outcome)
	}

	// 步骤 5
	if got := f.remain(t); got != 9 {
		t.Fatalf("已支付订单的库存不能回补, 期望剩余 9, 实际 %d", got)
	}

	// 步骤 6
	if got := f.queueSize(t); got != 0 {
		t.Fatalf("已支付订单的关单任务应被摘掉, 实际剩余 %d", got)
	}
}

// TestCloseWorkerRetriesOnChannelPending 测试渠道未确认时消费者交回重投
//
// 【功能点】验证渠道故障不会让延迟消息被静默吃掉
// 【测试流程】
// 1. 构造关单消费者
// 2. 置渠道不可用后投一条关单消息
// 3. 断言返回 AckRetry
func TestCloseWorkerRetriesOnChannelPending(t *testing.T) {
	f := newPaymentFixture(t)
	ctx := context.Background()

	// 步骤 1
	if err := f.closer.EnableChannelCheck(f.pay); err != nil {
		t.Fatalf("开启渠道对账失败: %v", err)
	}
	worker, err := NewCloseWorker(f.closer, f.pub, 3, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("创建关单消费者失败: %v", err)
	}

	// 步骤 2
	f.gateway.SetUnavailable(true)
	f.expectOrderRow(store.OrderStatusUnpaid)

	body := mustMarshalClose(t, CloseMessage{
		ActivityID: testActivity.ID,
		OrderNo:    testOrderNo,
		ExpireAt:   time.Now().Add(-time.Minute).UnixMilli(),
	})

	// 步骤 3
	if ack := worker.Handle(ctx, body, 0); ack != AckRetry {
		t.Fatalf("渠道未确认时应交回 MQ 重投, 实际 %v", ack)
	}
}

// TestSimulatePayDropNotify 测试模拟丢回调
//
// 【功能点】验证 demo 能复现「渠道收到钱但本地一无所知」的局面
// 【测试流程】
// 1. 编排订单查询
// 2. 以 dropNotify 模拟付款
// 3. 断言本地未入账, 但渠道侧已是已支付
func TestSimulatePayDropNotify(t *testing.T) {
	f := newPaymentFixture(t)
	ctx := context.Background()

	// 步骤 1
	f.expectOrderRow(store.OrderStatusUnpaid)

	// 步骤 2
	outcome, err := f.pay.SimulatePay(ctx, testOrderNo, true)
	if err != nil {
		t.Fatalf("模拟付款失败: %v", err)
	}
	if outcome != NotifyIgnored {
		t.Fatalf("丢回调时本地不应入账, 实际 %s", outcome)
	}

	// 步骤 3
	if got := f.pay.Counters().Applied.Load(); got != 0 {
		t.Fatalf("本地不应有入账记录, 实际 %d", got)
	}
	q, err := f.gateway.Query(ctx, testOrderNo)
	if err != nil {
		t.Fatalf("查渠道失败: %v", err)
	}
	if !q.Status.Paid() {
		t.Fatalf("渠道侧必须已收款, 实际 %s", q.Status)
	}
}

// TestNewPaymentServiceValidation 测试支付服务构造参数校验
//
// 【功能点】验证缺依赖时在启动期就报错, 而不是运行到一半空指针
// 【测试流程】
// 1. 逐个去掉必填依赖
// 2. 断言全部返回错误
func TestNewPaymentServiceValidation(t *testing.T) {
	f := newPaymentFixture(t)

	payments, err := store.NewPaymentRepo(f.db)
	if err != nil {
		t.Fatalf("创建 PaymentRepo 失败: %v", err)
	}
	full := PaymentServiceConfig{
		Payments: payments,
		Gateway:  f.gateway,
		Signer:   f.signer,
		MaxSkew:  time.Minute,
	}

	// 步骤 1
	cases := map[string]func(c *PaymentServiceConfig){
		"缺支付仓储":  func(c *PaymentServiceConfig) { c.Payments = nil },
		"缺支付渠道":  func(c *PaymentServiceConfig) { c.Gateway = nil },
		"缺签名器":   func(c *PaymentServiceConfig) { c.Signer = nil },
		"偏差上限为零": func(c *PaymentServiceConfig) { c.MaxSkew = 0 },
	}

	// 步骤 2
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			cfg := full
			mutate(&cfg)
			if _, err := NewPaymentService(cfg); err == nil {
				t.Fatalf("%s 必须报错", name)
			}
		})
	}
}
