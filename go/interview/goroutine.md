# goroutine 与调度面试题

> 调度模型的原理细节见 [GMP 调度模型](../gmp.md)，本文聚焦面试问法、goroutine 泄漏与并发控制这些工程问题。
> 和 Java 线程、其他协程库的对比见 [对比题](./compare.md)。

## 速查表

| 问题 | 一句话答案 |
|------|-----------|
| 和线程的区别 | 初始栈 2KB 可伸缩 vs 固定 2MB；用户态切换（几十 ns）vs 内核态切换（μs 级） |
| 能开多少个 | 十万～百万级取决于每个 goroutine 的栈和堆占用，瓶颈通常在内存和下游依赖，不在调度器 |
| 栈怎么增长 | 连续栈：不够时分配 2 倍新栈、**整体拷贝**、修正指针 |
| 会不会被抢占 | Go 1.14 起有基于信号的异步抢占，纯计算死循环也能被打断 |
| 泄漏怎么排查 | `pprof goroutine` 看数量和栈；Go 1.26 有实验性 `goroutineleak` profile |
| 怎么限流 | 带缓冲 channel 当信号量，或 `errgroup.SetLimit`，别自己造协程池 |

---

## 1. goroutine 为什么比线程"轻"？

| 维度 | 线程 | goroutine |
|------|------|-----------|
| 栈大小 | 固定 1～8MB（Linux 默认 8MB） | 初始 2KB，按需增长到上限（64 位默认 1GB） |
| 创建/销毁 | 系统调用，μs 级 | 用户态，几百 ns，且有 `gFree` 复用池 |
| 切换成本 | 内核态切换，保存全部寄存器 + TLB 影响，1～2μs | 只保存 PC/SP/DX 三个寄存器，几十 ns |
| 调度器 | 内核 CFS，抢占式 | 运行时 GMP，协作式 + 异步抢占 |
| 通信 | 共享内存 + 锁 | channel（也可用锁） |

**栈增长机制（morestack）**：
每个函数入口有编译器插入的栈检查代码，发现剩余空间不足就调用 [morestack](https://github.com/golang/go/blob/master/src/runtime/stack.go) → `newstack`：分配 2 倍大的新栈 → 把旧栈内容整体拷贝过去 → **调整栈上所有指针**（因为地址变了）→ 释放旧栈。这就是「连续栈」，Go 1.4 之前用的是「分段栈」，会有热点函数反复跨段的 "hot split" 问题。

栈也会**收缩**：GC 扫描时发现使用量小于 1/4 就把栈减半。

**追问：为什么栈拷贝时能正确修正指针？** 因为 Go 有精确的 GC 元信息，运行时知道栈上哪些位置是指针；同时 Go 不允许指针运算，指向栈的指针只可能来自栈本身，所以能全部找到并重定位。

---

## 2. goroutine 泄漏（生产环境最常见的并发问题）

**定义**：goroutine 永久阻塞、永远不会退出，它引用的内存也永远不会释放。表现是进程 goroutine 数和内存缓慢单调上涨。

**五种典型成因**：

```go
// ① 向无人接收的 channel 发送
func leak1() {
	ch := make(chan int) // 无缓冲
	go func() { ch <- 1 }() // 永久阻塞：没人接收
	// 函数返回，ch 不可达但 goroutine 还挂着
}

// ② 从无人发送的 channel 接收
func leak2() {
	ch := make(chan int)
	go func() { <-ch }() // 永久阻塞：没人发送也没人 close
}

// ③ 超时返回后，工作 goroutine 还在写无人读的 channel
func leak3() (int, error) {
	ch := make(chan int) // ← 罪魁祸首：无缓冲
	go func() {
		ch <- slowWork() // 主函数超时返回后，这里永久阻塞
	}()
	select {
	case v := <-ch:
		return v, nil
	case <-time.After(time.Second):
		return 0, errors.New("timeout") // 返回了，但 goroutine 还在
	}
}
// 修复：ch := make(chan int, 1)，让发送方无论如何都能写完退出

// ④ 忘了 cancel，或者子 goroutine 不监听 ctx.Done()
func leak4(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	_ = cancel // 没调用 cancel：timerCtx 会挂在父 context 上直到超时
	go func() {
		for { doWork() } // 不检查 ctx.Done()，取消信号来了也不退
	}()
}

// ⑤ WaitGroup 计数不匹配 → Wait 永久阻塞
wg.Add(1)
// 某个分支忘了 wg.Done()
wg.Wait() // 挂死
```

完整排查流程（确认是否泄漏、读栈、对比快照、Go 1.26 leak profile、按模式修）见 [goroutine 泄漏排查](../goroutine-leak.md)。

**排查手段**：

```bash
# 1. 线上开 pprof（注意鉴权，别裸奔在公网）
import _ "net/http/pprof"

# 2. 看 goroutine 总数和聚合栈
curl http://localhost:6060/debug/pprof/goroutine?debug=1
go tool pprof http://localhost:6060/debug/pprof/goroutine

# 3. debug=2 打印每个 goroutine 的完整栈和阻塞时长，直接定位到代码行
curl 'http://localhost:6060/debug/pprof/goroutine?debug=2' > g.txt

# 4. 指标监控：runtime.NumGoroutine() 打点，设置告警阈值
```

**Go 1.26 新增实验性 `goroutineleak` profile**（`GOEXPERIMENT=goroutineleakprofile`），由运行时直接识别「不可能再被唤醒」的 goroutine，比人工看栈快得多。

**测试兜底**：用 [go.uber.org/goleak](https://github.com/uber-go/goleak) 在单测里断言没有泄漏：

```go
func TestMain(m *testing.M) {
	goleak.VerifyTestMain(m)
}
```

**预防原则**：
1. **谁启动 goroutine，谁负责它的退出**，启动时就要想清楚退出条件。
2. 所有可能阻塞的 goroutine 都要接受 `context` 并 select `ctx.Done()`。
3. 「可能没人接收」的结果 channel 一律给**缓冲区 1**。
4. `cancel` 一定 `defer` 调用，哪怕已经正常结束。

---

## 3. 怎么控制并发数？

```go
// 方案 1：带缓冲 channel 当信号量（最简单，无依赖）
sem := make(chan struct{}, 10) // 最多 10 并发
var wg sync.WaitGroup
for _, task := range tasks {
	wg.Add(1)
	sem <- struct{}{}          // 获取令牌，满了就阻塞
	go func(t Task) {
		defer wg.Done()
		defer func() { <-sem }() // 归还令牌
		process(t)
	}(task)
}
wg.Wait()

// 方案 2：errgroup（推荐，自带并发上限 + 错误传播 + context 取消）
g, ctx := errgroup.WithContext(ctx)
g.SetLimit(10)
for _, task := range tasks {
	task := task
	g.Go(func() error {
		return process(ctx, task)
	})
}
if err := g.Wait(); err != nil { // 返回第一个非 nil 错误
	return err
}

// 方案 3：固定 worker 池（任务量极大、想复用 goroutine 时）
jobs := make(chan Task, 100)
for i := 0; i < 10; i++ {
	go func() {
		for t := range jobs { // channel 关闭后自动退出
			process(t)
		}
	}()
}
```

**追问：Go 需要协程池吗？**
大多数场景**不需要**。goroutine 创建成本已经很低（几百 ns），运行时还有复用池。真正需要限制的是「并发度」而不是「goroutine 数量」——为的是保护下游（数据库连接、第三方 API 限频）和控制内存峰值，用信号量就够了。只有在「每秒创建百万级 goroutine 且任务极短」的极端场景，池化才有意义（可参考 [ants](https://github.com/panjf2000/ants)）。

**追问：`errgroup.Wait` 返回后，其他 goroutine 一定结束了吗？** `Wait` 会等所有 `g.Go` 启动的 goroutine 返回，所以是的。但 `WithContext` 版本在首个错误发生时会 cancel ctx，其他任务需要自己监听 ctx 才会提前退出。

---

## 4. 调度相关的高频问答

**Q：什么时候会发生 goroutine 切换？**
- channel 收发阻塞、`select` 全阻塞
- 互斥锁竞争、`sync.WaitGroup.Wait`
- `time.Sleep`、网络 I/O（netpoller 挂起）
- 系统调用（阻塞超过 20μs 由 sysmon 抢走 P）
- `runtime.Gosched()` 主动让出
- GC 的 STW 阶段
- **异步抢占**：sysmon 发现某 G 连续运行超过 10ms，发 `SIGURG` 信号强制打断

**Q：Go 1.14 之前的死循环为什么会卡住 GC？**
老版本只有协作式抢占，靠函数调用时的栈检查插入调度点。`for {}` 这种没有函数调用的循环永远碰不到检查点，GC 等不到它进入安全点，就会全局卡死。1.14 起用信号做异步抢占解决了。

**Q：GOMAXPROCS 设成多少？**
默认是 CPU 逻辑核数。**Go 1.25 起运行时会感知 cgroup 的 CPU limit**，容器里不再需要手动引 [automaxprocs](https://github.com/uber-go/automaxprocs)（老版本必须引，否则 K8s 里限 2 核却按宿主机 64 核起调度，导致大量上下文切换和 GC 抖动）。

**Q：为什么 Go 不暴露 goroutine ID？**
官方立场是防止大家写出「goroutine 局部存储（TLS）」这类依赖，那会让代码难以推理、也让 goroutine 之间产生隐式耦合。需要传递请求级信息就用 `context`，见 [context](./context.md)。

**Q：main goroutine 退出会怎样？**
整个进程立刻退出，其他 goroutine 无论在做什么都被直接终止，defer 也不执行。所以要用 `WaitGroup` / channel / `signal.NotifyContext` 显式等待。

**Q：什么是 work stealing 和 hand off？**
简单说：本地队列空了就去别的 P 偷一半任务（work stealing）；G 陷入阻塞系统调用时把 P 交给别的 M 继续跑（hand off）。详见 [GMP 调度模型](../gmp.md)。

---

## 5. 优雅退出（写服务必问）

```go
// GracefulShutdown 启动 HTTP 服务并在收到退出信号时优雅关闭
//
// 执行流程：
// 1. 用 signal.NotifyContext 把 SIGINT/SIGTERM 转成 context 取消
// 2. 另起 goroutine 跑 ListenAndServe，主 goroutine 等信号
// 3. 收到信号后给一个有限的排空窗口，让在途请求跑完
// 4. 超时未完成则强制关闭，并释放数据库、MQ 等资源
func main() {
	// 1. 信号转 context
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	srv := &http.Server{Addr: ":8080", Handler: router}

	// 2. 后台启动服务
	go func() {
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatalf("listen: %v", err)
		}
	}()

	<-ctx.Done()
	log.Println("shutting down...")

	// 3. 排空窗口
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		log.Printf("forced shutdown: %v", err) // 4. 超时强关
	}

	// 4. 释放其他资源：消费者停止、连接池关闭、缓冲日志落盘
	consumer.Stop()
	db.Close()
}
```

**要点**：
- K8s 场景下要配合 `preStop` 钩子先 sleep 几秒，等 Service 的 endpoint 摘除完成再开始 shutdown，否则仍会有新流量打进来。
- `srv.Shutdown` 不会中断已建立的 WebSocket/长连接，需要自己维护连接集合逐个关闭。
- 消息队列消费者要先停止拉取、再等待在途消息处理完，否则会重复消费。

---

## 6. 数据竞争

```go
var counter int
for i := 0; i < 1000; i++ {
	go func() { counter++ }() // 读-改-写三步，不是原子操作
}
// 结果小于 1000，且每次不同
```

**检测**：`go test -race ./...`、`go run -race main.go`。原理是插桩记录每次内存访问的 goroutine 和 happens-before 关系（向量时钟），发现两个 goroutine 无同步地访问同一地址且至少一次是写，就报警。

**代价**：内存涨 5～10 倍、速度慢 2～20 倍，**只在测试和预发环境开**，别上生产。CI 里必须跑带 `-race` 的测试。

**修复方式**：`atomic.Int64`、`sync.Mutex`、或者干脆改成 channel 传递所有权。见 [sync 包](./sync.md)。

---

## 参考

- [GMP 调度模型（本仓库）](../gmp.md)
- [Go scheduler: Ms, Ps & Gs](https://medium.com/a-journey-with-go/go-g0-special-goroutine-8c778c6704d8)
- [runtime/proc.go 源码](https://github.com/golang/go/blob/master/src/runtime/proc.go)
- [uber-go/goleak](https://github.com/uber-go/goleak)
