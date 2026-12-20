// Package singleflight 实现同 key 并发请求的合并。
//
// 自研而不是直接用 golang.org/x/sync/singleflight, 是为了把两件事讲清楚:
//
//  1. 它的作用域是**单个进程**。L1 过期瞬间, 本进程内同一个 key 的 N 个并发请求
//     会被合并成 1 次回源; 但 M 个实例同时过期时, 打到 L2/DB 的仍然是 M 次。
//     跨进程的回源收敛还得靠 L2 层的互斥重建或逻辑过期。
//  2. 合并的是「回源」而不是「读缓存」。等待者拿到的是同一份结果, 因此结果必须
//     被当作只读数据使用。
package singleflight

import (
	"sync"
	"sync/atomic"
)

// call 是一次进行中的调用。
type call struct {
	wg  sync.WaitGroup
	val any
	err error
}

// Group 按 key 合并并发调用。零值可用。
type Group struct {
	mu sync.Mutex
	m  map[string]*call

	// merged 统计被合并掉的请求数, 即「省下来的回源次数」
	merged atomic.Int64
}

// Do 执行 fn, 同一 key 的并发调用只会有一个真正执行, 其余等待其结果。
//
// 完整流程:
//  1. 已有同 key 的调用在进行中 -> 等待并复用它的结果, shared 返回 true
//  2. 否则登记本次调用, 执行 fn
//  3. fn 返回后唤醒所有等待者, 并把自己从登记表里摘掉
//
// fn 内部 panic 会被转换成 error 返回给所有等待者, 避免一个 panic 顺着
// 等待链把整个进程带走。
func (g *Group) Do(key string, fn func() (any, error)) (val any, err error, shared bool) {
	g.mu.Lock()
	if g.m == nil {
		g.m = make(map[string]*call)
	}
	if c, ok := g.m[key]; ok {
		g.mu.Unlock()
		g.merged.Add(1)
		c.wg.Wait()
		return c.val, c.err, true
	}
	c := new(call)
	c.wg.Add(1)
	g.m[key] = c
	g.mu.Unlock()

	func() {
		defer func() {
			if r := recover(); r != nil {
				c.err = &PanicError{Value: r}
			}
		}()
		c.val, c.err = fn()
	}()

	c.wg.Done()

	g.mu.Lock()
	// 只在仍然是自己时删除: Forget 之后可能已经有新的调用占位
	if cur, ok := g.m[key]; ok && cur == c {
		delete(g.m, key)
	}
	g.mu.Unlock()

	return c.val, c.err, false
}

// Forget 让后续调用不再等待当前进行中的调用。
//
// 用于「回源明显卡住, 不希望新请求继续挂在上面」的场景。
func (g *Group) Forget(key string) {
	g.mu.Lock()
	delete(g.m, key)
	g.mu.Unlock()
}

// Merged 返回被合并掉的请求总数。
func (g *Group) Merged() int64 { return g.merged.Load() }

// Inflight 返回当前进行中的调用数。
func (g *Group) Inflight() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return len(g.m)
}

// PanicError 包装 fn 内部的 panic。
type PanicError struct {
	Value any
}

// Error 实现 error 接口。
func (e *PanicError) Error() string {
	return "回源函数 panic"
}
