// Package seckill 秒杀核心逻辑单元测试
//
// ==================== 测试说明 ====================
// 本文件覆盖秒杀服务中不依赖 MySQL / Redis 的纯逻辑部分, 可直接运行,
// 无需启动 docker-compose。
//
// 测试覆盖内容：
// 1. 本地售罄标记的置位、过期自动失效、手动清除
// 2. 本地售罄标记在并发读写下的安全性
// 3. 秒杀请求的参数校验规则
// 4. 错误到业务错误码/HTTP 状态/可重试标记的映射
// 5. 订单号生成的格式与唯一性
//
// 运行测试：go test ./internal/seckill/... -v
// ==================================================
package seckill

import (
	"errors"
	"fmt"
	"net/http"
	"sync"
	"testing"
	"time"

	"seckill-demo/internal/store"
)

// TestSoldOutFlag 测试本地售罄标记的基本行为
//
// 【功能点】验证售罄标记的置位、TTL 自动失效与手动清除
// 【测试流程】
// 1. 初始状态应为未售罄
// 2. 打上标记后应立即生效
// 3. 等待超过 TTL 后应自动失效, 避免库存回补后被误判为售罄
// 4. 手动 clear 后应立即失效
// 5. 传入非正数 TTL 时不应置位
func TestSoldOutFlag(t *testing.T) {
	var f soldOutFlag

	// 1. 初始状态
	if f.active() {
		t.Fatal("初始状态不应为售罄")
	}

	// 2. 打标后立即生效
	f.mark(200 * time.Millisecond)
	if !f.active() {
		t.Fatal("打标后应处于售罄状态")
	}

	// 3. 超过 TTL 后自动失效
	time.Sleep(250 * time.Millisecond)
	if f.active() {
		t.Fatal("超过 TTL 后售罄标记应自动失效, 否则库存回补后会被误判为售罄")
	}

	// 4. 手动清除
	f.mark(time.Minute)
	f.clear()
	if f.active() {
		t.Fatal("clear 之后售罄标记应立即失效")
	}

	// 5. 非法 TTL 不置位
	var f2 soldOutFlag
	f2.mark(0)
	if f2.active() {
		t.Fatal("TTL 为 0 时不应置位")
	}
	f2.mark(-time.Second)
	if f2.active() {
		t.Fatal("TTL 为负时不应置位")
	}
}

// TestSoldOutFlagConcurrent 测试售罄标记的并发安全性
//
// 【功能点】验证标记在多协程同时读写时不会 panic, 且最终状态正确
// 【测试流程】
// 1. 启动多个协程并发调用 mark / active / clear
// 2. 等待全部完成, 确认没有数据竞争导致的崩溃
// 3. 最后统一 clear, 确认状态为未售罄
func TestSoldOutFlagConcurrent(t *testing.T) {
	var f soldOutFlag
	var wg sync.WaitGroup

	const workers = 50
	wg.Add(workers * 3)

	// 1. 并发读写
	for i := 0; i < workers; i++ {
		go func() { defer wg.Done(); f.mark(50 * time.Millisecond) }()
		go func() { defer wg.Done(); _ = f.active() }()
		go func() { defer wg.Done(); f.clear() }()
	}

	// 2. 等待完成
	wg.Wait()

	// 3. 最终状态
	f.clear()
	if f.active() {
		t.Fatal("全部 clear 之后应为未售罄")
	}
}

// TestRequestValidate 测试秒杀请求的参数校验
//
// 【功能点】验证非法入参会被拦在最外层, 不消耗任何后端资源
// 【测试流程】
// 1. 构造合法请求, 确认校验通过
// 2. 逐一构造各类非法请求, 确认均返回 ErrInvalidParam
// 3. 确认 mode 为空时视为合法(由上层填默认值)
func TestRequestValidate(t *testing.T) {
	valid := Request{ActivityID: 1, UserID: 1, Qty: 1, RequestID: "req-1", Mode: ModeSafe}

	// 1. 合法请求
	if err := valid.validate(); err != nil {
		t.Fatalf("合法请求不应报错, 实际: %v", err)
	}

	// 2. 非法请求
	cases := []struct {
		name string
		req  Request
	}{
		{"活动 id 为 0", Request{ActivityID: 0, UserID: 1, Qty: 1, RequestID: "r"}},
		{"活动 id 为负", Request{ActivityID: -1, UserID: 1, Qty: 1, RequestID: "r"}},
		{"用户 id 为 0", Request{ActivityID: 1, UserID: 0, Qty: 1, RequestID: "r"}},
		{"数量为 0", Request{ActivityID: 1, UserID: 1, Qty: 0, RequestID: "r"}},
		{"数量为负", Request{ActivityID: 1, UserID: 1, Qty: -3, RequestID: "r"}},
		{"请求号为空", Request{ActivityID: 1, UserID: 1, Qty: 1, RequestID: ""}},
		{"请求号过长", Request{ActivityID: 1, UserID: 1, Qty: 1, RequestID: string(make([]byte, 65))}},
		{"未知模式", Request{ActivityID: 1, UserID: 1, Qty: 1, RequestID: "r", Mode: Mode("weird")}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := c.req.validate()
			if err == nil {
				t.Fatal("非法请求应当报错")
			}
			if !errors.Is(err, ErrInvalidParam) {
				t.Fatalf("应当返回 ErrInvalidParam, 实际: %v", err)
			}
		})
	}

	// 3. mode 为空视为合法
	empty := Request{ActivityID: 1, UserID: 1, Qty: 1, RequestID: "r"}
	if err := empty.validate(); err != nil {
		t.Fatalf("mode 为空应视为合法, 实际: %v", err)
	}
}

// TestDescribe 测试错误到对外错误码的映射
//
// 【功能点】验证每类错误都映射到正确的 HTTP 状态、业务码与可重试标记
// 【测试流程】
// 1. 逐一断言各业务错误的映射结果
// 2. 重点确认「售罄」不可重试, 而「处理中」可重试
// 3. 确认被 fmt.Errorf 包装过的错误仍能正确识别
// 4. 确认未知错误落到 INTERNAL_ERROR 且允许重试
func TestDescribe(t *testing.T) {
	// 1. 逐一断言
	cases := []struct {
		name      string
		err       error
		status    int
		code      string
		retryable bool
	}{
		{"无错误", nil, http.StatusOK, "OK", false},
		{"参数非法", ErrInvalidParam, http.StatusBadRequest, "INVALID_PARAM", false},
		{"活动未进行", ErrActivityNotRunning, http.StatusForbidden, "ACTIVITY_NOT_RUNNING", false},
		// 2. 售罄是终态, 不可重试; 处理中是中间态, 可重试
		{"已售罄", store.ErrSoldOut, http.StatusConflict, "SOLD_OUT", false},
		{"超限购", store.ErrUserLimitExceeded, http.StatusConflict, "USER_LIMIT_EXCEEDED", false},
		{"库存未初始化", store.ErrStockNotInit, http.StatusServiceUnavailable, "STOCK_NOT_INIT", false},
		{"处理中", ErrProcessing, http.StatusAccepted, "PROCESSING", true},
		{"未知错误", errors.New("boom"), http.StatusInternalServerError, "INTERNAL_ERROR", true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := Describe(c.err)
			if got.HTTPStatus != c.status {
				t.Errorf("HTTP 状态: 期望 %d, 实际 %d", c.status, got.HTTPStatus)
			}
			if got.Code != c.code {
				t.Errorf("错误码: 期望 %s, 实际 %s", c.code, got.Code)
			}
			if got.Retryable != c.retryable {
				t.Errorf("可重试标记: 期望 %v, 实际 %v", c.retryable, got.Retryable)
			}
		})
	}

	// 3. 包装过的错误仍能识别
	wrapped := fmt.Errorf("下单失败: %w", store.ErrSoldOut)
	if got := Describe(wrapped); got.Code != "SOLD_OUT" {
		t.Fatalf("包装后的错误应仍被识别为 SOLD_OUT, 实际 %s", got.Code)
	}

	// 4. 未知错误允许重试
	if got := Describe(errors.New("unexpected")); !got.Retryable {
		t.Fatal("未知错误应当允许客户端退避后重试")
	}
}

// TestNewOrderNo 测试订单号生成
//
// 【功能点】验证订单号长度可控且在同一毫秒内不易重复
// 【测试流程】
// 1. 生成一批订单号, 校验长度不超过数据库字段上限
// 2. 统计重复率, 确认随机部分确实生效
func TestNewOrderNo(t *testing.T) {
	const n = 1000
	seen := make(map[string]struct{}, n)
	now := time.Now()

	// 1. 长度校验
	for i := 0; i < n; i++ {
		no := newOrderNo(now)
		if len(no) == 0 || len(no) > 32 {
			t.Fatalf("订单号长度应在 1~32 之间, 实际 %d: %s", len(no), no)
		}
		seen[no] = struct{}{}
	}

	// 2. 重复率校验: 同一毫秒 + 6 位随机数, 1000 次生成不应大面积碰撞
	if len(seen) < n*9/10 {
		t.Fatalf("订单号重复过多, 期望至少 %d 个不同值, 实际 %d", n*9/10, len(seen))
	}
}
