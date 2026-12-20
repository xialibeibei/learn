// Package store 支付流水入账测试
//
// ==================== 测试说明 ====================
// 本文件验证 PaymentRepo.Settle 的状态分流。这段逻辑是钱与货的交汇点,
// 写错的代价不是少卖几件, 而是直接资损。
//
// 三条必须守住的不变式:
//  1. 金额不符一律拒绝入账, 绝不「按渠道金额记账」
//  2. 只有把订单从未支付推进到已支付的那一次调用才拿到 Applied = true,
//     后续动作(发货、通知)只能挂在这个 true 上
//  3. 已关闭的订单收到付款时**绝不改订单状态**, 只记异常单等待退款 ——
//     库存已经回补给别人了, 强行标记已支付会把库存问题变成发货问题
//
// 测试用 sqlmock 编排 SQL 交互, 不需要真实 MySQL。
//
// 测试覆盖内容：
// 1. 未支付订单正常入账并推进状态
// 2. 金额不符被拒绝且事务回滚
// 3. 同一交易号重复回调只累加通知次数
// 4. 同一订单出现第二个交易号时报重复扣款
// 5. 已支付但缺流水时补记流水
// 6. 已关闭订单收到付款记为异常单且不改订单状态
// 7. 订单不存在时返回 ErrOrderNotFound
// 8. 入账参数校验
//
// 运行测试：go test ./internal/store/... -run Payment -v
// ==================================================
package store

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
)

// 入账测试统一使用的标识与金额。
const (
	payOrderNo = "SK-PAY-1"
	payChannel = "mock"
	payTradeNo = "MOCK-1"
	payAmount  = int64(9900)
)

// paymentFixture 聚合一次入账测试所需的组件。
type paymentFixture struct {
	repo *PaymentRepo
	mock sqlmock.Sqlmock
}

// newPaymentFixture 组装带 sqlmock 的支付仓储。
func newPaymentFixture(t *testing.T) *paymentFixture {
	t.Helper()

	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("创建 sqlmock 失败: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	repo, err := NewPaymentRepo(db)
	if err != nil {
		t.Fatalf("创建 PaymentRepo 失败: %v", err)
	}
	t.Cleanup(func() {
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Errorf("SQL 交互与预期不符: %v", err)
		}
	})
	return &paymentFixture{repo: repo, mock: mock}
}

// expectSelectOrder 编排一次订单行锁查询。
func (f *paymentFixture) expectSelectOrder(status string, amountFen int64) {
	rows := sqlmock.NewRows([]string{
		"order_no", "request_id", "activity_id", "user_id", "qty",
		"amount_fen", "status", "expire_at", "created_at",
	}).AddRow(payOrderNo, "req-1", int64(1), int64(1001), int64(1),
		amountFen, status, time.Now().Add(-time.Minute), time.Now())
	f.mock.ExpectQuery("SELECT order_no").WithArgs(payOrderNo).WillReturnRows(rows)
}

// defaultInput 返回一份合法的入账参数。
func defaultInput() SettleInput {
	return SettleInput{
		OrderNo:        payOrderNo,
		Channel:        payChannel,
		ChannelTradeNo: payTradeNo,
		AmountFen:      payAmount,
		PaidAt:         time.Now(),
	}
}

// TestSettleAppliesPaymentOnUnpaidOrder 测试未支付订单正常入账
//
// 【功能点】验证入账主路径: 记流水、推进订单状态、返回 Applied = true
// 【测试流程】
// 1. 编排 SQL: 订单为未支付, 插流水成功, 条件更新命中 1 行
// 2. 执行入账
// 3. 断言 Applied 为 true 且前置状态为未支付
func TestSettleAppliesPaymentOnUnpaidOrder(t *testing.T) {
	f := newPaymentFixture(t)

	// 步骤 1
	f.mock.ExpectBegin()
	f.expectSelectOrder(OrderStatusUnpaid, payAmount)
	f.mock.ExpectExec("INSERT INTO t_payment").WillReturnResult(sqlmock.NewResult(1, 1))
	f.mock.ExpectExec("UPDATE t_order").WillReturnResult(sqlmock.NewResult(0, 1))
	f.mock.ExpectCommit()

	// 步骤 2
	res, err := f.repo.Settle(context.Background(), defaultInput())
	if err != nil {
		t.Fatalf("入账失败: %v", err)
	}

	// 步骤 3
	if !res.Applied {
		t.Fatal("首次入账必须返回 Applied = true")
	}
	if res.PrevStatus != OrderStatusUnpaid {
		t.Fatalf("前置状态期望 UNPAID, 实际 %s", res.PrevStatus)
	}
}

// TestSettleRejectsAmountMismatch 测试金额不符被拒绝
//
// 【功能点】验证金额校验先于任何写操作, 且事务被回滚
// 【测试流程】
// 1. 编排 SQL: 订单应付 9900, 只查订单不写任何东西
// 2. 用 1 分钱入账
// 3. 断言返回 ErrAmountMismatch
func TestSettleRejectsAmountMismatch(t *testing.T) {
	f := newPaymentFixture(t)

	// 步骤 1
	f.mock.ExpectBegin()
	f.expectSelectOrder(OrderStatusUnpaid, payAmount)
	f.mock.ExpectRollback()

	// 步骤 2
	in := defaultInput()
	in.AmountFen = 1
	_, err := f.repo.Settle(context.Background(), in)

	// 步骤 3
	if !errors.Is(err, ErrAmountMismatch) {
		t.Fatalf("金额不符必须被拒绝, 实际 %v", err)
	}
}

// TestSettleDuplicateNotifyBumpsCount 测试同一交易号重复回调
//
// 【功能点】验证重复回调只累加通知次数, 且**不报错** ——
// 报错会让渠道一直重推, 最终进入渠道侧的告警队列
// 【测试流程】
// 1. 编排 SQL: 订单已支付, 已有同一交易号的流水
// 2. 执行入账
// 3. 断言 Applied 为 false 且无错误
func TestSettleDuplicateNotifyBumpsCount(t *testing.T) {
	f := newPaymentFixture(t)

	// 步骤 1
	f.mock.ExpectBegin()
	f.expectSelectOrder(OrderStatusPaid, payAmount)
	f.mock.ExpectQuery("SELECT channel_trade_no").WithArgs(payOrderNo).
		WillReturnRows(sqlmock.NewRows([]string{"channel_trade_no"}).AddRow(payTradeNo))
	f.mock.ExpectExec("UPDATE t_payment").WillReturnResult(sqlmock.NewResult(0, 1))
	f.mock.ExpectCommit()

	// 步骤 2
	res, err := f.repo.Settle(context.Background(), defaultInput())
	if err != nil {
		t.Fatalf("重复回调必须当成功处理, 实际 %v", err)
	}

	// 步骤 3
	if res.Applied {
		t.Fatal("重复回调不能返回 Applied = true, 否则会重复发货")
	}
}

// TestSettleDetectsTradeConflict 测试同一订单出现第二个交易号
//
// 【功能点】验证重复扣款被识别出来, 而不是被当成普通的重复回调放过
// 【测试流程】
// 1. 编排 SQL: 订单已支付, 已有流水的交易号不同
// 2. 执行入账
// 3. 断言返回 ErrTradeConflict
func TestSettleDetectsTradeConflict(t *testing.T) {
	f := newPaymentFixture(t)

	// 步骤 1
	f.mock.ExpectBegin()
	f.expectSelectOrder(OrderStatusPaid, payAmount)
	f.mock.ExpectQuery("SELECT channel_trade_no").WithArgs(payOrderNo).
		WillReturnRows(sqlmock.NewRows([]string{"channel_trade_no"}).AddRow("MOCK-OTHER"))
	f.mock.ExpectRollback()

	// 步骤 2
	_, err := f.repo.Settle(context.Background(), defaultInput())

	// 步骤 3
	if !errors.Is(err, ErrTradeConflict) {
		t.Fatalf("重复扣款必须被识别, 实际 %v", err)
	}
}

// TestSettleBackfillsMissingPayment 测试已支付但缺流水时补记
//
// 【功能点】验证订单状态与流水不一致时能自愈, 让对账对得上
// 【测试流程】
// 1. 编排 SQL: 订单已支付但查不到流水
// 2. 执行入账
// 3. 断言补记了流水且 Applied 为 false
func TestSettleBackfillsMissingPayment(t *testing.T) {
	f := newPaymentFixture(t)

	// 步骤 1
	f.mock.ExpectBegin()
	f.expectSelectOrder(OrderStatusPaid, payAmount)
	f.mock.ExpectQuery("SELECT channel_trade_no").WithArgs(payOrderNo).
		WillReturnRows(sqlmock.NewRows([]string{"channel_trade_no"}))
	f.mock.ExpectExec("INSERT INTO t_payment").WillReturnResult(sqlmock.NewResult(1, 1))
	f.mock.ExpectCommit()

	// 步骤 2
	res, err := f.repo.Settle(context.Background(), defaultInput())
	if err != nil {
		t.Fatalf("补记流水失败: %v", err)
	}

	// 步骤 3
	if res.Applied {
		t.Fatal("订单本就已支付, 不能返回 Applied = true")
	}
}

// TestSettleRecordsAbnormalOnClosedOrder 测试已关闭订单收到付款
//
// 【功能点】验证异常单只记流水、**不改订单状态**。
// 库存已经回补给别人了, 把订单改回已支付会导致同一份库存对应两张有效订单
// 【测试流程】
// 1. 编排 SQL: 订单已关闭, 只插一条 ABNORMAL 流水
// 2. 执行入账
// 3. 断言 Abnormal 为 true 且没有 UPDATE t_order
func TestSettleRecordsAbnormalOnClosedOrder(t *testing.T) {
	f := newPaymentFixture(t)

	// 步骤 1: 注意这里没有编排任何 UPDATE t_order,
	// 一旦实现里改了订单状态, ExpectationsWereMet 就会失败
	f.mock.ExpectBegin()
	f.expectSelectOrder(OrderStatusClosed, payAmount)
	f.mock.ExpectExec("INSERT INTO t_payment").
		WithArgs(payOrderNo, payChannel, payTradeNo, payAmount,
			PaymentStatusAbnormal, sqlmock.AnyArg(), sqlmock.AnyArg()).
		WillReturnResult(sqlmock.NewResult(1, 1))
	f.mock.ExpectCommit()

	// 步骤 2
	res, err := f.repo.Settle(context.Background(), defaultInput())
	if err != nil {
		t.Fatalf("记异常单失败: %v", err)
	}

	// 步骤 3
	if !res.Abnormal {
		t.Fatal("已关闭订单收到付款必须标记为异常单")
	}
	if res.Applied {
		t.Fatal("异常单不能返回 Applied = true")
	}
	if res.PrevStatus != OrderStatusClosed {
		t.Fatalf("前置状态期望 CLOSED, 实际 %s", res.PrevStatus)
	}
}

// TestSettleOrderNotFound 测试订单不存在
//
// 【功能点】验证查无此单时返回可识别的错误, 便于上层告警
// 【测试流程】
// 1. 编排 SQL: 查订单返回空
// 2. 执行入账
// 3. 断言返回 ErrOrderNotFound
func TestSettleOrderNotFound(t *testing.T) {
	f := newPaymentFixture(t)

	// 步骤 1
	f.mock.ExpectBegin()
	f.mock.ExpectQuery("SELECT order_no").WithArgs(payOrderNo).
		WillReturnRows(sqlmock.NewRows([]string{
			"order_no", "request_id", "activity_id", "user_id", "qty",
			"amount_fen", "status", "expire_at", "created_at",
		}))
	f.mock.ExpectRollback()

	// 步骤 2
	_, err := f.repo.Settle(context.Background(), defaultInput())

	// 步骤 3
	if !errors.Is(err, ErrOrderNotFound) {
		t.Fatalf("期望 ErrOrderNotFound, 实际 %v", err)
	}
}

// TestSettleInputValidation 测试入账参数校验
//
// 【功能点】验证非法参数在进事务之前就被挡掉
// 【测试流程】
// 1. 逐个构造缺字段或非法值的入参
// 2. 断言全部返回错误
func TestSettleInputValidation(t *testing.T) {
	f := newPaymentFixture(t)

	// 步骤 1
	cases := map[string]func(in *SettleInput){
		"缺订单号":  func(in *SettleInput) { in.OrderNo = "" },
		"缺渠道":   func(in *SettleInput) { in.Channel = "" },
		"缺交易号":  func(in *SettleInput) { in.ChannelTradeNo = "" },
		"金额为零":  func(in *SettleInput) { in.AmountFen = 0 },
		"金额为负":  func(in *SettleInput) { in.AmountFen = -1 },
		"缺支付时间": func(in *SettleInput) { in.PaidAt = time.Time{} },
	}

	// 步骤 2
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			in := defaultInput()
			mutate(&in)
			if _, err := f.repo.Settle(context.Background(), in); err == nil {
				t.Fatalf("%s 必须报错", name)
			}
		})
	}
}
