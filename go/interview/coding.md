# 并发手写题

> 面试白板题集合。每题给出参考实现和考察点，重点不是背代码，而是能说清**为什么这么写、边界在哪、怎么退出**。

## 题目索引

| # | 题目 | 核心考点 |
|---|------|---------|
| 1 | 两个 goroutine 交替打印数字和字母 | channel 同步、退出条件 |
| 2 | 三个 goroutine 按序循环打印 | 环形信号传递 |
| 3 | 控制并发数并收集结果 | 信号量、errgroup、保序 |
| 4 | 协程池 | worker 复用、优雅关闭 |
| 5 | 令牌桶限流器 | 时间计算、原子性 |
| 6 | singleflight 合并重复请求 | 缓存击穿、WaitGroup |
| 7 | 生产者消费者 + 优雅退出 | 多生产者关闭、context |
| 8 | 用 channel 实现互斥锁和信号量 | channel 的阻塞语义 |
| 9 | 超时控制与结果丢弃 | goroutine 泄漏防范 |
| 10 | 并发安全的 LRU / 计数器 | 锁粒度、分片 |

---

## 1. 两个 goroutine 交替打印

**要求**：一个打印数字 1~26，一个打印字母 a~z，输出 `1a2b3c...26z`。

```go
func main() {
	number, letter := make(chan struct{}), make(chan struct{})
	done := make(chan struct{})

	go func() {
		for i := 1; i <= 26; i++ {
			<-number          // 等待轮到自己
			fmt.Print(i)
			letter <- struct{}{} // 交棒
		}
	}()

	go func() {
		defer close(done)
		for i := 'a'; i <= 'z'; i++ {
			<-letter
			fmt.Print(string(i))
			if i == 'z' {
				return       // 最后一棒不再交出去，否则对方永久阻塞
			}
			number <- struct{}{}
		}
	}()

	number <- struct{}{} // 发令
	<-done
}
```

**考察点**：
- 用两个无缓冲 channel 形成「乒乓」同步。
- **最后一轮必须打破循环**，否则最后一个 `number <- struct{}{}` 没人接收 → goroutine 泄漏 + 主协程死锁。
- 用 `done` 而不是 `time.Sleep` 等待结束。

**追问：能不能用一个 channel？** 可以用一个带 bool 值的 channel 或 `sync.Cond`，但两个 channel 的版本最直白。

---

## 2. 三个 goroutine 按序循环打印 A B C

```go
func main() {
	const rounds = 5
	n := 3
	chans := make([]chan struct{}, n)
	for i := range chans {
		chans[i] = make(chan struct{})
	}

	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			for r := 0; r < rounds; r++ {
				<-chans[idx]
				fmt.Printf("%c", 'A'+idx)
				if idx == n-1 && r == rounds-1 {
					return // 最后一轮的最后一个不再传递
				}
				chans[(idx+1)%n] <- struct{}{} // 传给下一个，形成环
			}
		}(i)
	}

	chans[0] <- struct{}{}
	wg.Wait()
}
```

**考察点**：环形信号传递的通用套路（N 个 channel 首尾相连），以及终止条件的处理。**这是第 1 题的推广形式，答出这个说明真的理解了而不是背的。**

---

## 3. 控制并发数并按顺序收集结果

```go
// FetchAll 并发拉取 urls，限制并发数为 limit，结果按输入顺序返回
//
// 执行流程：
// 1. 预分配与输入等长的结果切片，用下标写入天然保序，无需加锁
// 2. errgroup.SetLimit 控制并发上限，任一失败会 cancel ctx 让其他任务提前退出
// 3. Wait 返回第一个非 nil 错误
func FetchAll(ctx context.Context, urls []string, limit int) ([]string, error) {
	results := make([]string, len(urls))
	g, ctx := errgroup.WithContext(ctx)
	g.SetLimit(limit)

	for i, u := range urls {
		i, u := i, u // Go 1.22 起可省略
		g.Go(func() error {
			body, err := fetch(ctx, u)
			if err != nil {
				return fmt.Errorf("fetch %s: %w", u, err)
			}
			results[i] = body
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return nil, err
	}
	return results, nil
}
```

**不用 errgroup 的版本**（考察对基础原语的掌握）：

```go
sem := make(chan struct{}, limit)
var wg sync.WaitGroup
var mu sync.Mutex
var firstErr error

for i, u := range urls {
	wg.Add(1)
	sem <- struct{}{}
	go func(i int, u string) {
		defer wg.Done()
		defer func() { <-sem }()
		body, err := fetch(ctx, u)
		if err != nil {
			mu.Lock()
			if firstErr == nil { firstErr = err }
			mu.Unlock()
			return
		}
		results[i] = body // 下标不重叠，无需加锁
	}(i, u)
}
wg.Wait()
```

**考察点**：为什么下标写入不用加锁（内存不重叠 + `Wait` 建立 happens-before）；错误怎么收集；要不要「快速失败」。

---

## 4. 协程池

```go
// Pool 固定 worker 数量的协程池
//
// 设计要点：
// 1. worker 从同一个 jobs channel 取任务，天然实现负载均衡
// 2. 关闭 jobs channel 后 for range 自动退出，无需额外信号
// 3. 每个任务独立 recover，单个任务 panic 不会拖垮整个池
type Pool struct {
	jobs chan func()
	wg   sync.WaitGroup
	once sync.Once
}

func NewPool(workers, queueSize int) *Pool {
	p := &Pool{jobs: make(chan func(), queueSize)}
	p.wg.Add(workers)
	for i := 0; i < workers; i++ {
		go p.worker()
	}
	return p
}

func (p *Pool) worker() {
	defer p.wg.Done()
	for job := range p.jobs { // 2. channel 关闭即退出
		func() {
			defer func() { // 3. 单任务兜底
				if r := recover(); r != nil {
					log.Printf("pool job panic: %v\n%s", r, debug.Stack())
				}
			}()
			job()
		}()
	}
}

// Submit 提交任务，池已关闭时返回 false
func (p *Pool) Submit(ctx context.Context, job func()) bool {
	select {
	case p.jobs <- job:
		return true
	case <-ctx.Done(): // 队列满时不无限阻塞
		return false
	}
}

// Shutdown 停止接收新任务，等待存量任务执行完毕
func (p *Pool) Shutdown() {
	p.once.Do(func() { close(p.jobs) }) // Once 防止重复 close panic
	p.wg.Wait()
}
```

**考察点**：worker 退出机制、`Once` 保护 close、任务级 recover、提交时的背压处理。

**追问：为什么不用 `sync.Pool`？** 那是对象复用池，和协程池完全是两回事。
**追问：Go 真的需要协程池吗？** 见 [goroutine 面试题](./goroutine.md#3-怎么控制并发数)——大多数场景用信号量控制并发度就够了。

---

## 5. 令牌桶限流器

```go
// TokenBucket 令牌桶限流器
//
// 核心思路：不用定时器定期填桶（浪费 goroutine），而是在每次取令牌时
// 按"距上次填充的时间差 × 速率"惰性补充，O(1) 且无后台协程
type TokenBucket struct {
	mu       sync.Mutex
	capacity float64   // 桶容量（允许的突发量）
	tokens   float64   // 当前令牌数
	rate     float64   // 每秒生成的令牌数
	last     time.Time // 上次补充时间
}

func NewTokenBucket(rate, capacity float64) *TokenBucket {
	return &TokenBucket{capacity: capacity, tokens: capacity, rate: rate, last: time.Now()}
}

// Allow 尝试取一个令牌，成功返回 true
func (b *TokenBucket) Allow() bool {
	b.mu.Lock()
	defer b.mu.Unlock()

	now := time.Now()
	// 1. 按时间差惰性补充令牌，不超过桶容量
	b.tokens += now.Sub(b.last).Seconds() * b.rate
	if b.tokens > b.capacity {
		b.tokens = b.capacity
	}
	b.last = now

	// 2. 令牌不足则拒绝
	if b.tokens < 1 {
		return false
	}
	b.tokens--
	return true
}
```

**考察点**：
- **惰性补充**比后台 ticker 更优（无额外 goroutine、无精度损失）。
- 令牌桶 vs 漏桶：令牌桶**允许突发**（桶里攒着令牌），漏桶是恒定速率输出、削峰但不允许突发。
- 生产环境直接用 [golang.org/x/time/rate](https://pkg.go.dev/golang.org/x/time/rate)，它还支持 `Wait`（阻塞等待）和 `Reserve`（预约）。
- 分布式限流要靠 Redis + Lua 保证原子性，单机限流器只管本实例。

---

## 6. singleflight：合并重复请求

```go
// Group 把并发的相同 key 请求合并成一次真实调用，防止缓存击穿
//
// 执行流程：
// 1. 加锁检查是否已有同 key 的飞行中请求，有则挂到该请求上等待
// 2. 没有则创建 call，释放锁后执行真实函数（避免持锁做 I/O）
// 3. 完成后 Done 唤醒所有等待者，并从 map 中移除
type call struct {
	wg  sync.WaitGroup
	val any
	err error
}

type Group struct {
	mu sync.Mutex
	m  map[string]*call
}

func (g *Group) Do(key string, fn func() (any, error)) (any, error) {
	g.mu.Lock()
	if g.m == nil {
		g.m = make(map[string]*call)
	}
	// 1. 已有飞行中的相同请求
	if c, ok := g.m[key]; ok {
		g.mu.Unlock()
		c.wg.Wait()          // 等待首个请求完成
		return c.val, c.err  // 共享结果
	}
	// 2. 创建新的飞行请求
	c := new(call)
	c.wg.Add(1)
	g.m[key] = c
	g.mu.Unlock()

	c.val, c.err = fn() // 不持锁执行
	c.wg.Done()

	// 3. 清理
	g.mu.Lock()
	delete(g.m, key)
	g.mu.Unlock()

	return c.val, c.err
}
```

**考察点**：
- 这是 [golang.org/x/sync/singleflight](https://pkg.go.dev/golang.org/x/sync/singleflight) 的核心逻辑，**缓存击穿的标准解法**。
- 关键细节：**执行 `fn` 时不能持锁**，否则退化成串行。
- 已知缺陷：一个请求失败会导致所有等待者一起失败；官方版本提供 `DoChan` + 超时来缓解。
- 追问「和分布式锁的区别」：singleflight 只在**单实例内**合并，多实例仍会有 N 次穿透，两者常配合使用。

---

## 7. 生产者消费者 + 优雅退出

```go
// Pipeline 多生产者多消费者，支持优雅退出
//
// 关键设计：
// 1. 数据 channel 由"生产者全部结束"这个事件统一关闭，用独立的 WaitGroup 判定
// 2. 退出信号用 close(stop) 广播，生产者在 select 中同时监听发送和停止
// 3. 消费者靠 for range 自然退出，保证在途数据被处理完
func Run(ctx context.Context, producers, consumers int) {
	data := make(chan int, 100)
	var pwg, cwg sync.WaitGroup

	// 生产者
	for i := 0; i < producers; i++ {
		pwg.Add(1)
		go func(id int) {
			defer pwg.Done()
			for n := 0; ; n++ {
				select {
				case <-ctx.Done(): // 2. 收到取消信号，停止生产
					return
				case data <- id*1000 + n:
				}
			}
		}(i)
	}

	// 1. 所有生产者退出后关闭数据 channel
	go func() {
		pwg.Wait()
		close(data)
	}()

	// 消费者
	for i := 0; i < consumers; i++ {
		cwg.Add(1)
		go func() {
			defer cwg.Done()
			for v := range data { // 3. channel 关闭且排空后退出
				process(v)
			}
		}()
	}

	cwg.Wait() // 等所有在途数据处理完
}
```

**考察点**：**多生产者场景下谁来 close**。答案是「谁都不能单独 close，由一个额外的协程在 `pwg.Wait()` 之后统一 close」。这是最经典的错误来源——多个生产者各自 close 会 panic。

---

## 8. 用 channel 实现互斥锁和信号量

```go
// 互斥锁：容量为 1 的 channel
type ChanMutex chan struct{}

func NewChanMutex() ChanMutex { return make(chan struct{}, 1) }

func (m ChanMutex) Lock()    { m <- struct{}{} }
func (m ChanMutex) Unlock()  { <-m }

// 相比 sync.Mutex 的独门优势：可以尝试加锁 / 带超时加锁
func (m ChanMutex) TryLock() bool {
	select {
	case m <- struct{}{}:
		return true
	default:
		return false
	}
}

func (m ChanMutex) LockTimeout(d time.Duration) bool {
	select {
	case m <- struct{}{}:
		return true
	case <-time.After(d):
		return false
	}
}

// 信号量：容量为 N
type Semaphore chan struct{}

func (s Semaphore) Acquire(ctx context.Context) error {
	select {
	case s <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s Semaphore) Release() { <-s }
```

**考察点**：理解 channel 的阻塞语义足以表达锁。**追问「那为什么还要 sync.Mutex」**——channel 版本要经过调度器，性能差一个数量级；`sync.Mutex` 有自旋优化。但 channel 版本能做「超时加锁」和「select 组合」，`sync.Mutex` 在 Go 1.18 后才有 `TryLock`（且官方不建议用）。

生产环境用 [golang.org/x/sync/semaphore](https://pkg.go.dev/golang.org/x/sync/semaphore)，支持加权信号量。

---

## 9. 超时控制且不泄漏

```go
// DoWithTimeout 给不支持 context 的函数加超时
//
// 关键点：结果 channel 必须有缓冲，否则超时返回后工作 goroutine
// 会永久阻塞在发送上，造成 goroutine 泄漏
func DoWithTimeout[T any](ctx context.Context, d time.Duration, f func() (T, error)) (T, error) {
	type result struct {
		val T
		err error
	}
	ch := make(chan result, 1) // ← 缓冲 1 是防泄漏的关键

	go func() {
		val, err := f()
		ch <- result{val, err} // 无论有没有人接收都能写入并退出
	}()

	timer := time.NewTimer(d)
	defer timer.Stop()

	select {
	case r := <-ch:
		return r.val, r.err
	case <-timer.C:
		var zero T
		return zero, context.DeadlineExceeded
	case <-ctx.Done():
		var zero T
		return zero, ctx.Err()
	}
}
```

**考察点**：**缓冲 1 防泄漏**是最高频的追问点。同时要说明「这只是让调用方不等了，`f` 仍在后台消耗资源」——真正的取消必须由 `f` 自己支持 context。

---

## 10. 分片锁的并发计数器

```go
// ShardedCounter 分片计数器，降低高并发下的锁竞争
//
// 设计要点：
// 1. 按 goroutine 分散到不同分片，减少同一把锁的争抢
// 2. 每个分片独占一个缓存行（64 字节），避免 false sharing
// 3. Sum 需要遍历所有分片，读多写少场景不适用
type shard struct {
	v   atomic.Int64
	_   [56]byte // 填充到 64 字节，防伪共享
}

type ShardedCounter struct {
	shards []shard
}

func NewShardedCounter(n int) *ShardedCounter {
	return &ShardedCounter{shards: make([]shard, n)}
}

func (c *ShardedCounter) Inc() {
	// 用廉价的随机源选分片（math/rand/v2 的 Uint32 无锁）
	// 标准库内部会用 runtime_procPin 拿 P 的编号，用户代码取不到
	idx := int(rand.Uint32()) % len(c.shards)
	c.shards[idx].v.Add(1)
}

func (c *ShardedCounter) Sum() int64 {
	var total int64
	for i := range c.shards {
		total += c.shards[i].v.Load()
	}
	return total // 非快照：统计期间的并发写可能被部分计入
}
```

**考察点**：
- **伪共享（false sharing）**：多个核心修改同一缓存行上的不同变量，会反复触发缓存行失效，性能可能比加锁还差。填充到 64 字节是标准解法。
- 分片计数器牺牲「读的一致性」换「写的并发度」，适合埋点、QPS 统计这类容忍误差的场景。
- 追问「怎么拿到当前 P 的编号」——标准库内部用 `runtime_procPin`，用户代码拿不到，只能用随机数或 goroutine 本地的伪随机源近似。

---

## 附：面试白板题的答题套路

1. **先问清边界**：数据量多大？要不要保序？失败怎么处理？允许阻塞多久？
2. **先说思路再写代码**，边写边讲关键行的意图。
3. **主动指出退出条件和泄漏风险**——面试官最想听的就是这个。
4. 写完**自己找 bug**：channel 谁关？锁会不会漏放？panic 会不会传播？超时后资源怎么办？
5. 说明**生产环境会用现成的什么库**（errgroup、x/time/rate、singleflight），既展示手写能力也展示工程判断。

---

## 参考

- [Go Concurrency Patterns（Rob Pike 演讲）](https://go.dev/talks/2012/concurrency.slide)
- [Advanced Go Concurrency Patterns](https://go.dev/blog/io2013-talk-concurrency)
- [golang.org/x/sync](https://pkg.go.dev/golang.org/x/sync)
