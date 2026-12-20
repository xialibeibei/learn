// Package payment 支付渠道与回调验签测试
//
// ==================== 测试说明 ====================
// 本文件验证支付渠道抽象与回调验签这两块「地基」。它们的正确性直接决定
// 上层业务能不能相信自己拿到的支付状态。
//
// 两条最关键的不变式:
//  1. 渠道侧「关闭」与「支付」互斥。关闭成功之后必须收不到钱, 否则本地
//     关单回补库存就是在制造异常单。
//  2. 验签必须挡住任何字段的篡改。金额字段尤其重要, 少了这层校验,
//     一分钱就能买走一台手机。
//
// 测试用 miniredis 模拟渠道存储, 不需要任何外部依赖。
//
// 测试覆盖内容：
// 1. 签名与验签的正反用例, 含逐字段篡改
// 2. 空签名、非法十六进制签名被拒绝
// 3. 密钥过短在构造期即被拦下
// 4. 渠道收款后可查到成功状态与交易号
// 5. 渠道关闭后不能再收款
// 6. 已收款的交易不能被关闭
// 7. 渠道不可用时查单与关单都返回 ErrChannelUnavailable
// 8. 查无此单返回 NOT_FOUND 而不是报错
// 9. 重复收款保持幂等, 交易号不变
// 10. 渠道状态的 Paid / Settled 语义
//
// 运行测试：go test ./internal/payment/... -v
// ==================================================
package payment

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

// testSecret 是测试用的验签密钥, 长度满足 16 位下限。
const testSecret = "test-secret-0123456789"

// newTestGateway 组装一个基于 miniredis 的模拟渠道。
func newTestGateway(t *testing.T) *MockGateway {
	t.Helper()

	mr := miniredis.RunT(t)
	cli := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = cli.Close() })

	gw, err := NewMockGateway(cli, time.Hour)
	if err != nil {
		t.Fatalf("创建模拟渠道失败: %v", err)
	}
	return gw
}

// newTestNotify 构造一条已签名的回调。
func newTestNotify(t *testing.T, s *Signer) *Notify {
	t.Helper()

	n := &Notify{
		OrderNo:        "SK-PAY-1",
		ChannelTradeNo: "MOCK-1",
		AmountFen:      9900,
		Status:         string(ChannelSuccess),
		TimestampMilli: time.Now().UnixMilli(),
	}
	n.Sign = s.Sign(n)
	return n
}

// TestSignerVerifyAcceptsValidSign 测试合法签名通过验签
//
// 【功能点】验证签名与验签在同一份数据上自洽
// 【测试流程】
// 1. 构造签名器
// 2. 对回调签名
// 3. 验签应通过
func TestSignerVerifyAcceptsValidSign(t *testing.T) {
	// 步骤 1
	s, err := NewSigner(testSecret)
	if err != nil {
		t.Fatalf("创建签名器失败: %v", err)
	}

	// 步骤 2、3
	n := newTestNotify(t, s)
	if err := s.Verify(n); err != nil {
		t.Fatalf("合法签名必须通过验签, 实际 %v", err)
	}
}

// TestSignerRejectsTamperedFields 测试任何字段被篡改都验签失败
//
// 【功能点】验证参与签名的每一个字段都真的参与了签名
// 【测试流程】
// 1. 逐个字段构造篡改用例
// 2. 每个用例都基于合法回调改一个字段
// 3. 断言验签全部失败
func TestSignerRejectsTamperedFields(t *testing.T) {
	s, err := NewSigner(testSecret)
	if err != nil {
		t.Fatalf("创建签名器失败: %v", err)
	}

	// 步骤 1: 篡改金额是最有实际危害的一种, 必须单独覆盖
	cases := []struct {
		name   string
		tamper func(n *Notify)
	}{
		{"篡改金额", func(n *Notify) { n.AmountFen = 1 }},
		{"篡改订单号", func(n *Notify) { n.OrderNo = "SK-OTHER" }},
		{"篡改交易号", func(n *Notify) { n.ChannelTradeNo = "MOCK-2" }},
		{"篡改状态", func(n *Notify) { n.Status = string(ChannelClosed) }},
		{"篡改时间戳", func(n *Notify) { n.TimestampMilli += 1000 }},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			// 步骤 2
			n := newTestNotify(t, s)
			c.tamper(n)

			// 步骤 3
			if err := s.Verify(n); !errors.Is(err, ErrInvalidSign) {
				t.Fatalf("%s 后必须验签失败, 实际 %v", c.name, err)
			}
		})
	}
}

// TestSignerRejectsMalformedSign 测试空签名与非法签名被拒绝
//
// 【功能点】验证异常签名格式不会让验签逻辑崩溃或误放行
// 【测试流程】
// 1. 空签名
// 2. 非十六进制字符串
// 3. 长度正确但内容错误的签名
func TestSignerRejectsMalformedSign(t *testing.T) {
	s, err := NewSigner(testSecret)
	if err != nil {
		t.Fatalf("创建签名器失败: %v", err)
	}

	cases := map[string]string{
		"空签名":    "",
		"非十六进制":  "zzzz",
		"长度对内容错": "00112233445566778899aabbccddeeff00112233445566778899aabbccddeeff",
	}
	for name, sign := range cases {
		t.Run(name, func(t *testing.T) {
			n := newTestNotify(t, s)
			n.Sign = sign
			if err := s.Verify(n); !errors.Is(err, ErrInvalidSign) {
				t.Fatalf("%s 必须验签失败, 实际 %v", name, err)
			}
		})
	}
}

// TestNewSignerRejectsShortSecret 测试过短密钥在构造期被拦下
//
// 【功能点】验证弱密钥不会带到运行期才暴露
// 【测试流程】
// 1. 用 15 位密钥构造签名器
// 2. 断言返回错误
func TestNewSignerRejectsShortSecret(t *testing.T) {
	if _, err := NewSigner("123456789012345"); err == nil {
		t.Fatal("过短的密钥必须被拒绝")
	}
}

// TestMockGatewayPayThenQuery 测试渠道收款后可查到成功状态
//
// 【功能点】验证收款与查单的基本闭环
// 【测试流程】
// 1. 在渠道侧收款
// 2. 查单
// 3. 断言状态、金额、交易号一致
func TestMockGatewayPayThenQuery(t *testing.T) {
	gw := newTestGateway(t)
	ctx := context.Background()

	// 步骤 1
	paid, err := gw.Pay(ctx, "SK-1", 9900)
	if err != nil {
		t.Fatalf("模拟收款失败: %v", err)
	}

	// 步骤 2
	q, err := gw.Query(ctx, "SK-1")
	if err != nil {
		t.Fatalf("查单失败: %v", err)
	}

	// 步骤 3
	if !q.Status.Paid() {
		t.Fatalf("收款后必须查到已支付, 实际 %s", q.Status)
	}
	if q.AmountFen != 9900 {
		t.Fatalf("金额不一致, 期望 9900, 实际 %d", q.AmountFen)
	}
	if q.ChannelTradeNo != paid.ChannelTradeNo {
		t.Fatalf("交易号不一致, 期望 %s, 实际 %s", paid.ChannelTradeNo, q.ChannelTradeNo)
	}
}

// TestMockGatewayCloseBlocksPay 测试渠道关闭后不能再收款
//
// 【功能点】验证「关闭成功即不再收款」这条本地关单赖以成立的前提
// 【测试流程】
// 1. 关闭交易
// 2. 尝试收款
// 3. 断言被拒绝且状态仍为已关闭
func TestMockGatewayCloseBlocksPay(t *testing.T) {
	gw := newTestGateway(t)
	ctx := context.Background()

	// 步骤 1
	if err := gw.CloseTrade(ctx, "SK-2"); err != nil {
		t.Fatalf("关闭交易失败: %v", err)
	}

	// 步骤 2
	_, err := gw.Pay(ctx, "SK-2", 9900)

	// 步骤 3
	if !errors.Is(err, ErrTradeClosed) {
		t.Fatalf("已关闭的交易必须拒绝收款, 实际 %v", err)
	}
	q, err := gw.Query(ctx, "SK-2")
	if err != nil {
		t.Fatalf("查单失败: %v", err)
	}
	if q.Status != ChannelClosed {
		t.Fatalf("状态必须仍为已关闭, 实际 %s", q.Status)
	}
}

// TestMockGatewayPayBlocksClose 测试已收款的交易不能被关闭
//
// 【功能点】验证关单与付款的竞态在渠道侧被正确裁决
// 【测试流程】
// 1. 先收款
// 2. 再尝试关闭
// 3. 断言返回 ErrTradeAlreadyPaid 且状态仍为已支付
func TestMockGatewayPayBlocksClose(t *testing.T) {
	gw := newTestGateway(t)
	ctx := context.Background()

	// 步骤 1
	if _, err := gw.Pay(ctx, "SK-3", 9900); err != nil {
		t.Fatalf("模拟收款失败: %v", err)
	}

	// 步骤 2
	err := gw.CloseTrade(ctx, "SK-3")

	// 步骤 3
	if !errors.Is(err, ErrTradeAlreadyPaid) {
		t.Fatalf("已支付的交易必须拒绝关闭, 实际 %v", err)
	}
	q, qerr := gw.Query(ctx, "SK-3")
	if qerr != nil {
		t.Fatalf("查单失败: %v", qerr)
	}
	if !q.Status.Paid() {
		t.Fatalf("状态必须仍为已支付, 实际 %s", q.Status)
	}
}

// TestMockGatewayRepeatPayIsIdempotent 测试重复收款保持幂等
//
// 【功能点】验证重复收款不会生成第二个交易号
// 【测试流程】
// 1. 连续收款两次
// 2. 断言两次返回的交易号一致
func TestMockGatewayRepeatPayIsIdempotent(t *testing.T) {
	gw := newTestGateway(t)
	ctx := context.Background()

	// 步骤 1
	first, err := gw.Pay(ctx, "SK-4", 100)
	if err != nil {
		t.Fatalf("首次收款失败: %v", err)
	}
	second, err := gw.Pay(ctx, "SK-4", 100)
	if err != nil {
		t.Fatalf("重复收款失败: %v", err)
	}

	// 步骤 2
	if first.ChannelTradeNo != second.ChannelTradeNo {
		t.Fatalf("重复收款必须返回同一交易号, 期望 %s, 实际 %s",
			first.ChannelTradeNo, second.ChannelTradeNo)
	}
}

// TestMockGatewayUnavailable 测试渠道不可用时查单与关单都报错
//
// 【功能点】验证「查不通」被明确表达为 ErrChannelUnavailable,
// 而不是被降级成「未支付」—— 后者会让上层误关已付款的订单
// 【测试流程】
// 1. 置渠道不可用
// 2. 查单应返回 ErrChannelUnavailable
// 3. 关单应返回 ErrChannelUnavailable
// 4. 恢复后查单正常
func TestMockGatewayUnavailable(t *testing.T) {
	gw := newTestGateway(t)
	ctx := context.Background()

	// 步骤 1
	gw.SetUnavailable(true)
	if !gw.Unavailable() {
		t.Fatal("渠道应处于不可用状态")
	}

	// 步骤 2
	if _, err := gw.Query(ctx, "SK-5"); !errors.Is(err, ErrChannelUnavailable) {
		t.Fatalf("查单必须返回渠道不可用, 实际 %v", err)
	}

	// 步骤 3
	if err := gw.CloseTrade(ctx, "SK-5"); !errors.Is(err, ErrChannelUnavailable) {
		t.Fatalf("关单必须返回渠道不可用, 实际 %v", err)
	}

	// 步骤 4
	gw.SetUnavailable(false)
	q, err := gw.Query(ctx, "SK-5")
	if err != nil {
		t.Fatalf("恢复后查单失败: %v", err)
	}
	if q.Status != ChannelNotFound {
		t.Fatalf("从未支付过的单应为 NOT_FOUND, 实际 %s", q.Status)
	}
}

// TestChannelStatusSemantics 测试渠道状态的语义判断
//
// 【功能点】验证只有 CLOSED 算终态。NOTPAY 与 NOT_FOUND 都不算 ——
// 前者用户可能正停在收银台, 后者用户只是还没发起支付, 都随时可能付成功
// 【测试流程】
// 1. 逐个状态断言 Paid
// 2. 逐个状态断言 Settled
func TestChannelStatusSemantics(t *testing.T) {
	cases := []struct {
		status  ChannelStatus
		paid    bool
		settled bool
	}{
		{ChannelSuccess, true, false},
		{ChannelNotPay, false, false},
		{ChannelClosed, false, true},
		{ChannelNotFound, false, false},
	}

	for _, c := range cases {
		// 步骤 1
		if got := c.status.Paid(); got != c.paid {
			t.Fatalf("%s.Paid() 期望 %v, 实际 %v", c.status, c.paid, got)
		}
		// 步骤 2
		if got := c.status.Settled(); got != c.settled {
			t.Fatalf("%s.Settled() 期望 %v, 实际 %v", c.status, c.settled, got)
		}
	}
}
