// Package store 订单仓储测试
//
// ==================== 测试说明 ====================
// 本文件用 go-sqlmock 验证下单事务的 SQL 行为, 无需真实 MySQL。
//
// sqlmock 默认按声明顺序匹配语句, 因此这些用例同时也在断言一个关键设计:
// **扣库存必须是事务里的最后一条语句** —— 行锁从 UPDATE 持有到 COMMIT,
// 越晚加锁, 热点行的锁持有时间越短。如果实现里把 UPDATE 挪到 INSERT 之前,
// 这里的用例会直接失败。
//
// 测试覆盖内容：
// 1. 下单成功路径: 先 INSERT 订单再条件扣减库存, 最后提交
// 2. 条件更新受影响行数为 0 时判定为售罄并回滚
// 3. request_id 唯一键冲突映射为 ErrDuplicateRequest
// 4. (activity_id, user_id) 唯一键冲突映射为 ErrUserLimitExceeded
// 5. 订单必填字段校验
// 6. 唯一键冲突判定函数对错误码与索引名的识别
//
// 运行测试：go test ./internal/store/... -run Order -v
// ==================================================
package store

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/go-sql-driver/mysql"
)

// newTestRepo 创建带 sqlmock 的订单仓储。
func newTestRepo(t *testing.T) (*OrderRepo, sqlmock.Sqlmock) {
	t.Helper()

	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("创建 sqlmock 失败: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	repo, err := NewOrderRepo(db)
	if err != nil {
		t.Fatalf("创建 OrderRepo 失败: %v", err)
	}
	return repo, mock
}

// testOrder 构造一个合法订单。
func testOrder() *Order {
	now := time.Now()
	return &Order{
		OrderNo:    "20240101000001",
		RequestID:  "req-1",
		ActivityID: 1,
		UserID:     1001,
		Qty:        1,
		AmountFen:  9900,
		Status:     "UNPAID",
		ExpireAt:   now.Add(15 * time.Minute),
		CreatedAt:  now,
	}
}

// duplicateKeyErr 构造 MySQL 唯一键冲突错误。
func duplicateKeyErr(indexName string) error {
	return &mysql.MySQLError{
		Number:  mysqlErrDuplicateEntry,
		Message: "Duplicate entry 'x' for key 't_order." + indexName + "'",
	}
}

// TestCreateOrderSuccess 测试下单成功路径
//
// 【功能点】验证事务内先插订单再条件扣库存, 且最终提交
// 【测试流程】
// 1. 按「BEGIN → INSERT 订单 → UPDATE 库存 → COMMIT」声明期望, 顺序即断言
// 2. 条件更新返回受影响行数 1, 表示扣减成功
// 3. 执行下单, 断言无错误
// 4. 校验所有期望都被满足, 没有多余或缺失的语句
func TestCreateOrderSuccess(t *testing.T) {
	repo, mock := newTestRepo(t)

	// 1~2. 声明期望的语句顺序
	mock.ExpectBegin()
	mock.ExpectExec("INSERT INTO t_order").
		WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectExec("UPDATE t_seckill_stock").
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()

	// 3. 执行
	if err := repo.CreateOrder(context.Background(), testOrder()); err != nil {
		t.Fatalf("下单不应失败: %v", err)
	}

	// 4. 校验期望
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("SQL 执行与预期不符: %v", err)
	}
}

// TestCreateOrderSoldOut 测试条件更新判定库存不足
//
// 【功能点】验证 WHERE stock >= qty 不成立时受影响行数为 0, 据此判定售罄并回滚
// 【测试流程】
// 1. 让 UPDATE 返回受影响行数 0
// 2. 声明期望回滚而非提交
// 3. 执行下单, 断言返回 ErrSoldOut
// 4. 校验期望被满足, 确认事务确实回滚了
func TestCreateOrderSoldOut(t *testing.T) {
	repo, mock := newTestRepo(t)

	// 1~2. 条件更新未命中任何行
	mock.ExpectBegin()
	mock.ExpectExec("INSERT INTO t_order").
		WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectExec("UPDATE t_seckill_stock").
		WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectRollback()

	// 3. 执行
	err := repo.CreateOrder(context.Background(), testOrder())
	if !errors.Is(err, ErrSoldOut) {
		t.Fatalf("受影响行数为 0 时应返回 ErrSoldOut, 实际: %v", err)
	}

	// 4. 校验回滚
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("SQL 执行与预期不符: %v", err)
	}
}

// TestCreateOrderDuplicateRequest 测试请求号幂等冲突
//
// 【功能点】验证 uk_request 冲突被识别为「重复请求」而不是普通错误
// 【测试流程】
// 1. 让 INSERT 返回 uk_request 的 1062 冲突
// 2. 声明期望回滚
// 3. 执行下单, 断言返回 ErrDuplicateRequest
// 4. 确认冲突发生后不会继续执行扣库存语句
func TestCreateOrderDuplicateRequest(t *testing.T) {
	repo, mock := newTestRepo(t)

	// 1~2. 插入即冲突
	mock.ExpectBegin()
	mock.ExpectExec("INSERT INTO t_order").
		WillReturnError(duplicateKeyErr("uk_request"))
	mock.ExpectRollback()

	// 3. 执行
	err := repo.CreateOrder(context.Background(), testOrder())
	if !errors.Is(err, ErrDuplicateRequest) {
		t.Fatalf("uk_request 冲突应返回 ErrDuplicateRequest, 实际: %v", err)
	}

	// 4. 未声明 UPDATE 期望, 若被执行则此处会报错
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("SQL 执行与预期不符: %v", err)
	}
}

// TestCreateOrderUserLimit 测试限购唯一索引冲突
//
// 【功能点】验证 (activity_id, user_id) 冲突被识别为「超过限购」
// 【测试流程】
// 1. 让 INSERT 返回 uk_activity_user 的 1062 冲突
// 2. 声明期望回滚
// 3. 执行下单, 断言返回 ErrUserLimitExceeded
// 4. 校验期望被满足
func TestCreateOrderUserLimit(t *testing.T) {
	repo, mock := newTestRepo(t)

	// 1~2.
	mock.ExpectBegin()
	mock.ExpectExec("INSERT INTO t_order").
		WillReturnError(duplicateKeyErr("uk_activity_user"))
	mock.ExpectRollback()

	// 3.
	err := repo.CreateOrder(context.Background(), testOrder())
	if !errors.Is(err, ErrUserLimitExceeded) {
		t.Fatalf("uk_activity_user 冲突应返回 ErrUserLimitExceeded, 实际: %v", err)
	}

	// 4.
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("SQL 执行与预期不符: %v", err)
	}
}

// TestCreateOrderValidate 测试订单必填字段校验
//
// 【功能点】验证非法订单在发起数据库操作之前就被拦下
// 【测试流程】
// 1. 逐一构造缺字段的订单
// 2. 断言均返回错误
// 3. 确认没有任何 SQL 被执行(未声明任何期望)
func TestCreateOrderValidate(t *testing.T) {
	repo, mock := newTestRepo(t)
	ctx := context.Background()

	// 1~2. 各类非法订单
	cases := []struct {
		name  string
		mutch func(o *Order)
	}{
		{"订单号为空", func(o *Order) { o.OrderNo = "" }},
		{"请求号为空", func(o *Order) { o.RequestID = "" }},
		{"活动 id 非法", func(o *Order) { o.ActivityID = 0 }},
		{"用户 id 非法", func(o *Order) { o.UserID = -1 }},
		{"数量非法", func(o *Order) { o.Qty = 0 }},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			o := testOrder()
			c.mutch(o)
			if err := repo.CreateOrder(ctx, o); err == nil {
				t.Fatal("非法订单应当报错")
			}
		})
	}

	// 空订单
	if err := repo.CreateOrder(ctx, nil); err == nil {
		t.Fatal("订单为 nil 时应当报错")
	}

	// 3. 全程不应产生任何 SQL
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("校验阶段不应执行任何 SQL: %v", err)
	}
}

// TestGetOrderByRequestIDNotFound 测试订单不存在
//
// 【功能点】验证查不到订单时返回 ErrOrderNotFound 而不是裸 sql.ErrNoRows
// 【测试流程】
// 1. 让查询返回空结果集
// 2. 断言返回 ErrOrderNotFound
func TestGetOrderByRequestIDNotFound(t *testing.T) {
	repo, mock := newTestRepo(t)

	// 1. 空结果
	mock.ExpectQuery("SELECT order_no, request_id").
		WithArgs("req-missing").
		WillReturnError(sql.ErrNoRows)

	// 2. 断言
	_, err := repo.GetOrderByRequestID(context.Background(), "req-missing")
	if !errors.Is(err, ErrOrderNotFound) {
		t.Fatalf("订单不存在时应返回 ErrOrderNotFound, 实际: %v", err)
	}
}

// TestIsDuplicateKey 测试唯一键冲突判定
//
// 【功能点】验证只有 1062 且索引名匹配时才判定为对应冲突
// 【测试流程】
// 1. 匹配的索引名应返回 true
// 2. 不匹配的索引名应返回 false
// 3. 非 1062 的 MySQL 错误应返回 false
// 4. 非 MySQL 错误应返回 false
func TestIsDuplicateKey(t *testing.T) {
	// 1. 匹配
	if !isDuplicateKey(duplicateKeyErr("uk_request"), "uk_request") {
		t.Fatal("索引名匹配时应返回 true")
	}

	// 2. 索引名不匹配
	if isDuplicateKey(duplicateKeyErr("uk_request"), "uk_activity_user") {
		t.Fatal("索引名不匹配时应返回 false")
	}

	// 3. 其他 MySQL 错误码
	other := &mysql.MySQLError{Number: 1213, Message: "Deadlock found"}
	if isDuplicateKey(other, "uk_request") {
		t.Fatal("非 1062 错误应返回 false")
	}

	// 4. 非 MySQL 错误
	if isDuplicateKey(errors.New("boom"), "uk_request") {
		t.Fatal("非 MySQL 错误应返回 false")
	}
	if isDuplicateKey(nil, "uk_request") {
		t.Fatal("nil 错误应返回 false")
	}
}
