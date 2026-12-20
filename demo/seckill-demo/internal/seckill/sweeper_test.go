// Package seckill 超时关单 DB 扫表兜底测试
//
// ==================== 测试说明 ====================
// 本文件验证关单的第三条通道: 直接扫订单表。
//
// 前两条通道(MQ 延迟消息、ZSET 扫描)都建立在「下单成功后登记了关单任务」
// 这个前提上, 而登记本身也会失败 —— 订单事务已经提交, 紧接着 Redis 与 MQ
// 同时不可用, 这单就没有任何通道认领了。只有查订单表才能找到这类订单。
//
// 需要重点验证的是「它平时应该安静待着」: 宽限期必须把正被前两条通道
// 处理的订单排除掉, 否则每轮都会扫出一大堆无谓的订单, Found 这个告警
// 指标也就失去意义了。
//
// 测试覆盖内容：
// 1. 扫到漏网订单并完成关单与库存回补
// 2. 宽限期生效: 查询条件是「到期时间早于 now - grace」
// 3. 抢不到扫表锁时跳过本轮, 不去碰数据库
// 4. 扫描结束后释放锁, 下一轮能正常抢到
// 5. 游标翻页: 满页继续翻, 不满页即停止
// 6. 关单失败不中断整批, 且计入失败数
// 7. 无漏网订单时不产生任何告警计数
// 8. 构造参数校验
//
// 运行测试：go test ./internal/seckill/... -run Sweeper -v
// ==================================================
package seckill

import (
	"context"
	"database/sql/driver"
	"errors"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"

	"seckill-demo/internal/store"
)

// 扫表测试用的固定参数。
const (
	testSweepGrace    = 2 * time.Minute
	testSweepInterval = time.Minute
	testSweepLockTTL  = 2 * time.Minute
)

// approxTime 匹配一个接近期望值的时间实参。
//
// 扫表的时间下界是 `now - grace`, 每次调用都不同, 没法用固定值断言,
// 但又必须验证宽限期真的生效了, 所以用带容差的匹配。
type approxTime struct {
	want      time.Time
	tolerance time.Duration
}

// Match 实现 sqlmock.Argument。
func (a approxTime) Match(v driver.Value) bool {
	got, ok := v.(time.Time)
	if !ok {
		return false
	}
	diff := got.Sub(a.want)
	if diff < 0 {
		diff = -diff
	}
	return diff <= a.tolerance
}

// newSweeper 构造一个便于测试的扫表器。
func (f *closerFixture) newSweeper(t *testing.T, batch int) *DBSweeper {
	t.Helper()

	lock, err := store.NewSweepLock(f.cli, testActivity.ID, testSweepLockTTL)
	if err != nil {
		t.Fatalf("创建 SweepLock 失败: %v", err)
	}
	s, err := NewDBSweeper(f.closer, f.repo, lock, SweeperConfig{
		ActivityID: testActivity.ID,
		Interval:   testSweepInterval,
		Batch:      batch,
		Grace:      testSweepGrace,
		LockTTL:    testSweepLockTTL,
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("创建 DBSweeper 失败: %v", err)
	}
	return s
}

// expectSweepQuery 编排一次翻页查询, 返回指定的订单号。
//
// cursor 是本次查询的游标, 零值表示从头开始。
func (f *closerFixture) expectSweepQuery(cursor store.ExpiredOrderRef, batch int, orderNos ...string) {
	rows := sqlmock.NewRows([]string{"order_no", "expire_at"})
	expireAt := time.Now().Add(-time.Hour)
	for _, no := range orderNos {
		rows.AddRow(no, expireAt)
	}

	f.mock.ExpectQuery("SELECT order_no, expire_at").
		WithArgs(
			testActivity.ID,
			store.OrderStatusUnpaid,
			// 时间下界必须是 now - grace, 这一条就是宽限期的断言
			approxTime{want: time.Now().Add(-testSweepGrace), tolerance: 5 * time.Second},
			cursor.ExpireAt, cursor.ExpireAt, cursor.OrderNo,
			batch,
		).
		WillReturnRows(rows)
}

// TestSweeperClosesOrphanOrder 测试扫到漏网订单并完成关单
//
// 【功能点】验证第三条通道能独立完成关单。这类订单在 ZSET 与 MQ 里
// 都没有任务, 不扫表就永远不会被处理, 那份库存被永久占住
// 【测试流程】
// 1. 预热并预扣, 但**不登记**任何关单任务, 模拟两条通道都登记失败
// 2. 编排扫表查询返回这一单
// 3. 编排关单 SQL, 条件更新命中 1 行
// 4. 断言扫到 1 条并完成关单
// 5. 断言库存已回补
func TestSweeperClosesOrphanOrder(t *testing.T) {
	f := newCloserFixture(t)
	ctx := context.Background()
	sweeper := f.newSweeper(t, 10)

	// 步骤 1: 注意这里没有调用 queue.Add
	f.preheatAndDeduct(t, 10)
	if got := f.queueSize(t); got != 0 {
		t.Fatalf("前置条件错误: 队列本应为空, 实际 %d", got)
	}

	// 步骤 2 & 3
	f.expectSweepQuery(store.ExpiredOrderRef{}, 10, testOrderNo)
	f.expectCloseOrder(store.OrderStatusUnpaid, time.Now().Add(-time.Hour), 1)

	// 步骤 4
	n, err := sweeper.SweepOnce(ctx)
	if err != nil {
		t.Fatalf("扫表失败: %v", err)
	}
	if n != 1 {
		t.Fatalf("应当扫到 1 条漏网订单, 实际 %d", n)
	}
	if got := sweeper.Counters().Closed.Load(); got != 1 {
		t.Fatalf("应当关掉 1 单, 实际 %d", got)
	}

	// 步骤 5
	if got := f.remain(t); got != 10 {
		t.Fatalf("扫表关单后必须回补库存, 期望 10, 实际 %d", got)
	}
	if err := f.mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("SQL 期望未满足: %v", err)
	}
}

// TestSweeperFindsNothingWhenHealthy 测试正常情况下扫不到东西
//
// 【功能点】验证这条通道平时是安静的。Found 是告警指标, 它只在
// 前两条通道漏了任务时才应该增长
// 【测试流程】
// 1. 编排扫表查询返回空结果
// 2. 断言扫到 0 条, 且没有任何告警计数
func TestSweeperFindsNothingWhenHealthy(t *testing.T) {
	f := newCloserFixture(t)
	sweeper := f.newSweeper(t, 10)

	f.expectSweepQuery(store.ExpiredOrderRef{}, 10)

	n, err := sweeper.SweepOnce(context.Background())
	if err != nil {
		t.Fatalf("扫表失败: %v", err)
	}
	if n != 0 {
		t.Fatalf("健康状态下不应扫到订单, 实际 %d", n)
	}
	c := sweeper.Counters()
	if c.Found.Load() != 0 || c.Failed.Load() != 0 || c.Errors.Load() != 0 {
		t.Fatalf("不应产生任何告警计数, found=%d failed=%d errors=%d",
			c.Found.Load(), c.Failed.Load(), c.Errors.Load())
	}
	if c.Sweeps.Load() != 1 {
		t.Fatalf("应当记录 1 轮扫描, 实际 %d", c.Sweeps.Load())
	}
}

// TestSweeperSkipsWhenLockHeld 测试抢不到锁时跳过本轮
//
// 【功能点】验证多实例部署时不会所有实例一起扫同一张表。
// 抢不到锁必须**立刻跳过**而不是等待: 排队等待会让所有实例挤在一起,
// 下一轮又同时醒来, 反而制造出周期性的负载尖峰
// 【测试流程】
// 1. 预先占住锁, 模拟另一个实例正在扫
// 2. 触发扫描
// 3. 断言返回 0 且计入跳过
// 4. 断言**没有**发起任何数据库查询
func TestSweeperSkipsWhenLockHeld(t *testing.T) {
	f := newCloserFixture(t)
	ctx := context.Background()
	sweeper := f.newSweeper(t, 10)

	// 步骤 1: 另一个实例先抢到了
	other, err := store.NewSweepLock(f.cli, testActivity.ID, testSweepLockTTL)
	if err != nil {
		t.Fatalf("创建对照锁失败: %v", err)
	}
	ok, err := other.TryAcquire(ctx)
	if err != nil || !ok {
		t.Fatalf("前置条件错误: 对照实例应当抢到锁, ok=%v err=%v", ok, err)
	}

	// 步骤 2 & 3
	n, err := sweeper.SweepOnce(ctx)
	if err != nil {
		t.Fatalf("抢不到锁不应作为错误上抛: %v", err)
	}
	if n != 0 {
		t.Fatalf("抢不到锁时不应扫描, 实际 %d", n)
	}
	if sweeper.Counters().Skipped.Load() != 1 {
		t.Fatal("应当记录一次跳过")
	}
	if sweeper.Counters().Sweeps.Load() != 0 {
		t.Fatal("跳过的轮次不应计入扫描次数")
	}

	// 步骤 4: 没有编排任何 SQL 期望, 未满足即说明真的没查库
	if err := f.mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("抢不到锁时不应查询数据库: %v", err)
	}
}

// TestSweeperReleasesLock 测试扫描结束后释放锁
//
// 【功能点】验证锁被正确释放, 否则下一轮要干等到 TTL 过期才能扫
// 【测试流程】
// 1. 完整跑一轮空扫描
// 2. 断言另一个实例随后能立刻抢到锁
func TestSweeperReleasesLock(t *testing.T) {
	f := newCloserFixture(t)
	ctx := context.Background()
	sweeper := f.newSweeper(t, 10)

	f.expectSweepQuery(store.ExpiredOrderRef{}, 10)
	if _, err := sweeper.SweepOnce(ctx); err != nil {
		t.Fatalf("扫表失败: %v", err)
	}

	other, err := store.NewSweepLock(f.cli, testActivity.ID, testSweepLockTTL)
	if err != nil {
		t.Fatalf("创建对照锁失败: %v", err)
	}
	ok, err := other.TryAcquire(ctx)
	if err != nil {
		t.Fatalf("抢锁失败: %v", err)
	}
	if !ok {
		t.Fatal("扫描结束后锁必须被释放, 否则下一轮要等到 TTL 过期")
	}
}

// TestSweeperPaginatesWithCursor 测试游标翻页
//
// 【功能点】验证满页时带着游标继续翻, 不满页即停止。
// 游标必须推进到上一页最后一条, 否则关不掉的行会让扫描原地打转
// 【测试流程】
// 1. 第一页返回满 2 条, 两单都关掉
// 2. 第二页带上第一页最后一条作为游标, 返回 1 条(不满页)
// 3. 断言总共扫到 3 条, 且没有发起第三页查询
func TestSweeperPaginatesWithCursor(t *testing.T) {
	const batch = 2
	f := newCloserFixture(t)
	ctx := context.Background()
	sweeper := f.newSweeper(t, batch)
	expireAt := time.Now().Add(-time.Hour)

	// 步骤 1: 第一页满页
	f.expectSweepQuery(store.ExpiredOrderRef{}, batch, "SK-1", "SK-2")
	f.expectCloseOrderFor("SK-1", store.OrderStatusClosed, expireAt, 0)
	f.expectCloseOrderFor("SK-2", store.OrderStatusClosed, expireAt, 0)

	// 步骤 2: 第二页带游标, 不满页
	//
	// 游标里的 expire_at 来自上一页最后一行, expectSweepQuery 用的是
	// time.Now().Add(-time.Hour), 这里用 sqlmock.AnyArg 匹配即可,
	// 重点是验证 order_no 推进到了 SK-2
	f.mock.ExpectQuery("SELECT order_no, expire_at").
		WithArgs(
			testActivity.ID, store.OrderStatusUnpaid, sqlmock.AnyArg(),
			sqlmock.AnyArg(), sqlmock.AnyArg(), "SK-2",
			batch,
		).
		WillReturnRows(sqlmock.NewRows([]string{"order_no", "expire_at"}).
			AddRow("SK-3", expireAt))
	f.expectCloseOrderFor("SK-3", store.OrderStatusClosed, expireAt, 0)

	// 步骤 3
	n, err := sweeper.SweepOnce(ctx)
	if err != nil {
		t.Fatalf("扫表失败: %v", err)
	}
	if n != 3 {
		t.Fatalf("应当扫到 3 条, 实际 %d", n)
	}
	if err := f.mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("SQL 期望未满足: %v", err)
	}
}

// TestSweeperContinuesAfterFailure 测试单条关单失败不中断整批
//
// 【功能点】验证一条订单关不掉不会拖垮整轮扫描。扫表是修复通道,
// 因为一条坏数据就停下来, 后面所有漏网订单都得多等一轮
// 【测试流程】
// 1. 第一单关单时数据库出错
// 2. 第二单正常关掉
// 3. 断言两单都被处理, 失败数为 1
func TestSweeperContinuesAfterFailure(t *testing.T) {
	f := newCloserFixture(t)
	ctx := context.Background()
	sweeper := f.newSweeper(t, 10)
	expireAt := time.Now().Add(-time.Hour)

	f.expectSweepQuery(store.ExpiredOrderRef{}, 10, "SK-BAD", "SK-OK")

	// 步骤 1: 第一单失败
	f.mock.ExpectBegin().WillReturnError(errors.New("connection refused"))
	// 步骤 2: 第二单成功
	f.expectCloseOrderFor("SK-OK", store.OrderStatusUnpaid, expireAt, 1)

	n, err := sweeper.SweepOnce(ctx)
	if err != nil {
		t.Fatalf("单条失败不应让整轮报错: %v", err)
	}
	if n != 2 {
		t.Fatalf("应当处理 2 条, 实际 %d", n)
	}
	c := sweeper.Counters()
	if c.Failed.Load() != 1 {
		t.Fatalf("应当记录 1 次失败, 实际 %d", c.Failed.Load())
	}
	if c.Closed.Load() != 1 {
		t.Fatalf("应当关掉 1 单, 实际 %d", c.Closed.Load())
	}
}

// TestSweeperConfigValidation 测试扫表配置校验
//
// 【功能点】验证不合理的参数组合在启动期就被拒绝, 而不是上线后才发现
// 【测试流程】
// 1. 缺少依赖应当报错
// 2. 各项时长与批量为 0 应当报错
func TestSweeperConfigValidation(t *testing.T) {
	f := newCloserFixture(t)
	lock, err := store.NewSweepLock(f.cli, testActivity.ID, testSweepLockTTL)
	if err != nil {
		t.Fatalf("创建 SweepLock 失败: %v", err)
	}
	good := SweeperConfig{
		ActivityID: 1, Interval: testSweepInterval,
		Batch: 10, Grace: testSweepGrace, LockTTL: testSweepLockTTL,
	}

	// 步骤 1
	if _, err := NewDBSweeper(nil, f.repo, lock, good, nil); err == nil {
		t.Fatal("缺少关单执行器应当报错")
	}
	if _, err := NewDBSweeper(f.closer, nil, lock, good, nil); err == nil {
		t.Fatal("缺少订单仓储应当报错")
	}
	if _, err := NewDBSweeper(f.closer, f.repo, nil, good, nil); err == nil {
		t.Fatal("缺少扫表锁应当报错")
	}

	// 步骤 2
	bads := map[string]SweeperConfig{
		"活动 id 非法":  {ActivityID: 0, Interval: testSweepInterval, Batch: 10, Grace: testSweepGrace, LockTTL: testSweepLockTTL},
		"间隔为 0":     {ActivityID: 1, Batch: 10, Grace: testSweepGrace, LockTTL: testSweepLockTTL},
		"批量为 0":     {ActivityID: 1, Interval: testSweepInterval, Grace: testSweepGrace, LockTTL: testSweepLockTTL},
		"宽限期为 0":    {ActivityID: 1, Interval: testSweepInterval, Batch: 10, LockTTL: testSweepLockTTL},
		"锁 TTL 为 0": {ActivityID: 1, Interval: testSweepInterval, Batch: 10, Grace: testSweepGrace},
	}
	for name, cfg := range bads {
		t.Run(name, func(t *testing.T) {
			if _, err := NewDBSweeper(f.closer, f.repo, lock, cfg, nil); err == nil {
				t.Fatalf("%s 应当报错", name)
			}
		})
	}
}

// TestSweepLockRejectsForeignRelease 测试锁不会被非持有者释放
//
// 【功能点】验证释放锁时校验持有者。本实例的锁可能已因超时被自动释放
// 并被别人抢到, 此时若直接 DEL 就会删掉别人的锁, 导致两个实例同时扫表
// 【测试流程】
// 1. 实例 A 抢到锁
// 2. 实例 B 抢锁失败, 随后调用 Release
// 3. 断言 A 的锁仍在, B 的 Release 是空操作
func TestSweepLockRejectsForeignRelease(t *testing.T) {
	f := newCloserFixture(t)
	ctx := context.Background()

	a, _ := store.NewSweepLock(f.cli, testActivity.ID, testSweepLockTTL)
	b, _ := store.NewSweepLock(f.cli, testActivity.ID, testSweepLockTTL)

	if ok, err := a.TryAcquire(ctx); err != nil || !ok {
		t.Fatalf("实例 A 应当抢到锁, ok=%v err=%v", ok, err)
	}
	if ok, err := b.TryAcquire(ctx); err != nil || ok {
		t.Fatalf("实例 B 不应抢到锁, ok=%v err=%v", ok, err)
	}
	if err := b.Release(ctx); err != nil {
		t.Fatalf("未持有锁时释放应当是空操作: %v", err)
	}

	// A 的锁必须还在
	if ok, err := b.TryAcquire(ctx); err != nil || ok {
		t.Fatal("B 的释放不得删掉 A 的锁, 否则两个实例会同时扫表")
	}
	if err := a.Release(ctx); err != nil {
		t.Fatalf("持有者释放失败: %v", err)
	}
	if ok, _ := b.TryAcquire(ctx); !ok {
		t.Fatal("A 释放后 B 应当能抢到")
	}
}

// expectCloseOrderFor 为指定订单号编排一次 CloseOrder 的 SQL 交互。
func (f *closerFixture) expectCloseOrderFor(orderNo, status string, expireAt time.Time, affected int64) {
	f.mock.ExpectBegin()
	rows := sqlmock.NewRows([]string{
		"order_no", "request_id", "activity_id", "user_id", "qty",
		"amount_fen", "status", "expire_at", "created_at",
	}).AddRow(orderNo, "req-"+orderNo, testActivity.ID, testUserID, 1,
		testActivity.PriceFen, status, expireAt, time.Now())
	f.mock.ExpectQuery("SELECT order_no").WithArgs(orderNo).WillReturnRows(rows)
	f.mock.ExpectExec("UPDATE t_order").WillReturnResult(sqlmock.NewResult(0, affected))

	if affected > 0 {
		f.mock.ExpectExec("UPDATE t_seckill_stock").WillReturnResult(sqlmock.NewResult(0, 1))
		f.mock.ExpectCommit()
		return
	}
	f.mock.ExpectRollback()
}
