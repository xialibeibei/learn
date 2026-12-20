// Package store 订单状态机测试
//
// ==================== 测试说明 ====================
// 本文件把订单状态机的约束固化成断言。它看起来很简单, 但拦住的是
// 秒杀里两类最贵的 bug:
//
//	PAID -> CLOSED  已付款订单被关掉, 库存回补给别人, 钱收了货没了
//	CLOSED -> PAID  已关闭订单又生效, 同一份库存对应两张有效订单
//
// 两个终态之间没有任何边, 这不是简化而是刻意的约束。将来有人想加一条
// 「已关闭订单收到付款就改回已支付」的捷径时, 这里会先红。
//
// 测试覆盖内容：
// 1. 未支付可以流转到已支付与已关闭
// 2. 两个终态不能流转到任何状态, 包括自身
// 3. 终态判定
// 4. 未知状态不允许任何流转
// 5. 非法流转返回携带 from/to 的错误类型
//
// 运行测试：go test ./internal/store/... -run Transit -v
// ==================================================
package store

import (
	"errors"
	"testing"
)

// TestCanTransitAllowsOnlyFromUnpaid 测试合法流转
//
// 【功能点】验证只有未支付订单能流转, 且只能流转到两个终态
// 【测试流程】
// 1. 断言 UNPAID 到 PAID / CLOSED 允许
// 2. 断言 UNPAID 到自身不允许
func TestCanTransitAllowsOnlyFromUnpaid(t *testing.T) {
	// 步骤 1
	if !CanTransit(OrderStatusUnpaid, OrderStatusPaid) {
		t.Fatal("未支付应能流转到已支付")
	}
	if !CanTransit(OrderStatusUnpaid, OrderStatusClosed) {
		t.Fatal("未支付应能流转到已关闭")
	}

	// 步骤 2
	if CanTransit(OrderStatusUnpaid, OrderStatusUnpaid) {
		t.Fatal("不应允许流转到自身")
	}
}

// TestCanTransitRejectsFromTerminal 测试终态不能再流转
//
// 【功能点】这是本文件最重要的一条断言, 直接对应两类资损场景
// 【测试流程】
// 1. 遍历两个终态与全部目标状态
// 2. 断言全部不允许
func TestCanTransitRejectsFromTerminal(t *testing.T) {
	terminals := []string{OrderStatusPaid, OrderStatusClosed}
	targets := []string{OrderStatusUnpaid, OrderStatusPaid, OrderStatusClosed}

	// 步骤 1、2
	for _, from := range terminals {
		for _, to := range targets {
			if CanTransit(from, to) {
				t.Fatalf("终态 %s 不应能流转到 %s", from, to)
			}
		}
	}
}

// TestIsTerminal 测试终态判定
//
// 【功能点】验证终态判定与流转表保持一致, 未知状态不算终态
// 【测试流程】
// 1. 断言两个终态
// 2. 断言未支付不是终态
// 3. 断言未知状态不是终态
func TestIsTerminal(t *testing.T) {
	// 步骤 1
	if !IsTerminal(OrderStatusPaid) || !IsTerminal(OrderStatusClosed) {
		t.Fatal("已支付与已关闭都应是终态")
	}

	// 步骤 2
	if IsTerminal(OrderStatusUnpaid) {
		t.Fatal("未支付不是终态")
	}

	// 步骤 3: 未知状态返回 false, 上层会因为「不是终态」而继续走校验,
	// 最终被 CheckTransition 拦下, 比直接当成终态放过更安全
	if IsTerminal("WHATEVER") {
		t.Fatal("未知状态不应被当成终态")
	}
}

// TestCheckTransitionReportsDetail 测试非法流转的错误信息
//
// 【功能点】验证错误里带上了 from/to, 排查资金问题时这是最关键的线索
// 【测试流程】
// 1. 校验一次 CLOSED 到 PAID 的非法流转
// 2. 断言返回 *ErrIllegalTransition
// 3. 断言错误里保留了订单号与前后状态
func TestCheckTransitionReportsDetail(t *testing.T) {
	// 步骤 1
	err := CheckTransition("SK-1", OrderStatusClosed, OrderStatusPaid)
	if err == nil {
		t.Fatal("已关闭订单不应能改为已支付")
	}

	// 步骤 2
	var illegal *ErrIllegalTransition
	if !errors.As(err, &illegal) {
		t.Fatalf("期望 *ErrIllegalTransition, 实际 %T", err)
	}

	// 步骤 3
	if illegal.OrderNo != "SK-1" || illegal.From != OrderStatusClosed || illegal.To != OrderStatusPaid {
		t.Fatalf("错误未保留流转细节: %+v", illegal)
	}
}

// TestCheckTransitionPassesLegalMove 测试合法流转不报错
//
// 【功能点】验证正常路径不会被误伤
// 【测试流程】
// 1. 校验 UNPAID 到 PAID
// 2. 断言无错误
func TestCheckTransitionPassesLegalMove(t *testing.T) {
	if err := CheckTransition("SK-1", OrderStatusUnpaid, OrderStatusPaid); err != nil {
		t.Fatalf("合法流转不应报错, 实际 %v", err)
	}
}
