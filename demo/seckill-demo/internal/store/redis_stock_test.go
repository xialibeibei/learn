// Package store Redis 预扣库存测试
//
// ==================== 测试说明 ====================
// 本文件用 miniredis(纯 Go 实现的内存版 Redis, 支持 Lua 脚本) 验证预扣与
// 回补两个 Lua 脚本的正确性, 无需启动真实 Redis 或 docker-compose。
//
// 测试覆盖内容：
// 1. 库存 key 不存在时必须 fail-close, 而不是当 0 处理或重新初始化
// 2. 正常预扣、扣到售罄、售罄后继续请求的返回值
// 3. 每人限购的拦截
// 4. 请求号幂等: 同一请求号不会重复扣减
// 5. 回补的幂等性: 重复回补不会凭空多出库存
// 6. 回补后同一请求号可以重新扣减(完整回滚语义)
// 7. 并发抢购下不超卖: 成功次数恰好等于库存数
//
// 运行测试：go test ./internal/store/... -v
// ==================================================
package store

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

// newTestStock 启动一个内存版 Redis 并返回待测组件, 测试结束自动清理。
func newTestStock(t *testing.T) (*RedisStock, *miniredis.Miniredis) {
	t.Helper()

	mr := miniredis.RunT(t)
	cli := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = cli.Close() })

	stock, err := NewRedisStock(cli)
	if err != nil {
		t.Fatalf("创建 RedisStock 失败: %v", err)
	}
	return stock, mr
}

// TestDeductStockNotInit 测试库存未初始化时必须拒绝
//
// 【功能点】验证库存 key 不存在时返回 ErrStockNotInit 而不是当成 0 或自动重建
// 【测试流程】
// 1. 不做任何预热, 直接发起预扣
// 2. 断言返回 ErrStockNotInit
// 3. 确认 Redis 中没有被脚本意外创建出库存 key
func TestDeductStockNotInit(t *testing.T) {
	stock, mr := newTestStock(t)
	ctx := context.Background()

	// 1. 未预热直接扣减
	_, err := stock.Deduct(ctx, 1, 1001, 1, 1, "req-1")

	// 2. 必须 fail-close
	if !errors.Is(err, ErrStockNotInit) {
		t.Fatalf("库存未初始化时应返回 ErrStockNotInit, 实际: %v", err)
	}

	// 3. 脚本不应自动创建库存 key, 否则 key 被淘汰后会重新卖一轮
	if mr.Exists(stockKey(1)) {
		t.Fatal("预扣脚本不应自动创建库存 key")
	}
}

// TestDeductNormalAndSoldOut 测试正常预扣与售罄
//
// 【功能点】验证扣减返回的剩余库存正确, 且扣完后返回 ErrSoldOut
// 【测试流程】
// 1. 预热 3 件库存
// 2. 连续扣 3 次, 校验每次返回的剩余库存依次为 2、1、0
// 3. 第 4 次扣减应返回 ErrSoldOut
// 4. 校验 Remain 返回 0
func TestDeductNormalAndSoldOut(t *testing.T) {
	stock, _ := newTestStock(t)
	ctx := context.Background()

	// 1. 预热
	if err := stock.Preheat(ctx, 1, 3); err != nil {
		t.Fatalf("预热失败: %v", err)
	}

	// 2. 连续扣减, 每个用户各买一件
	wants := []int64{2, 1, 0}
	for i, want := range wants {
		userID := int64(1000 + i)
		remain, err := stock.Deduct(ctx, 1, userID, 1, 1, requestIDOf(i))
		if err != nil {
			t.Fatalf("第 %d 次扣减失败: %v", i+1, err)
		}
		if remain != want {
			t.Fatalf("第 %d 次扣减后剩余库存: 期望 %d, 实际 %d", i+1, want, remain)
		}
	}

	// 3. 卖完之后
	if _, err := stock.Deduct(ctx, 1, 9999, 1, 1, "req-overflow"); !errors.Is(err, ErrSoldOut) {
		t.Fatalf("库存耗尽后应返回 ErrSoldOut, 实际: %v", err)
	}

	// 4. 剩余库存归零
	remain, err := stock.Remain(ctx, 1)
	if err != nil {
		t.Fatalf("查询剩余库存失败: %v", err)
	}
	if remain != 0 {
		t.Fatalf("剩余库存应为 0, 实际 %d", remain)
	}
}

// TestDeductUserLimit 测试每人限购
//
// 【功能点】验证同一用户超过限购数量时被拦截, 且不会扣减库存
// 【测试流程】
// 1. 预热 10 件, 限购 2 件
// 2. 同一用户先买 2 件(分两次), 均应成功
// 3. 第 3 次应返回 ErrUserLimitExceeded
// 4. 校验库存只被扣了 2 件, 失败的那次没有扣减
func TestDeductUserLimit(t *testing.T) {
	stock, _ := newTestStock(t)
	ctx := context.Background()

	// 1. 预热
	if err := stock.Preheat(ctx, 1, 10); err != nil {
		t.Fatalf("预热失败: %v", err)
	}

	// 2. 限购内的两次购买
	const userID int64 = 2001
	for i := 0; i < 2; i++ {
		if _, err := stock.Deduct(ctx, 1, userID, 1, 2, requestIDOf(i)); err != nil {
			t.Fatalf("限购内的第 %d 次购买不应失败: %v", i+1, err)
		}
	}

	// 3. 超出限购
	if _, err := stock.Deduct(ctx, 1, userID, 1, 2, "req-over-limit"); !errors.Is(err, ErrUserLimitExceeded) {
		t.Fatalf("超过限购时应返回 ErrUserLimitExceeded, 实际: %v", err)
	}

	// 4. 被拦截的请求不应扣减库存
	remain, err := stock.Remain(ctx, 1)
	if err != nil {
		t.Fatalf("查询剩余库存失败: %v", err)
	}
	if remain != 8 {
		t.Fatalf("剩余库存应为 8(只扣了 2 件), 实际 %d", remain)
	}
}

// TestDeductIdempotent 测试请求号幂等
//
// 【功能点】验证同一请求号重复提交不会重复扣减库存
// 【测试流程】
// 1. 预热 5 件
// 2. 用同一请求号连续扣两次
// 3. 第二次应返回 ErrDuplicateRequest
// 4. 校验库存只被扣了 1 件
func TestDeductIdempotent(t *testing.T) {
	stock, _ := newTestStock(t)
	ctx := context.Background()

	// 1. 预热
	if err := stock.Preheat(ctx, 1, 5); err != nil {
		t.Fatalf("预热失败: %v", err)
	}

	// 2. 首次扣减
	if _, err := stock.Deduct(ctx, 1, 3001, 1, 5, "req-same"); err != nil {
		t.Fatalf("首次扣减失败: %v", err)
	}

	// 3. 同一请求号重复提交
	if _, err := stock.Deduct(ctx, 1, 3001, 1, 5, "req-same"); !errors.Is(err, ErrDuplicateRequest) {
		t.Fatalf("重复请求应返回 ErrDuplicateRequest, 实际: %v", err)
	}

	// 4. 只扣一次
	remain, _ := stock.Remain(ctx, 1)
	if remain != 4 {
		t.Fatalf("重复请求不应重复扣减, 剩余库存期望 4, 实际 %d", remain)
	}
}

// TestRefundIdempotent 测试回补的幂等性
//
// 【功能点】验证重复回补不会凭空多出库存(重复回补等于超卖)
// 【测试流程】
// 1. 预热 5 件并扣掉 1 件
// 2. 第一次回补应返回 true, 库存恢复到 5
// 3. 第二次回补应返回 false, 库存仍为 5
// 4. 对从未扣减过的请求号回补, 应返回 false 且不改变库存
func TestRefundIdempotent(t *testing.T) {
	stock, _ := newTestStock(t)
	ctx := context.Background()

	// 1. 预热并扣减
	if err := stock.Preheat(ctx, 1, 5); err != nil {
		t.Fatalf("预热失败: %v", err)
	}
	if _, err := stock.Deduct(ctx, 1, 4001, 1, 5, "req-refund"); err != nil {
		t.Fatalf("扣减失败: %v", err)
	}

	// 2. 首次回补
	done, err := stock.Refund(ctx, 1, 4001, 1, "req-refund")
	if err != nil {
		t.Fatalf("回补失败: %v", err)
	}
	if !done {
		t.Fatal("首次回补应当真实执行")
	}
	if remain, _ := stock.Remain(ctx, 1); remain != 5 {
		t.Fatalf("回补后剩余库存应为 5, 实际 %d", remain)
	}

	// 3. 重复回补
	done, err = stock.Refund(ctx, 1, 4001, 1, "req-refund")
	if err != nil {
		t.Fatalf("重复回补不应报错: %v", err)
	}
	if done {
		t.Fatal("重复回补应当幂等命中, 不再执行")
	}
	if remain, _ := stock.Remain(ctx, 1); remain != 5 {
		t.Fatalf("重复回补不应增加库存, 期望 5, 实际 %d", remain)
	}

	// 4. 从未扣减过的请求号
	done, err = stock.Refund(ctx, 1, 4002, 1, "req-never-deducted")
	if err != nil {
		t.Fatalf("回补未知请求号不应报错: %v", err)
	}
	if done {
		t.Fatal("没扣减过的请求号不应被回补")
	}
	if remain, _ := stock.Remain(ctx, 1); remain != 5 {
		t.Fatalf("库存不应被凭空增加, 期望 5, 实际 %d", remain)
	}
}

// TestDeductAfterRefund 测试完整回滚后可重新扣减
//
// 【功能点】验证回补相当于完整回滚, 同一请求号之后可以重新发起
// 【测试流程】
// 1. 预热并用请求号 R 扣减一次
// 2. 回补该请求
// 3. 再次用请求号 R 扣减, 应当成功而不是被判为重复请求
// 4. 校验用户已购数量在回补后被正确扣回, 没有占用限购额度
func TestDeductAfterRefund(t *testing.T) {
	stock, _ := newTestStock(t)
	ctx := context.Background()

	// 1. 扣减
	if err := stock.Preheat(ctx, 1, 2); err != nil {
		t.Fatalf("预热失败: %v", err)
	}
	if _, err := stock.Deduct(ctx, 1, 5001, 1, 1, "req-retry"); err != nil {
		t.Fatalf("首次扣减失败: %v", err)
	}

	// 2. 回补
	if _, err := stock.Refund(ctx, 1, 5001, 1, "req-retry"); err != nil {
		t.Fatalf("回补失败: %v", err)
	}

	// 3. 同一请求号重新扣减
	remain, err := stock.Deduct(ctx, 1, 5001, 1, 1, "req-retry")
	if err != nil {
		t.Fatalf("完整回滚后应允许用同一请求号重新扣减, 实际: %v", err)
	}

	// 4. 限购额度已随回补释放, 因此这次扣减能通过限购校验
	if remain != 1 {
		t.Fatalf("重新扣减后剩余库存应为 1, 实际 %d", remain)
	}
}

// TestConcurrentDeductNoOversell 测试并发抢购不超卖
//
// 【功能点】验证 Lua 脚本的原子性: 大量并发下成功次数恰好等于库存数
// 【测试流程】
// 1. 预热 100 件库存
// 2. 起 1000 个协程各抢 1 件, 每个协程用独立用户与独立请求号
// 3. 统计成功与售罄次数, 成功数必须恰好等于 100
// 4. 校验剩余库存为 0 且未被扣成负数
func TestConcurrentDeductNoOversell(t *testing.T) {
	stock, _ := newTestStock(t)
	ctx := context.Background()

	const (
		total    int64 = 100
		requests       = 1000
	)

	// 1. 预热
	if err := stock.Preheat(ctx, 1, total); err != nil {
		t.Fatalf("预热失败: %v", err)
	}

	// 2. 并发抢购
	var success, soldOut, other atomic.Int64
	var wg sync.WaitGroup
	wg.Add(requests)
	for i := 0; i < requests; i++ {
		go func(i int) {
			defer wg.Done()
			_, err := stock.Deduct(ctx, 1, int64(10000+i), 1, 1, requestIDOf(i))
			switch {
			case err == nil:
				success.Add(1)
			case errors.Is(err, ErrSoldOut):
				soldOut.Add(1)
			default:
				other.Add(1)
			}
		}(i)
	}
	wg.Wait()

	// 3. 成功数必须精确等于库存数
	if got := success.Load(); got != total {
		t.Fatalf("成功下单数应恰好等于库存数 %d, 实际 %d(售罄 %d, 其他错误 %d)",
			total, got, soldOut.Load(), other.Load())
	}
	if got := other.Load(); got != 0 {
		t.Fatalf("不应出现非预期错误, 实际 %d 次", got)
	}

	// 4. 剩余库存归零且不为负
	remain, err := stock.Remain(ctx, 1)
	if err != nil {
		t.Fatalf("查询剩余库存失败: %v", err)
	}
	if remain != 0 {
		t.Fatalf("剩余库存应为 0, 实际 %d", remain)
	}
}

// requestIDOf 生成测试用的请求号。
func requestIDOf(i int) string {
	return "req-" + itoa(i)
}

// itoa 是不引入额外依赖的简易整数转字符串。
func itoa(i int) string {
	if i == 0 {
		return "0"
	}
	var buf [20]byte
	pos := len(buf)
	for i > 0 {
		pos--
		buf[pos] = byte('0' + i%10)
		i /= 10
	}
	return string(buf[pos:])
}
