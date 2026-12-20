# goroutine 泄漏排查

面向「goroutine 数持续上涨 / 内存跟着涨 / 服务越跑越慢」时的定位路径。先确认是不是泄漏，再抓栈定位阻塞点，最后对照常见模式修退出条件。

相关交叉阅读：

| 方向 | 文档 |
|------|------|
| 面试问法与成因速览 | [interview/goroutine.md](interview/goroutine.md) |
| channel 关闭与阻塞语义 | [chan/base.md](chan/base.md)、[interview/channel.md](interview/channel.md) |
| context 取消传播 | [interview/context.md](interview/context.md) |
| 内存 / GC | [memory.md](memory.md)、[gc.md](gc.md)、[interview/gc-and-memory.md](interview/gc-and-memory.md) |
| 通用线上排查 | [troubleshooting.md](../troubleshooting.md) |
| pprof 用法 | [interview/performance.md](interview/performance.md) |

---

## 1. 先判断：是不是泄漏

泄漏的精确定义：**某个 goroutine 已经不可能再被唤醒，或业务上永远不会走到退出路径，但它仍占着栈、堆引用和调度器槽位**。

不是所有「数量高」都是泄漏：

| 现象 | 更可能是 | 怎么区分 |
|------|---------|---------|
| 数量随 QPS 涨、降流量后回落 | 瞬时并发高，正常 | 看数量是否跟流量同涨同落 |
| 数量卡在某个平台期不再涨 | worker 池、长连接、定时任务 | 对照设计并发度（连接数 × 每连接 goroutine） |
| 数量单调上涨、流量平稳也不回落 | **泄漏** | 间隔 5～10 分钟采两次 profile，同一阻塞栈在涨 |
| 全部 goroutine 睡着，进程直接挂 | 全局死锁 | 运行时报 `all goroutines are asleep - deadlock!`，这是 fatal，不是缓慢泄漏 |
| 部分 goroutine 永久阻塞，其余还在干活 | 局部泄漏 / 局部死锁 | pprof 能抓到，进程不会立刻退出 |

**经验阈值**（仅作告警起点，按服务体量调）：

- 无状态 HTTP 服务空闲时通常几十到几百；单实例稳定超过「设计并发 × 2～3」且持续爬升，优先当泄漏查。
- 每个泄漏的 goroutine 至少占约 2KB 栈，还拖着它引用的 request / buffer / channel。数量到十万级时，内存和 GC 扫描成本会一起爆。

---

## 2. 排查总流程

调用链：确认数量曲线 → 采 goroutine profile → 按阻塞状态聚合 → 对照业务代码找退出条件 → 修完用 goleak / 二次采样验证

```mermaid
flowchart TD
    A[goroutine 数告警 / 内存慢涨] --> B{数量跟流量同涨同落?}
    B -->|是| C[容量问题：限流、扩容、缩小单请求并发]
    B -->|否，单调涨| D[采 pprof/goroutine]
    D --> E{Go 1.26+ 且开了 leak profile?}
    E -->|是| F["/debug/pprof/goroutineleak 先看确定性泄漏"]
    E -->|否| G["debug=1 看聚合栈"]
    F --> G
    G --> H[挑数量最多且持续增长的阻塞栈]
    H --> I["debug=2 看单条栈 + 阻塞时长"]
    I --> J[对照第 5 节常见模式]
    J --> K[修退出条件 / 缓冲 / cancel]
    K --> L[间隔采样验证数量回落]
```

铁律：

1. **先保留现场再重启**。重启能止血，但栈没了就只能猜。
2. **对比两份快照**，不要只看一张「现在有 8 万个 goroutine」的图。
3. **一次只改一类退出条件**，否则无法归因。

---

## 3. 监控：在告警发生前就能看见

### 3.1 数量打点

[runtime.NumGoroutine](https://pkg.go.dev/runtime#NumGoroutine) 返回当前未退出的 goroutine 数，包含系统 goroutine（GC、sysmon、netpoll 等，通常十几到几十个）。把它打进指标，设「绝对值」和「5 分钟斜率」两道告警。

```go
// 业务侧周期上报即可，不要每请求调一次当日志打
gauge.Set(float64(runtime.NumGoroutine()))
```

调用链：[runtime.NumGoroutine](https://pkg.go.dev/runtime#NumGoroutine) → 运行时读 `gcount`（近似值，无 STW）

配合一起看的指标：

| 指标 | 和泄漏的关系 |
|------|-------------|
| `runtime.NumGoroutine()` | 主信号 |
| RSS / `HeapAlloc` | 泄漏常伴随慢涨；只有数量涨、堆不涨，也可能是空转的阻塞 goroutine |
| 线程数 `runtime/metrics` 的 `/sched/threads:threads` | 大量阻塞在 cgo / 系统调用时，M 会膨胀 |
| 下游连接数、连接池等待 | 泄漏经常表现为「连接占满、新请求排队」 |

### 3.2 线上必须先开 pprof

```go
import _ "net/http/pprof"

func main() {
	// 绑内网或走 sidecar 鉴权，不要把 6060 暴露到公网
	go func() {
		log.Println(http.ListenAndServe("127.0.0.1:6060", nil))
	}()
}
```

调用链：`import _ "net/http/pprof"` 的 `init` 把 handler 挂到 [http.DefaultServeMux](https://pkg.go.dev/net/http#DefaultServeMux) → HTTP `/debug/pprof/goroutine` → [pprof.Handler](https://pkg.go.dev/net/http/pprof#Handler) → [pprof.Lookup](https://pkg.go.dev/runtime/pprof#Lookup)`("goroutine")` → [runtime.GoroutineProfile](https://pkg.go.dev/runtime#GoroutineProfile)

没有 HTTP 入口时的应急手段：

```bash
# 向进程发 SIGQUIT，stderr 打出全部 goroutine 栈（会让进程退出，生产慎用）
kill -QUIT <pid>

# 容器里更稳妥：kubectl exec 进去 curl 本机 pprof，或用 delve attach
```

---

## 4. 读 goroutine profile

### 4.1 三个 debug 级别分别干什么

| 级别 | 产出 | 用途 |
|------|------|------|
| `debug=0` | gzip protobuf | 给 `go tool pprof` 做火焰图、对比两份快照 |
| `debug=1` | 按栈聚合的文本 | **第一眼定位**：哪种阻塞栈最多 |
| `debug=2` | 每个 goroutine 的完整栈 + 状态 + 阻塞时长 | 确认「卡了多久」、看局部变量附近的业务函数 |

```bash
# 聚合视图：先看谁最多
curl -s "http://127.0.0.1:6060/debug/pprof/goroutine?debug=1" > g1.txt

# 完整栈：定位到文件:行号
curl -s "http://127.0.0.1:6060/debug/pprof/goroutine?debug=2" > g2.txt

# 交互分析 / 火焰图
curl -s "http://127.0.0.1:6060/debug/pprof/goroutine" > g.pb.gz
go tool pprof -http=:8081 g.pb.gz
```

`debug=1` 长这样，**先数数量，再看状态，最后看业务栈顶**：

```text
goroutine profile: total 81234
50000 @ 0x... 0x...
#	0x47a3c5	runtime.chanrecv1+0x...	runtime/chan.go:583
#	0x12ab310	main.(*Worker).loop+0x...	app/worker.go:88

20000 @ 0x...
#	0x47b012	runtime.selectgo+0x...	runtime/select.go:338
#	0x13c4400	main.fetchWithTimeout+0x...	app/client.go:41
```

上面这份的读法：总量 8 万；5 万卡在 `worker.go:88` 的 channel 接收；2 万卡在 `client.go:41` 的 select。优先查数量最大且**下一份快照还在涨**的那一类。

### 4.2 对比两份快照

```bash
# 间隔 10 分钟
curl -s "http://127.0.0.1:6060/debug/pprof/goroutine" > g-t0.pb.gz
sleep 600
curl -s "http://127.0.0.1:6060/debug/pprof/goroutine" > g-t1.pb.gz

# 只看增量
go tool pprof -base g-t0.pb.gz g-t1.pb.gz
# 交互里执行 top / list
```

增量里出现的栈，才是泄漏候选。存量很大但增量接近 0 的，多半是常驻 worker。

### 4.3 栈顶状态速查

`debug=2` 第一行类似 `goroutine 18457 [chan receive, 18 minutes]`。方括号里的状态比函数名更先看：

| 状态 | 含义 | 常见泄漏原因 |
|------|------|-------------|
| `chan send` | 发送阻塞 | 无人接收；超时返回后结果 channel 无缓冲 |
| `chan receive` | 接收阻塞 | 无人发送、忘记 `close`、生产者已退出 |
| `select` | 多路等待 | 所有 case 的 channel 都再也不会就绪（漏了 `ctx.Done()`） |
| `sync.Mutex.Lock` / `semacquire` | 等锁 | 持锁方泄漏或死锁，本 goroutine 是受害者 |
| `sync.Cond.Wait` | 等条件变量 | 没有人 `Signal`/`Broadcast` |
| `IO wait` | 网络 / 文件阻塞 | HTTP/RPC 没设超时，或连接对端不回 |
| `syscall` | 阻塞系统调用 | cgo、同步磁盘 IO；不一定是泄漏，但会占 M |
| `sleep` | `time.Sleep` / Timer | 死循环里 Sleep 且不看 `ctx.Done()` |
| `runnable` / `running` | 在跑或待跑 | 不是泄漏；数量高说明算力或调度压力 |
| `finalizer wait` | 等 finalizer | 次要信号，配合堆排查 |

阻塞时长是第二关键信号：同一栈上出现大量 `12 minutes`、`1 hours`，基本可以当泄漏。刚启动几秒的 `chan receive` 可能只是在等下一条消息。

---

## 5. Go 1.26：`goroutineleak` profile

Go 1.26 起可用实验性 profile，**构建时**打开：

```bash
GOEXPERIMENT=goroutineleakprofile go build -o app ./cmd/app
```

然后：

```bash
curl -s "http://127.0.0.1:6060/debug/pprof/goroutineleak?debug=1"
go tool pprof http://127.0.0.1:6060/debug/pprof/goroutineleak
```

调用链：[pprof.Lookup](https://pkg.go.dev/runtime/pprof#Lookup)`("goroutineleak")` → [Profile.WriteTo](https://pkg.go.dev/runtime/pprof#Profile.WriteTo) 触发一次「泄漏检测 GC」→ 把「阻塞在不可达同步原语上」的 goroutine 单独成 profile

**它能抓住的**：goroutine G 阻塞在 channel / Mutex / Cond 等原语 P 上，而 P 从所有仍可能运行的 goroutine 都不可达。典型例子——无缓冲 channel 的发送方在调用方提前返回后，channel 只被这批已阻塞的 goroutine 互相持有，GC 判定整座岛永远醒不来。

**它抓不住的**（仍要靠第 4 节人工读栈）：

- 阻塞原语还被活着的代码握着。例如卡在 `context.Background()` 派生出来、永远不 cancel 的 `ctx.Done()` 上。
- 卡在有超时但超时极长、或卡在下游网络（`IO wait` / `readLoop`）上——连接对 GC 仍可达。
- 死循环里只 `Sleep`、不碰同步原语。
- 卡在 cgo / 阻塞 syscall 上（C 侧对运行时仍是「可能返回」）。
- finalizer 队列堵住：表象是堆涨，不是「不可达的 channel」。

官方说明：实现已可上生产，实验只为收 API 反馈；计划 Go 1.27 默认开启。未采集该 profile 时**没有额外运行时开销**。

---

## 6. 常见泄漏模式与修法

下面每条都对应「profile 里会看到什么 → 为什么退不出 → 怎么改」。面试速览见 [goroutine 泄漏成因](interview/goroutine.md#2-goroutine-泄漏生产环境最常见的并发问题)。

### 6.1 无缓冲结果 channel + 超时返回

profile：大量 `chan send`，栈停在 `ch <- result`，阻塞时长等于「接口超时之后到现在」。

```go
// 泄漏：调用方超时返回后，没人再读 ch，发送方永久阻塞
func query(ctx context.Context) (int, error) {
	ch := make(chan int)
	go func() { ch <- slowIO() }()
	select {
	case v := <-ch:
		return v, nil
	case <-ctx.Done():
		return 0, ctx.Err()
	}
}

// 修复 1：缓冲 1，发送方一定能写完退出
ch := make(chan int, 1)

// 修复 2：让工作函数自己听 ctx，从根上取消 IO
go func() { ch <- slowIO(ctx) }()
```

只做修复 1 能消掉泄漏，但 `slowIO` 仍在后台耗连接、耗 CPU。生产上两处都要做。

### 6.2 只发不关，接收方 `for range` / `<-ch` 挂死

profile：`chan receive`，栈在 `for v := range ch` 或 `<-ch`。

```go
func merge(in <-chan int) {
	go func() {
		for v := range in { // in 永不 close → 这个 goroutine 永不退出
			process(v)
		}
	}()
}
```

修法：发送方负责 [close](https://pkg.go.dev/builtin#close)；多发送方用额外的 [sync.WaitGroup](https://pkg.go.dev/sync#WaitGroup) 等全部结束后再 close，见 [channel 关闭原则](interview/channel.md#2-关闭-channel-的原则)。

### 6.3 忘了 cancel，或子 goroutine 不听 `Done`

profile：`select` 或 `chan receive` 停在 `<-ctx.Done()` 的**对立分支**上（一直在干活 / 等 IO），数量按请求累积。

```go
ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
// 漏了 defer cancel()：timerCtx 挂在父节点上，直到超时才摘掉
go func() {
	for {
		doWork() // 不看 ctx，取消了也不退
	}
}()
```

调用链：[context.WithTimeout](https://pkg.go.dev/context#WithTimeout) → 内部 `timerCtx` 挂到父节点 `children` → 必须 [cancel](https://pkg.go.dev/context#WithCancel) 才会从父节点摘除并 [close](https://pkg.go.dev/builtin#close) `Done` channel

修法：

1. `defer cancel()`，正常返回也要调用，用来立刻释放 timer。
2. 循环和 IO 都 `select` [Context.Done](https://pkg.go.dev/context#Context)。
3. HTTP 用 [http.NewRequestWithContext](https://pkg.go.dev/net/http#NewRequestWithContext)，SQL 用 `QueryContext` / `ExecContext`，否则 cancel 只是「调用方不等了」。

### 6.4 `time.After` 在循环里堆积

profile：大量 `chan receive` 栈在 `time.After` / `runtime.selectgo`，伴随堆上堆积未触发的 timer。

```go
// 每轮新建一个 1 分钟 Timer；循环很快时，未到期的 timer 会堆积
for {
	select {
	case v := <-ch:
		handle(v)
	case <-time.After(time.Minute):
		onIdle()
	}
}
```

[time.After](https://pkg.go.dev/time#After) 的底层 Timer 要等到触发才能被回收（Go 1.23 起有改善，但仍不该在热循环里用）。复用 [time.NewTimer](https://pkg.go.dev/time#NewTimer) + `Reset`，停用时 [Timer.Stop](https://pkg.go.dev/time#Timer.Stop) 并排空 `C`。`Ticker` 用完必须 [Ticker.Stop](https://pkg.go.dev/time#Ticker.Stop)。

### 6.5 WaitGroup 少 `Done` / 多 `Add`

profile：少量 goroutine 卡在 [WaitGroup.Wait](https://pkg.go.dev/sync#WaitGroup.Wait)（`semacquire`），往往还拖着一批已结束或已泄漏的 worker。

```go
wg.Add(1)
go func() {
	if err != nil {
		return // 忘了 Done
	}
	wg.Done()
}()
wg.Wait()
```

修法：`defer wg.Done()`；`Add` 必须在 `go` 之前；Go 1.25+ 优先 [WaitGroup.Go](https://pkg.go.dev/sync#WaitGroup.Go)。

### 6.6 HTTP / RPC 没超时

profile：大量 `IO wait`，栈在 `net.(*netFD).Read`、`http.(*persistConn).readLoop` 或中间件的 `roundTrip`。

```go
// 默认 Client 没有整体超时，对端不回就挂到连接被系统掐断
resp, err := http.Get(url)
```

修法：设 `http.Client.Timeout`，或给每个请求 [context.WithTimeout](https://pkg.go.dev/context#WithTimeout) + [NewRequestWithContext](https://pkg.go.dev/net/http#NewRequestWithContext)；连接级别再配 `ResponseHeaderTimeout` / `IdleConnTimeout`。gRPC 同样要有 deadline。若栈成对停在 `persistConn.readLoop` / `writeLoop`，按 [6.9](#69-长连接--netpollreadloop-成对堆积) 查 Body 和 Client 复用，而不是只加 Timeout。

### 6.7 锁持有者自己泄漏，造成「二次泄漏」

profile：一批 `semacquire` 等同一把锁，再往持锁方的栈一看，持锁方卡在 `chan send` 或下游 IO。

这不是锁本身的 bug，是持锁期间做了会阻塞且可能永不返回的操作。先修持锁方的退出条件，等锁的那些会自己散掉。原则：临界区不做 IO、不调未知回调。

### 6.8 请求结束后还在用请求的 context 跑后台任务

profile：请求返回后，后台 goroutine 立刻被 cancel；若它不听 ctx 则泄漏，听了又被误杀。

```go
// 请求返回 → r.Context() 取消 → 后台任务要么被误杀，要么因不听 ctx 泄漏
go sendEmail(r.Context(), user)

// Go 1.21+：去掉取消，保留 trace id 等 Value
go sendEmail(context.WithoutCancel(r.Context()), user)
```

后台任务用 [context.WithoutCancel](https://pkg.go.dev/context#WithoutCancel) 或独立的 [WithTimeout](https://pkg.go.dev/context#WithTimeout)`(context.Background(), ...)`，并保证有自己的退出条件。

### 6.9 长连接 / netpoll：`readLoop` 成对堆积

profile：成对出现 `net/http.(*persistConn).readLoop` + `writeLoop`，或 `http2ClientConn.readLoop`、`grpc.(*Server).serveStreams`、WebSocket `ReadMessage`，状态是 `IO wait` / `chan receive`。数量随时间涨，但**业务栈里往往看不到始作俑者**——泄漏的是连接上的读写循环，请求 goroutine 早就返回了。

先分清「该有的长连接」和「泄漏」：

| 对照 | 正常 | 泄漏 |
|------|------|------|
| 数量 | 约等于活跃连接数 × 每连接 goroutine（HTTP/1 客户端通常一对 read/write） | 远高于连接监控、流量下来也不回落 |
| 阻塞时长 | 空闲连接会在 `IdleConnTimeout` 后退出 | 数十分钟到数小时，且还在涨 |
| 配套指标 | TCP 连接数、gRPC stream 数同步波动 | 连接数稳定，goroutine 独自爬坡 |

三类最高频根因：

```go
// ① 没关 Body：readLoop 卡在 waitForBodyRead，连接回不了池，只能再 dial
resp, err := client.Do(req)
if err != nil {
	return err
}
// 漏了 resp.Body.Close() → persistConn 这一对 goroutine 挂到对端断开
io.Copy(io.Discard, io.LimitReader(resp.Body, 8<<20))
resp.Body.Close()

// ② 每个请求 new 一个 Client / Transport：每个 Transport 自带连接池和读循环
// 旧 Client 被丢掉后，池里的空闲连接仍活着，直到 IdleConnTimeout（默认 90s）
client := &http.Client{Timeout: 5 * time.Second} // 不要写在热路径里
client.Do(req)

// ③ WebSocket / gRPC stream / Redis PubSub 只建不拆
conn, _ := upgrader.Upgrade(w, r, nil)
go func() {
	for {
		_, _, err := conn.ReadMessage() // 对端不关、本端也不关 → 永久 IO wait
		if err != nil {
			return
		}
	}
}()
```

调用链（HTTP 客户端）：[Transport.RoundTrip](https://pkg.go.dev/net/http#Transport.RoundTrip) → `dialConn` 启动 `persistConn.readLoop` / `writeLoop` → `readLoop` 把 Body 包成 `bodyEOFSignal` 后卡在 `waitForBodyRead` → 必须 [Body.Close](https://pkg.go.dev/net/http#Response)（或读到 EOF）才会 `tryPutIdleConn` 或拆掉连接

修法：

1. `Do` 成功后**永远** `defer resp.Body.Close()`；不需要正文也要 `io.Copy(io.Discard, io.LimitReader(resp.Body, n))`，否则连接不能复用，只能继续新建。
2. 全进程复用一个 [http.Client](https://pkg.go.dev/net/http#Client) / 一个 [http.Transport](https://pkg.go.dev/net/http#Transport)。设 `MaxConnsPerHost`、`MaxIdleConns`、`IdleConnTimeout`，给连接数和空闲读循环加上限。
3. 进程退出或 Transport 废弃时调 [Transport.CloseIdleConnections](https://pkg.go.dev/net/http#Transport.CloseIdleConnections)。
4. WebSocket：读循环必须听 `ctx.Done()`，退出时 [Conn.Close](https://pkg.go.dev/github.com/gorilla/websocket#Conn.Close)；服务端维护连接集合，配合 [http.Server.Shutdown](https://pkg.go.dev/net/http#Server.Shutdown) 逐个关掉。
5. gRPC stream：`Recv` 返回 error 必须退出；客户端调 `Cancel` / 关掉发出去的 ctx。
6. 这类泄漏 **Go 1.26 的 `goroutineleak` profile 通常抓不到**（连接和 netpoll 对 GC 仍可达），只能靠 `debug=1` 里 `readLoop` 的增量。

服务端对称问题：handler 里 `Upgrade` 之后没有登记、没有关闭，或 `http.Server` 不走 Shutdown，idle 连接上的 `conn.serve` 会一直占着。

### 6.10 finalizer 堵住回收队列

profile：少量甚至只有 1 个 goroutine 停在 `runtime.runFinalizers`，状态 `finalizer wait` 或卡在你自己的 finalizer 函数里；同时 **heap 持续涨、`HeapObjects` 不回落**，但 `NumGoroutine` 不一定爆。这是「一个 goroutine 卡住，拖死一批对象」的泄漏，容易漏查。

```go
type FileWrapper struct{ f *os.File }

func NewFileWrapper(path string) (*FileWrapper, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	w := &FileWrapper{f: f}
	// finalizer 里做 IO / 加锁 / 再分配，一旦阻塞，整条 finalizer 队列停摆
	runtime.SetFinalizer(w, func(w *FileWrapper) {
		w.f.Close()
		globalCache.Store(w) // 复活对象 → 永远回收不了
	})
	return w, nil
}
```

机制要点：

- 运行时通常用**一条** `runFinalizers` goroutine 串行执行 [runtime.SetFinalizer](https://pkg.go.dev/runtime#SetFinalizer)。任意一个 finalizer 阻塞（锁、channel、网络、cgo），后面所有待回收对象都堆着。
- finalizer 把对象存回全局 / 再 `SetFinalizer` 自己，等于复活，GC 永远收不掉。
- 对象从「不可达」到真正跑 finalizer，至少再经历一轮 GC，本身就会抬高水位。

调用链：对象不可达 → GC 标记到 finalizer 队列 → [runtime.runFinalizers](https://github.com/golang/go/blob/master/src/runtime/mfinal.go) 串行调用 → 跑完才允许下一轮真正释放

修法：

1. **能不用 finalizer 就不用**。文件、连接的生命周期用 `Close` + `defer`，不要指望 GC 帮忙关。
2. 必须挂钩回收时，Go 1.24+ 用 [runtime.AddCleanup](https://pkg.go.dev/runtime#AddCleanup)：不复活对象，1.25 起 cleanup 还可并行，比 `SetFinalizer` 安全。
3. finalizer / cleanup 里只做非阻塞的收尾，禁止再拿业务锁、禁止网络。
4. 排查时开 `GODEBUG=checkfinalizers=1`（Go 1.25+），运行时会定期把队列长度打到 stderr，并检查常见误用。
5. 堆 profile 里同一类型 Retained 很高、goroutine 却不多，优先怀疑这条，而不是去数 `chan send`。

### 6.11 cgo 阻塞占住 M，线程和 goroutine 一起胀

profile：大量 `syscall`，栈顶在 `runtime.cgocall` / 你的 `C.xxx`；同时 [threadcreate](https://pkg.go.dev/runtime/pprof) profile 或 `/sched/threads:threads` 明显上涨。这不一定是「永远醒不来」的经典泄漏，但效果一样：每个卡在 C 里的 G **独占一个 M（OS 线程）**，P 被拿走后运行时只能再 `newm`，线程数能涨到 [debug.SetMaxThreads](https://pkg.go.dev/runtime/debug#SetMaxThreads) 上限（默认 10000），之后直接 `throw` 崩进程。

```go
// 每个请求起一个 goroutine 调阻塞 C API，C 侧又没有超时
func handle(w http.ResponseWriter, r *http.Request) {
	go func() {
		C.blocking_query(C.CString(r.URL.Query().Get("q"))) // 占住当前 M
	}()
}
```

和纯 Go 阻塞的差别：

| | 纯 Go 的 `IO wait` / `chan receive` | cgo / 阻塞 syscall |
|---|---|---|
| 占不占 M | 不占。G 挂起，M 还给 P，netpoll 稍后唤醒 | **占。** 进入 cgo 后 G 绑在 M 上，直到 C 返回 |
| `GOMAXPROCS` 管不管 | 管可运行的 G | **不管。** 阻塞的 M 不计入 P 配额 |
| 外观 | goroutine 涨、线程数平稳 | goroutine 和 OS 线程一起涨 |
| `goroutineleak` profile | 原语不可达时能抓 | 通常抓不到（C 侧对运行时是「还可能返回」） |

调用链：Go 调 C → 运行时 `cgocall` / `entersyscall` → 当前 M 被占用 → sysmon 发现 P 空闲过久则 [handoff](gmp.md) 再 `newm` 拉新线程 → C 不返回则 G+M 永久占用

修法：

1. **先看 threadcreate / 线程数**，不要只看 `NumGoroutine`。`top -H -p <pid>` 或 `cat /proc/<pid>/status | grep Threads` 能立刻确认。
2. C 侧必须有超时或取消；做不到就在 Go 侧用**固定大小的 cgo worker 池**，把并发度卡死，禁止按请求 `go C.xxx()`。
3. 能用纯 Go 实现就不要走 cgo（DNS 用纯 Go resolver：`CGO_ENABLED=0` 或 `GODEBUG=netdns=go`）。
4. 确认不是「C 里又回调 Go 再拿锁」造成的 AB-BA 死锁（cgo 回调 + Mutex 是经典坑）。
5. 线程已经涨上去后，C 调用返回前线程不会收；修代码后需要观察新实例，旧线程要等 C 返回才会退出。

---

## 7. 从栈回到代码的对照表

拿到 `debug=1` 里数量最大的栈之后，按这张表往下翻业务文件：

| 栈顶 | 先问的三个问题 |
|------|----------------|
| `chan send` | 谁该接收？接收方是否已经超时返回？channel 有没有缓冲？ |
| `chan receive` / `for range` | 谁该发送？谁该 close？有几个发送方？ |
| `select` | 有没有 `ctx.Done()` / `stop` 分支？各个 case 的 channel 会不会被置 nil 后永远不就绪？ |
| `IO wait` / `persistConn.readLoop` | Body 关了吗？是不是每请求 new Client？数量是否对得上连接监控？见 [6.9](#69-长连接--netpollreadloop-成对堆积) |
| `semacquire` | 锁的持有者栈在哪？持锁期间做了什么？ |
| `sleep` | 循环有没有退出条件？是不是该听 `ctx.Done()` 的 worker？ |
| `finalizer wait` / `runFinalizers` | finalizer 里是否阻塞或复活对象？见 [6.10](#610-finalizer-堵住回收队列) |
| `syscall` / `cgocall` | 线程数有没有一起涨？C 侧有没有超时？见 [6.11](#611-cgo-阻塞占住-m线程和-goroutine-一起胀) |

定位到函数后，按这个顺序检查退出条件：

1. 正常走完 —— channel 是否 close、WaitGroup 是否 Done
2. 错误返回 —— 上面两件事是否被 `return` 跳过（一律 `defer`）
3. 超时 / 取消 —— 工作 goroutine 能否写完或被取消，而不是卡在无缓冲发送上
4. panic —— 有没有 `recover` + `Done`，避免 Wait 挂死

---

## 8. 测试阶段就拦住

线上排查再熟，也不如单测里直接断言「测试结束时没有多余 goroutine」。

```go
import "go.uber.org/goleak"

func TestMain(m *testing.M) {
	goleak.VerifyTestMain(m)
}

func TestWorkerNoLeak(t *testing.T) {
	defer goleak.VerifyNone(t)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	startWorker(ctx)
	cancel()
	// 给 worker 一个退出窗口；goleak 会忽略测试框架自身的 goroutine
}
```

[goleak.VerifyNone](https://pkg.go.dev/go.uber.org/goleak#VerifyNone) 在函数返回后扫一遍仍存活的 goroutine；有残留就失败。忽略名单只留给第三方库的已知常驻协程，不要把业务泄漏加进 ignore。

Go 1.26 也可在测试里直接读 `goroutineleak` profile（需 `GOEXPERIMENT=goroutineleakprofile`），适合抓「阻塞原语已不可达」这一类；听 `Background` ctx、卡在网络上的，仍然要靠 goleak。

---

## 9. 修完怎么验收

1. 同一流量模型下再采两份 `goroutine` profile，增量应接近 0。
2. 数量曲线在发版后 30～60 分钟内回到平台期，不再爬坡。
3. 若修的是「超时后发送阻塞」，`chan send` 那一类栈应消失，而不是挪到 `IO wait`（那说明只加了缓冲、没把 ctx 传进 IO）。
4. 相关单测加上 goleak，CI 开 `-race`。

---

## 10. 预防清单

写 `go` 的那一行时，必须能回答「它什么时候退出」：

1. **谁启动，谁负责退出**。函数返回前要么 `Wait`，要么把生命周期交给明确的 supervisor。
2. 可能阻塞的 goroutine 一律接收 `ctx`，并 `select` [Context.Done](https://pkg.go.dev/context#Context)。
3. 「调用方可能不等结果」的 channel，缓冲至少为 1，或改成工作函数自己听 ctx。
4. `WithCancel` / `WithTimeout` 的 `cancel` 必须 `defer`。
5. 循环里不用 [time.After](https://pkg.go.dev/time#After)；`Ticker` 必须 `Stop`。
6. HTTP/RPC/SQL 必须有超时；`Do` 成功后关 Body，全进程复用一个 Client/Transport。
7. 不要用请求 ctx 跑请求返回之后还要活着的任务。
8. 长连接（WS / gRPC stream / PubSub）必须登记，并在 ctx 取消时 Close。
9. 不要用 [SetFinalizer](https://pkg.go.dev/runtime#SetFinalizer) 管连接和文件；必要时用 [AddCleanup](https://pkg.go.dev/runtime#AddCleanup)，回调里禁止阻塞。
10. cgo 走固定 worker 池，C 侧必须有超时；同时监控 OS 线程数。
11. 监控 `NumGoroutine` 斜率，pprof 默认打开（内网）。

---

## 参考

- [Go 1.26 Release Notes · Experimental goroutine leak profile](https://go.dev/doc/go1.26)
- [proposal: goroutine leak profile](https://github.com/golang/go/issues/74609)
- [Diagnostics — runtime/pprof](https://go.dev/doc/diagnostics)
- [uber-go/goleak](https://github.com/uber-go/goleak)
- [Go Memory Model](https://go.dev/ref/mem)
