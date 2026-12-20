// Package singleflight 并发回源合并测试
//
// ==================== 测试说明 ====================
// singleflight 用于把「同一个 key 的并发回源」合并成一次，是缓存击穿的进程内解法。
// 本文件验证合并语义、错误传播与异常兜底。
//
// 测试覆盖内容：
// 1. 并发同 key 只执行一次，其余等待复用结果
// 2. 不同 key 之间互不影响
// 3. 错误会传播给所有等待者
// 4. Forget 后新请求不再复用进行中的调用
// 5. 回源函数 panic 时转成 error，不把进程带走
// 6. Merged / Inflight 统计
//
// 运行测试：go test -race ./internal/singleflight/...
// ==================================================
package singleflight

import (
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestDoMergesConcurrentCalls 测试并发合并
//
// 【功能点】验证同一 key 的 N 个并发调用只触发一次真正的回源
// 【测试流程】
// 1. 起 50 个协程同时请求同一个 key，回源函数固定耗时 50ms
// 2. 等待全部返回
// 3. 校验回源只执行了 1 次，且所有调用拿到相同结果
// 4. 校验被合并的次数为 49
func TestDoMergesConcurrentCalls(t *testing.T) {
	var g Group
	var calls atomic.Int64

	const n = 50
	var wg sync.WaitGroup
	results := make([]string, n)
	start := make(chan struct{})

	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			v, err, _ := g.Do("k1", func() (any, error) {
				calls.Add(1)
				time.Sleep(50 * time.Millisecond)
				return "v1", nil
			})
			if err != nil {
				t.Errorf("不该返回错误: %v", err)
				return
			}
			results[i] = v.(string)
		}(i)
	}
	close(start)
	wg.Wait()

	if got := calls.Load(); got != 1 {
		t.Fatalf("回源应只执行 1 次, 实际 %d 次", got)
	}
	for i, r := range results {
		if r != "v1" {
			t.Fatalf("第 %d 个调用结果异常: %q", i, r)
		}
	}
	if merged := g.Merged(); merged != n-1 {
		t.Fatalf("被合并次数应为 %d, 实际 %d", n-1, merged)
	}
	if g.Inflight() != 0 {
		t.Fatalf("调用结束后不该有进行中的调用, 实际 %d", g.Inflight())
	}
}

// TestDoDifferentKeys 测试不同 key 互不影响
//
// 【功能点】验证合并只发生在同一 key 内部
// 【测试流程】
// 1. 并发请求 10 个不同 key
// 2. 校验回源执行了 10 次，一次都没被合并
func TestDoDifferentKeys(t *testing.T) {
	var g Group
	var calls atomic.Int64

	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			key := string(rune('a' + i))
			_, _, _ = g.Do(key, func() (any, error) {
				calls.Add(1)
				return key, nil
			})
		}(i)
	}
	wg.Wait()

	if got := calls.Load(); got != 10 {
		t.Fatalf("不同 key 不该被合并, 应执行 10 次, 实际 %d", got)
	}
}

// TestDoPropagatesError 测试错误传播
//
// 【功能点】验证回源失败时所有等待者都拿到同一个错误
// 【测试流程】
// 1. 起 10 个协程请求同一 key，回源固定返回错误
// 2. 校验每个调用都收到该错误
func TestDoPropagatesError(t *testing.T) {
	var g Group
	wantErr := errors.New("回源失败")

	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err, _ := g.Do("k1", func() (any, error) {
				time.Sleep(20 * time.Millisecond)
				return nil, wantErr
			})
			if !errors.Is(err, wantErr) {
				t.Errorf("期望拿到回源错误, 实际 %v", err)
			}
		}()
	}
	wg.Wait()
}

// TestForget 测试 Forget 语义
//
// 【功能点】验证 Forget 之后的新请求会重新发起回源，而不是继续等待旧调用
// 【测试流程】
// 1. 发起一个耗时回源
// 2. 在它返回前调用 Forget
// 3. 再发起同 key 请求，应触发第二次回源
func TestForget(t *testing.T) {
	var g Group
	var calls atomic.Int64
	released := make(chan struct{})

	go func() {
		_, _, _ = g.Do("k1", func() (any, error) {
			calls.Add(1)
			<-released
			return "v1", nil
		})
	}()

	// 等第一个调用登记完成
	for g.Inflight() == 0 {
		time.Sleep(time.Millisecond)
	}
	g.Forget("k1")

	_, _, shared := g.Do("k1", func() (any, error) {
		calls.Add(1)
		return "v2", nil
	})
	close(released)

	if shared {
		t.Fatal("Forget 之后不该复用旧调用的结果")
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("应发生 2 次回源, 实际 %d", got)
	}
}

// TestPanicRecovered 测试 panic 兜底
//
// 【功能点】验证回源函数 panic 时被转成 error，不会顺着等待链把进程带走
// 【测试流程】
// 1. 回源函数直接 panic
// 2. 校验调用方拿到 PanicError 而不是崩溃
func TestPanicRecovered(t *testing.T) {
	var g Group
	_, err, _ := g.Do("k1", func() (any, error) {
		panic("boom")
	})

	var pe *PanicError
	if !errors.As(err, &pe) {
		t.Fatalf("panic 应被转换成 PanicError, 实际 %v", err)
	}
	if pe.Value != "boom" {
		t.Fatalf("panic 值应被保留, 实际 %v", pe.Value)
	}
}
