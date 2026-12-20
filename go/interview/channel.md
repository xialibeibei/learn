# channel 面试题

> 基础用法见 [Channel 基础](../chan/base.md)、[读写已关闭的 channel](../chan/write_or_read_a_closed_chan.md)。
> 本文聚焦底层实现、select 机制和「优雅关闭」这类工程题。

## 速查表

| 操作 | nil channel | 已关闭 channel | 正常 channel |
|------|------------|---------------|-------------|
| 发送 | 永久阻塞 | **panic** | 阻塞或成功 |
| 接收 | 永久阻塞 | 立即返回零值，`ok=false` | 阻塞或成功 |
| close | **panic** | **panic** | 成功 |

| 问题 | 一句话答案 |
|------|-----------|
| 底层结构 | `hchan`：环形缓冲区 + 发送/接收等待队列 + 互斥锁 |
| 无锁吗 | 不是，内部有 `mutex`；但唤醒时可直接内存拷贝，跳过缓冲区 |
| 谁负责 close | 发送方；多发送方时用额外的 stop channel + `sync.Once` |
| select 多个就绪 | **伪随机**挑一个，防止饥饿 |
| 为什么无缓冲 channel 能同步 | 发送和接收必须配对完成，天然形成 happens-before |

---

## 1. 底层结构

```go
// runtime/chan.go
type hchan struct {
	qcount   uint           // 缓冲区中的元素个数
	dataqsiz uint           // 缓冲区容量
	buf      unsafe.Pointer // 环形缓冲区
	elemsize uint16
	closed   uint32
	elemtype *_type
	sendx    uint   // 发送位置（环形队列写指针）
	recvx    uint   // 接收位置（读指针）
	recvq    waitq  // 因接收而阻塞的 goroutine 队列（sudog 链表）
	sendq    waitq  // 因发送而阻塞的 goroutine 队列
	lock     mutex
}
```

**发送流程**（[chansend](https://github.com/golang/go/blob/master/src/runtime/chan.go)）：
1. channel 为 nil → 永久阻塞（`gopark`）
2. 加锁；已关闭 → panic
3. `recvq` 里有等待的接收者 → **直接把数据拷贝到接收者的栈上**，唤醒它，跳过缓冲区（这是重要优化，少一次拷贝）
4. 缓冲区没满 → 写入 `buf[sendx]`，`sendx++`
5. 否则把当前 g 包装成 `sudog` 挂到 `sendq`，`gopark` 挂起

**接收流程**（`chanrecv`）对称：优先从 `sendq` 直接取（有缓冲时是「取缓冲区队头 + 把阻塞的发送者数据补到队尾」），其次读缓冲区，最后挂起。

**关闭流程**（`closechan`）：置 `closed=1`，唤醒 `recvq` 中所有接收者（拿到零值 + `ok=false`），唤醒 `sendq` 中所有发送者（**它们会 panic**）。

---

## 2. 关闭 channel 的原则

**两条铁律**：
1. **不要在接收方关闭 channel**，也不要在有多个发送方时关闭。
2. **只有发送方知道"没有更多数据了"**。

```go
// ✅ 单发送方多接收方：发送方 close，接收方 for range 自动退出
func producer(out chan<- int) {
	defer close(out)
	for i := 0; i < 10; i++ {
		out <- i
	}
}

// ✅ 多发送方：不关闭数据 channel，用独立的 stop channel 广播
type Pipeline struct {
	data chan int
	stop chan struct{}
	once sync.Once
}

func (p *Pipeline) Stop() {
	p.once.Do(func() { close(p.stop) }) // Once 保证只 close 一次
}

func (p *Pipeline) Send(v int) bool {
	select {
	case p.data <- v:
		return true
	case <-p.stop: // 已停止，放弃发送而不是阻塞
		return false
	}
}
```

**为什么 close 用来广播？** 关闭 channel 会唤醒**所有**等待者，是 Go 里最标准的一对多广播机制（`context.Done()` 就是这么实现的）。

**怎么安全地判断 channel 是否已关闭？**
没有官方 API。`v, ok := <-ch` 会消费一个元素，不能纯粹用来"检查"。工程上的答案是**通过设计规避**：用独立的 done channel 表示状态，而不是去探测数据 channel。

---

## 3. select 的机制

```go
select {
case v := <-ch1:
case ch2 <- 1:
case <-time.After(time.Second):
default:              // 有 default 就永不阻塞
}
```

**执行规则**：
1. 所有 case 的 channel 表达式和发送值**都会先求值一次**（注意副作用）。
2. 打乱 case 顺序（`fastrandn` 生成随机轮询序列），逐个检查是否就绪。
3. 有就绪的 → 随机选一个执行（**多个就绪时不是从上到下，别写出依赖顺序的代码**）。
4. 都没就绪且有 `default` → 执行 default。
5. 都没就绪且无 default → 把 g 挂到所有 channel 的等待队列，任一就绪则被唤醒，同时从其他队列摘除。
6. `select {}`（空 select）→ 永久阻塞，触发 deadlock 检测。

**编译期优化**：0 个 case → 直接 `block()`；1 个 case → 退化成普通收发；1 个 case + default → 退化成非阻塞收发（`selectnbrecv`）。

**nil channel 的妙用：动态禁用分支**

```go
// 两条流合并，某条结束后置 nil，避免它就绪后疯狂返回零值空转
func merge(a, b <-chan int) <-chan int {
	out := make(chan int)
	go func() {
		defer close(out)
		for a != nil || b != nil {
			select {
			case v, ok := <-a:
				if !ok {
					a = nil // 关键：禁用该分支
					continue
				}
				out <- v
			case v, ok := <-b:
				if !ok {
					b = nil
					continue
				}
				out <- v
			}
		}
	}()
	return out
}
```

**`time.After` 在循环里的坑**：

```go
// ❌ 每轮都创建一个 Timer，1 分钟的定时器要 1 分钟后才被 GC，高频循环会堆积
for {
	select {
	case v := <-ch:
	case <-time.After(time.Minute):
	}
}

// ✅ 复用 Timer
timer := time.NewTimer(time.Minute)
defer timer.Stop()
for {
	select {
	case v := <-ch:
		if !timer.Stop() {
			<-timer.C // 排空，避免下次立即触发
		}
		timer.Reset(time.Minute)
	case <-timer.C:
		timer.Reset(time.Minute)
	}
}
```
Go 1.23 起 Timer/Ticker 的 GC 行为改善了（未 Stop 的 Timer 也能被回收，channel 改为无缓冲），但**复用仍然是更好的写法**。

---

## 4. 无缓冲 vs 有缓冲

| | 无缓冲 | 有缓冲 |
|---|--------|--------|
| 语义 | 同步「交接」，发送方等到接收方拿走才返回 | 异步，缓冲未满即可返回 |
| 用途 | 强同步、握手、保证对方已处理 | 削峰、解耦生产消费速度 |
| 容量选择 | — | 按「允许积压多少」定，不是越大越好 |

```go
// 无缓冲 = 一次同步交接
done := make(chan struct{})
go func() { work(); done <- struct{}{} }()
<-done // 确保 work 完成

// 有缓冲：容量 1 常用于"不阻塞地上报一次结果"
result := make(chan int, 1) // 即使调用方超时不收，发送方也能写完退出
```

**缓冲区大小怎么定？** 缓冲的本质是「允许生产者领先消费者多少」。设得过大会掩盖背压问题——队列满了本该让上游降速，结果全堆在内存里，最终 OOM。**默认从 0 或 1 开始，有明确的削峰需求再调大**。

---

## 5. channel 与内存模型

Go 内存模型对 channel 的保证（面试可背）：
1. **对 channel 的发送操作 happens-before 对应的接收操作完成**。
2. **channel 的关闭 happens-before 接收到零值**（因关闭而返回）。
3. **无缓冲 channel 的接收 happens-before 对应的发送完成**（注意方向，这条是无缓冲独有的）。
4. 容量为 C 的 channel，第 k 次接收 happens-before 第 k+C 次发送完成。

推论：channel 传递数据时不需要额外加锁保护数据本身，因为传递行为已经建立了同步关系。这就是 "Do not communicate by sharing memory; instead, share memory by communicating" 的实现基础。

---

## 6. 常用模式

```go
// ① 超时控制
select {
case res := <-ch:
	return res, nil
case <-ctx.Done():
	return nil, ctx.Err()
}

// ② 信号量 / 限流
sem := make(chan struct{}, 3)
sem <- struct{}{}
defer func() { <-sem }()

// ③ pipeline
func gen(nums ...int) <-chan int {
	out := make(chan int)
	go func() { defer close(out); for _, n := range nums { out <- n } }()
	return out
}
func sq(in <-chan int) <-chan int {
	out := make(chan int)
	go func() { defer close(out); for n := range in { out <- n * n } }()
	return out
}
// for v := range sq(gen(1,2,3)) {}

// ④ orDone：把"任一 channel 关闭"合成一个信号
func orDone(chans ...<-chan struct{}) <-chan struct{} {
	switch len(chans) {
	case 0:
		return nil
	case 1:
		return chans[0]
	}
	out := make(chan struct{})
	go func() {
		defer close(out)
		select {
		case <-chans[0]:
		case <-chans[1]:
		case <-orDone(chans[2:]...):
		}
	}()
	return out
}

// ⑤ 单元素 channel 当互斥锁（能用但没必要，仅作理解）
lock := make(chan struct{}, 1)
lock <- struct{}{}   // Lock
<-lock               // Unlock
```

---

## 7. 高频小题

**Q：channel 是并发安全的吗？** 是，内部有 mutex。但「channel 里传的指针指向的数据」不受保护，多个 goroutine 拿到同一个指针照样会 race。

**Q：channel 会引起 goroutine 泄漏吗？** 会，是最主要的成因，见 [goroutine 泄漏](./goroutine.md#2-goroutine-泄漏生产环境最常见的并发问题)。

**Q：`for range ch` 什么时候退出？** channel 被关闭且缓冲区排空后。不关闭就是死循环等待。

**Q：`len(ch)` 和 `cap(ch)` 是什么？** 当前缓冲元素数和缓冲容量。**不要用 `len(ch) > 0` 判断"有数据"再去读**，中间有竞态窗口，用 select + default。

**Q：channel 传大结构体好吗？** 每次收发都是值拷贝。大对象建议传指针，但要明确所有权移交（发出去之后发送方不能再改），否则就是隐蔽的 data race。

**Q：channel 和锁怎么选？**
- 传递数据所有权、编排流程、超时/取消 → channel
- 保护共享状态、简单计数器、缓存 → 锁 / atomic（更快更直白）
官方建议：「用最自然表达问题的那个」，不要迷信 channel。

**Q：如何实现一个可以关闭多次不 panic 的 channel？**

```go
type SafeChan struct {
	ch     chan struct{}
	once   sync.Once
}

func (s *SafeChan) Close() { s.once.Do(func() { close(s.ch) }) }
```
（用 `sync.Once` 而不是先判断 `closed` 标记位，后者有竞态。）

---

## 参考

- [Channel 基础（本仓库）](../chan/base.md)
- [Go Memory Model](https://go.dev/ref/mem)
- [runtime/chan.go 源码](https://github.com/golang/go/blob/master/src/runtime/chan.go)
- [Go Concurrency Patterns: Pipelines](https://go.dev/blog/pipelines)
