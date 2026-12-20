# sync 包与锁面试题

> 覆盖 Mutex 的两种模式、RWMutex 的写优先、WaitGroup/Once/Pool/Map 的实现要点，以及原子操作与内存模型。

## 速查表

| 类型 | 关键点 |
|------|--------|
| `Mutex` | 正常模式（吞吐优先）+ 饥饿模式（公平优先，等待 >1ms 触发）；不可重入 |
| `RWMutex` | 写优先，写者等待时新读者会被阻塞；不可重入、不能升级 |
| `WaitGroup` | `Add` 必须在 `Wait` 前；不可拷贝；Go 1.25 起有 `wg.Go` |
| `Once` | 双重检查 + 互斥；`f` panic 也算执行过 |
| `Pool` | P 本地缓存 + victim cache，对象最多活过 2 个 GC 周期 |
| `Map` | Go 1.24 起换成 HashTrieMap；适合读多写少 / key 稳定 |
| `atomic` | Go 1.19 起用 `atomic.Int64` 这类结构体，别再用裸函数 |

---

## 1. sync.Mutex 的两种模式

```go
type Mutex struct {
	state int32  // 位域：bit0 已加锁 | bit1 有被唤醒者 | bit2 饥饿模式 | 高 29 位 等待者数量
	sema  uint32 // 信号量，用于挂起/唤醒
}
```

**正常模式（normal）**：
- 新来的 goroutine 会先**自旋**几次（最多 4 次，且要求多核、有其他任务可跑），自旋期间锁被释放就直接抢到。
- 新来的和被唤醒的等待者一起竞争。新来的正在 CPU 上运行，**通常会赢**，被唤醒者可能反复抢不到。
- 优点：减少上下文切换，吞吐高。缺点：尾延迟可能很差。

**饥饿模式（starvation）**：
- 某个等待者**等待超过 1ms** 就切到饥饿模式。
- 解锁时**直接把锁交给队首等待者**（handoff），新来的不自旋、不抢锁，直接排队尾。
- 当队首等待者拿到锁后发现「自己是最后一个」或「等待时间 < 1ms」，切回正常模式。

这套设计是「吞吐」和「公平」的折中：既避免了严格 FIFO 带来的大量上下文切换，又保证不会有 goroutine 被无限饿死。

**高频追问**：

**Q：Mutex 是可重入的吗？**
不是。同一 goroutine 连续两次 `Lock` 会死锁。原因：Go 不暴露 goroutine ID，运行时无法识别"是不是同一个持有者"；更本质的原因是可重入锁会鼓励糟糕的设计（在持锁时调用未知代码）。
**变通**：把加锁的公开方法和不加锁的私有方法分开：

```go
func (s *Store) Get(k string) V {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.get(k) // 内部方法不加锁
}
func (s *Store) get(k string) V { return s.m[k] } // 调用者负责持锁
```

**Q：可以在 A goroutine Lock、B goroutine Unlock 吗？**
可以，Mutex 不记录持有者。但这是极易出错的用法，正常不要这么写。

**Q：Unlock 一个未加锁的 Mutex？**
`fatal error: sync: unlock of unlocked mutex`，不可 recover。

**Q：Mutex 能被拷贝吗？**
不能。拷贝会把「已加锁」状态一起复制，导致两个锁互不感知。`go vet` 的 copylocks 检查会报错，所以含 Mutex 的结构体的方法**必须用指针接收者**。

---

## 2. sync.RWMutex

```go
type RWMutex struct {
	w           Mutex        // 写者之间互斥
	writerSem   uint32
	readerSem   uint32
	readerCount atomic.Int32 // 正数=活跃读者数；为负表示有写者在等/持锁
	readerWait  atomic.Int32 // 写者需要等待的读者数
}
```

**写锁流程**：先抢 `w`（排斥其他写者）→ 把 `readerCount` 减去 `rwmutexMaxReaders`（`1<<30`）变成负数，**新读者一律阻塞** → 等待存量读者退出（`readerWait` 归零）。

**核心结论：写优先**。写者一旦开始等待，后来的读者必须排在它后面，避免读者源源不断导致写者饿死。

**三个致命坑**：

```go
// ❌ 1. 不能升级：RLock 后再 Lock 必死锁
mu.RLock()
mu.Lock()   // 死锁：Lock 要等所有读者退出，包括自己

// ❌ 2. 读锁递归 + 写者等待 = 死锁
func (s *S) A() { s.mu.RLock(); defer s.mu.RUnlock(); s.B() }
func (s *S) B() { s.mu.RLock(); defer s.mu.RUnlock(); }
// 若 A 持读锁期间有写者插队等待，B 的 RLock 会被阻塞 → A 永不释放 → 死锁

// ❌ 3. 读锁里修改数据
mu.RLock()
m["k"] = v  // 多个读者同时写 → data race
mu.RUnlock()
```

**Q：什么时候 RWMutex 比 Mutex 快？**
只有在「读操作占绝对多数**且每次读耗时较长**」时才划算。RWMutex 的 `RLock` 本身有原子操作和更复杂的状态机，读临界区很短（比如只读一个 map）时，它可能比 Mutex 还慢。**先用 Mutex，压测证明有瓶颈再换。**

---

## 3. sync.WaitGroup

```go
var wg sync.WaitGroup
for _, t := range tasks {
	wg.Add(1)              // 必须在 go 之前调用
	go func(t Task) {
		defer wg.Done()    // defer 保证 panic 时也能减一
		process(t)
	}(t)
}
wg.Wait()

// Go 1.25 起的简写，自动 Add/Done
var wg sync.WaitGroup
for _, t := range tasks {
	wg.Go(func() { process(t) })
}
wg.Wait()
```

**实现**：一个 64 位状态字（高 32 位计数器 + 低 32 位等待者数）+ 信号量。`Add` 让计数器归零时唤醒所有等待者；计数器变负数直接 panic。

**四个坑**：
1. `Add` 写在 goroutine **内部** → `Wait` 可能在 `Add` 之前执行完，提前返回。
2. `Add(n)` 和 `Done()` 次数不匹配 → 少了永久阻塞，多了 panic。
3. **不能拷贝**（传参要用 `*sync.WaitGroup`），`go vet` 会检查。
4. `Wait` 返回后才能复用同一个 WaitGroup 做下一轮，不能与上一轮的 `Add` 并发。

**追问：需要收集错误怎么办？** 用 [errgroup](https://pkg.go.dev/golang.org/x/sync/errgroup)，见 [goroutine](./goroutine.md#3-怎么控制并发数)。

---

## 4. sync.Once

```go
type Once struct {
	done atomic.Uint32
	m    Mutex
}

func (o *Once) Do(f func()) {
	if o.done.Load() == 0 { // 快路径：原子读，无锁
		o.doSlow(f)
	}
}

func (o *Once) doSlow(f func()) {
	o.m.Lock()
	defer o.m.Unlock()
	if o.done.Load() == 0 { // 双重检查
		defer o.done.Store(1) // 注意：defer，f panic 也算"已执行"
		f()
	}
}
```

**要点**：
- `done` 放在结构体第一个字段，是为了让快路径的内联和寻址更高效。
- `f` **panic 了也不会重试**，后续 `Do` 直接返回。需要重试的初始化不要用 Once。
- `Do` 会**等待**首次执行完成才返回，所以「拿到返回值时初始化一定完成了」。

**Go 1.21 起的三个便捷函数**：

```go
var getConfig = sync.OnceValue(func() *Config { return loadConfig() })
cfg := getConfig() // 首次加载，之后直接返回缓存

var initDB = sync.OnceValues(func() (*sql.DB, error) { return sql.Open(...) })
db, err := initDB()

cleanup := sync.OnceFunc(func() { file.Close() })
```

---

## 5. sync.Pool

```go
var bufPool = sync.Pool{
	New: func() any { return new(bytes.Buffer) },
}

func handle(data []byte) string {
	buf := bufPool.Get().(*bytes.Buffer)
	buf.Reset()                // 关键：拿出来先重置
	defer bufPool.Put(buf)
	buf.Write(data)
	return buf.String()
}
```

**实现要点**：
- 每个 P 有本地 `private`（只有自己能用，无锁）+ `shared`（双端队列，其他 P 可从尾部偷）。所以 Get/Put 在大多数情况下**无锁**。
- **GC 时清理**：每轮 GC 把 `local` 移到 `victim`，把上一轮的 `victim` 丢掉。所以对象最多活过两个 GC 周期，Pool **不能当连接池用**。
- 没有容量上限、没有过期策略、Get 到的对象状态未知。

**使用红线**：
1. **Put 之前必须 Reset**，否则会读到上次的脏数据（安全漏洞的常见来源）。
2. **不要放大小差异悬殊的对象**。放进去一个 10MB 的 buffer，会一直占着直到 GC 清理。标准库的做法是超过阈值就不放回：

```go
if buf.Cap() > 64*1024 { return } // 太大的不复用，直接丢给 GC
bufPool.Put(buf)
```
3. Pool 里的对象如果含指针，GC 仍要扫描它们。
4. 只在 pprof 证明「分配是瓶颈」时才引入，它会让代码变复杂。

**典型收益场景**：JSON 序列化缓冲、HTTP 请求上下文对象、protobuf 消息。`fmt`、`encoding/json`、`net/http` 内部都在用。

---

## 6. sync.Map

```go
var m sync.Map
m.Store("k", 1)
v, ok := m.Load("k")
v, loaded := m.LoadOrStore("k", 2)  // 存在则返回旧值
m.Delete("k")
v, loaded := m.LoadAndDelete("k")
m.Range(func(k, v any) bool { return true }) // 返回 false 停止；不是快照，遍历中的修改可见性无保证
m.Clear()                                    // Go 1.23+
```

**旧实现（≤1.23）**：read（原子读，无锁）+ dirty（加锁）双 map。读命中 read 时完全无锁；miss 次数达到 dirty 大小时把 dirty 提升为 read。删除用 `expunged` 墓碑标记。缺点是写多时反复重建 dirty，开销很大。

**新实现（≥1.24）**：换成 **HashTrieMap**（并发哈希前缀树），写入只锁住局部子树，写多场景性能大幅改善。

**什么时候用 sync.Map？** 官方文档说明的两个场景：
1. key 写入一次、读取多次（缓存类）
2. 多个 goroutine 操作**不相交的 key 集合**

其他情况用 `RWMutex + map` 通常更好，而且类型安全（sync.Map 的 key/value 都是 `any`，有装箱开销且丢失编译期检查）。

---

## 7. atomic 与内存模型

```go
// Go 1.19+ 推荐的类型化写法（自带 noCopy，且不会用错对齐）
var counter atomic.Int64
counter.Add(1)
counter.Load()
counter.CompareAndSwap(old, new)

var cfg atomic.Pointer[Config] // 泛型指针，无需 unsafe
cfg.Store(&Config{})
c := cfg.Load()

// 老写法：32 位平台上要求 64 位变量 8 字节对齐，容易踩坑
var n int64
atomic.AddInt64(&n, 1)
```

**Q：atomic 和 Mutex 怎么选？**
atomic 只能保证**单个变量**的单次操作原子，适合计数器、标志位、指针替换。涉及多个变量或复合逻辑（读-判断-写）必须用锁。性能上 atomic 快一个数量级（无系统调用、无调度）。

**Q：什么是 CAS 的 ABA 问题？**
值从 A 变成 B 又变回 A，CAS 会误以为"没变过"。Go 里用无锁链表时会遇到；解法是加版本号，或者干脆用锁。

**Q：`atomic.Value` 有什么限制？**
存进去的必须始终是**同一个具体类型**，换类型会 panic；不能存 nil。Go 1.19 后优先用 `atomic.Pointer[T]`。

**Go 内存模型的核心保证**：
- 单 goroutine 内按程序顺序（编译器/CPU 可重排，但结果等价）
- `go` 语句 happens-before 新 goroutine 开始执行
- goroutine 结束**不保证** happens-before 任何事件（所以必须用 WaitGroup/channel 同步）
- channel、Mutex、Once、atomic 都提供明确的 happens-before 边

**关键推论**：**没有同步的并发读写就是未定义行为**，哪怕你觉得"只是读一个 bool 应该没事"——编译器可能把它优化到寄存器里，永远读不到新值。

---

## 8. sync.Cond

```go
c := sync.NewCond(&sync.Mutex{})

// 等待方
c.L.Lock()
for !condition() {  // 必须用 for 不能用 if：可能被虚假唤醒，或条件又被改回去
	c.Wait()        // 原子地：释放锁 + 挂起；被唤醒后重新加锁
}
// 使用资源
c.L.Unlock()

// 通知方
c.L.Lock()
changeCondition()
c.L.Unlock()
c.Signal()    // 唤醒一个；Broadcast() 唤醒全部
```

用于「等待某个条件成立」且 channel 表达不方便的场景（比如需要 Broadcast 但又要反复触发）。实际项目里出现频率很低，多数场景用 channel 更清晰。**面试问到时重点答"为什么 Wait 必须写在 for 循环里"**。

---

## 9. 死锁

**四个必要条件**：互斥、持有并等待、不可剥夺、循环等待。

**Go 里的典型形态**：

```go
// ① 锁顺序不一致
go func() { a.Lock(); b.Lock() }()
go func() { b.Lock(); a.Lock() }()

// ② 忘记 Unlock（提前 return）→ 一律用 defer
// ③ channel 双向等待
// ④ WaitGroup 计数没归零
```

**检测**：
- 运行时只能检测「所有 goroutine 都睡着」的全局死锁（`fatal error: all goroutines are asleep - deadlock!`），部分 goroutine 死锁检测不到。
- 线上排查：`curl /debug/pprof/goroutine?debug=2` 看有没有一堆 goroutine 卡在 `sync.runtime_SemacquireMutex`；或 `kill -QUIT <pid>` 直接 dump 全部栈。
- 打开 `-race` 也能发现部分锁顺序问题。

**预防**：
1. **全局统一加锁顺序**（比如按对象地址或 ID 排序后加锁）
2. 持锁期间**不调用外部/回调代码**，不做 I/O
3. 缩小临界区，`defer Unlock` 之外还要警惕大函数里的长临界区
4. 能用 channel 表达所有权转移时，优先用 channel

---

## 参考

- [The Go Memory Model](https://go.dev/ref/mem)
- [sync 包源码](https://github.com/golang/go/tree/master/src/sync)
- [golang.org/x/sync](https://pkg.go.dev/golang.org/x/sync)（errgroup、semaphore、singleflight）
