# 性能优化与线上排查面试题

> 高级岗位的分水岭题：不是背优化技巧，而是能讲清楚**「怎么定位」→「怎么验证」→「怎么权衡」**的完整链路。
> GC 相关排查见 [GC 与内存管理](./gc-and-memory.md)。

## 速查表

| profile 类型 | 采集什么 | 什么时候用 |
|-------------|---------|-----------|
| `profile` (CPU) | 每 10ms 采样一次调用栈 | CPU 使用率高、吞吐上不去 |
| `heap` | 当前**存活**对象 | 内存泄漏、内存占用高 |
| `allocs` | 程序启动以来**累计**分配 | GC 频繁、想减少分配 |
| `goroutine` | 所有 goroutine 的栈 | goroutine 泄漏、死锁 |
| `block` | 阻塞在同步原语上的耗时 | 延迟高但 CPU 不高 |
| `mutex` | 锁竞争持有时间 | 多核跑不满、锁瓶颈 |
| `threadcreate` | 创建的 OS 线程 | 线程数异常增长（常因阻塞系统调用） |

---

## 1. pprof 的三种接入方式

```go
// ① 常驻服务：暴露 HTTP 端点（生产环境请绑内网并加鉴权）
import _ "net/http/pprof"

func main() {
	go func() { log.Println(http.ListenAndServe("127.0.0.1:6060", nil)) }()
	// ...
}

// ② 一次性程序：直接写文件
f, _ := os.Create("cpu.prof")
pprof.StartCPUProfile(f)
defer pprof.StopCPUProfile()

// ③ 基准测试
// go test -bench=. -cpuprofile=cpu.prof -memprofile=mem.prof
```

```bash
# 采集并进入交互界面
go tool pprof http://127.0.0.1:6060/debug/pprof/profile?seconds=30
go tool pprof http://127.0.0.1:6060/debug/pprof/heap

# 直接开浏览器看火焰图（推荐，Go 1.26 起 web UI 默认就是火焰图视图）
go tool pprof -http=:8080 cpu.prof

# 交互命令
top20            # 按 flat 排序的热点
top -cum         # 按累计耗时排序（找调用链源头）
list funcName    # 逐行显示某函数的耗时
peek funcName    # 看调用者/被调用者
web              # 生成调用图 svg
```

**block 和 mutex profile 默认关闭**，需要手动开（有性能开销，采样率别设太密）：

```go
runtime.SetBlockProfileRate(10000)     // 每 10μs 阻塞采样一次
runtime.SetMutexProfileFraction(100)   // 1/100 的锁竞争事件被采样
```

**怎么读火焰图**：横轴是**样本占比**（不是时间顺序），越宽越耗；纵轴是调用栈深度。找**顶部的宽平台**——那是真正在消耗 CPU 的叶子函数。`flat` 是函数自身耗时，`cum` 是包含被调用函数的累计耗时。

---

## 2. 线上 CPU 飙高的排查流程

```
1. 先看监控确认范围：单实例还是全部？和发版/流量峰值的时间相关性？
2. top -H -p <pid> 看是哪个线程；Go 程序通常是均匀分布（说明是业务代码而非某个卡死的线程）
3. 采 30s CPU profile → go tool pprof -http=:8080
4. 看火焰图定位热点函数，常见五类：
   ├─ runtime.gcBgMarkWorker / gcAssistAlloc  → GC 压力大，去查分配
   ├─ runtime.mallocgc                        → 分配太频繁
   ├─ sync.(*Mutex).Lock / semacquire         → 锁竞争
   ├─ runtime.selectgo / chansend             → channel 争用
   └─ 业务函数（正则、序列化、加密、压缩）    → 算法/库选型问题
5. 拿到怀疑点后写 benchmark 复现，改完用 benchstat 对比验证
6. 灰度发布，观察指标回归
```

**别跳过第 1 步**。见过太多人上来就 pprof，结果发现是上游流量涨了 5 倍——那不是代码问题。

**如果 pprof 端口没开怎么办？**
- `kill -QUIT <pid>` 打印所有 goroutine 栈到 stderr（会终止进程，慎用）
- `perf top -p <pid>` 从系统层面看热点符号
- `dlv attach <pid>` 用 delve 附加调试
- 提前在框架里内置 pprof 是更好的答案，属于「可观测性建设」

---

## 3. 延迟毛刺（P99 高但 CPU 不高）怎么查？

这类问题 CPU profile 往往看不出来，因为**时间花在等待上**。

| 可能原因 | 定位方法 |
|---------|---------|
| GC STW 或辅助标记 | `GODEBUG=gctrace=1`，看 STW 时长和 GC 频率 |
| 锁竞争 | mutex/block profile；看有没有大临界区 |
| 调度延迟（G 排队等 P） | `go tool trace` 的 Scheduler latency 视图；`/sched/latencies` 指标 |
| 下游依赖抖动 | 链路追踪；给每个外部调用埋点 |
| 连接池耗尽 | `db.Stats()` 的 `WaitCount`/`WaitDuration` |
| 系统调用阻塞 | threadcreate profile 线程数暴涨；strace |
| 网络重传 / DNS | `netstat -s`、抓包；Go 的 DNS 解析（cgo vs 纯 Go） |

```bash
# trace 是查延迟问题最强的工具，能看到每个 goroutine 的完整时间线
curl -o trace.out 'http://127.0.0.1:6060/debug/pprof/trace?seconds=5'
go tool trace trace.out
# 重点看：Goroutine analysis（各阶段耗时分解）、Scheduler latency profile、GC 区间
```

**Go 1.25 起有 [FlightRecorder](https://pkg.go.dev/runtime/trace#FlightRecorder)**：在内存里持续保留最近一段 trace，触发条件（如某请求超过 1s）时才落盘。解决了「毛刺是偶发的，抓不到现场」这个老大难问题。

---

## 4. 写对基准测试

```go
func BenchmarkJSONMarshal(b *testing.B) {
	data := makeTestData()  // 准备工作不计入
	b.ReportAllocs()        // 报告分配次数（比 ns/op 更值得关注）
	b.ResetTimer()          // 重置计时器
	for i := 0; i < b.N; i++ {
		result, _ = json.Marshal(data) // 赋给包级变量，防止被优化掉
	}
}

var result []byte // 逃逸出去，编译器就不敢消除调用

// 并发基准
func BenchmarkParallel(b *testing.B) {
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			doWork()
		}
	})
}
```

**四个常见错误**：
1. **结果没被使用** → 编译器把整个调用优化掉，跑出 0.3 ns/op 这种假数据。
2. **setup 计入耗时** → 忘了 `b.ResetTimer()`。
3. **只看 ns/op** → `allocs/op` 才是能持续优化的指标，分配次数降下来，GC 压力自然降。
4. **单次运行就下结论** → 机器噪声很大，要用 benchstat：

```bash
go test -bench=. -count=10 > old.txt
# 改代码
go test -bench=. -count=10 > new.txt
benchstat old.txt new.txt
# 输出带 p 值和置信区间，p > 0.05 说明差异不显著
```

---

## 5. PGO：几乎白嫖的 2%~14% 提升

Profile-Guided Optimization（Go 1.21 正式发布）：用生产环境采集的 CPU profile 指导编译器优化——热点函数更激进地内联、去虚拟化接口调用、调整代码布局改善 icache 命中。

```bash
# 1. 从生产环境采集有代表性的 profile
curl -o cpu.pprof 'http://prod:6060/debug/pprof/profile?seconds=60'

# 2. 放到 main 包所在目录，命名为 default.pgo
cp cpu.pprof ./cmd/server/default.pgo

# 3. 正常构建，自动启用（也可 -pgo=path 显式指定）
go build ./cmd/server
```

**要点**：profile 要来自**真实流量**且覆盖典型路径；把 `default.pgo` 提交到仓库并定期更新（几个月一次）；profile 过时不会导致错误，只是收益下降。官方实测典型收益 2%~7%，某些服务可达 14%。**面试提到 PGO 是加分项**，很多人还不知道。

---

## 6. 具体优化手段清单

**减少内存分配（收益最大）**

```go
// 预分配
s := make([]T, 0, expectedLen)
m := make(map[K]V, expectedLen)
var sb strings.Builder; sb.Grow(n)

// 复用缓冲区
buf = buf[:0]           // 重置长度保留容量
bufPool.Get().(*bytes.Buffer)

// 避免不必要的转换
// []byte(s) / string(b) 都要拷贝，热路径考虑统一用一种类型贯穿

// 用值类型数组代替指针数组（少 n 次分配，GC 扫描也更快）
users := make([]User, 0, n)   // 优于 []*User

// 小对象合并成一次分配
type Item struct{ a, b, c int }  // 优于三个独立的 *int
```

**选更快的库**

| 场景 | 标准库 | 更快的选择 | 代价 |
|------|--------|-----------|------|
| JSON | `encoding/json` | [sonic](https://github.com/bytedance/sonic)（x86 SIMD）、[go-json](https://github.com/goccy/go-json) | 兼容性、二进制体积 |
| 日志 | `log` | [zap](https://github.com/uber-go/zap)、`log/slog`（1.21 标准库） | 结构化日志 API 更啰嗦 |
| HTTP 路由 | `net/http` | 1.22 起标准库已支持方法和路径参数，多数场景够用 | — |
| 缓存 | map+锁 | [ristretto](https://github.com/dgraph-io/ristretto)、[bigcache](https://github.com/allegro/bigcache)（零 GC 扫描） | 复杂度 |

⚠️ `encoding/json/v2` 在 Go 1.25 作为实验特性引入（`GOEXPERIMENT=jsonv2`），性能和 API 都有大幅改进，值得关注。

**并发与 I/O**

```go
// 批量代替循环单次（N+1 查询是最常见的性能问题）
// ❌ for _, id := range ids { db.Query("... WHERE id = ?", id) }
// ✅ db.Query("... WHERE id IN (?)", ids)

// 并行化独立的 I/O
g, ctx := errgroup.WithContext(ctx)
g.Go(func() error { user, err = getUser(ctx); return err })
g.Go(func() error { order, err = getOrder(ctx); return err })
g.Wait()

// singleflight 合并相同请求，防缓存击穿
var sf singleflight.Group
v, err, _ := sf.Do(key, func() (any, error) { return loadFromDB(key) })

// 连接池配置（默认值几乎一定不适合你的场景）
db.SetMaxOpenConns(100)
db.SetMaxIdleConns(50)     // 太小会导致频繁建连
db.SetConnMaxLifetime(time.Hour) // 配合 DB 侧 wait_timeout，避免用到已被服务端关闭的连接
```

**编译器已经帮你做的（别手动"优化"）**
- **内联**：小函数（成本 < 80 节点）自动内联，`-gcflags="-m"` 可以看。写小函数不影响性能。
- **边界检查消除（BCE）**：`_ = s[3]` 提前触发一次检查后，后续访问可省掉。
- **去虚拟化**：能推断出具体类型的接口调用会被改成直接调用。
- **栈上分配**：见 [逃逸分析](../escape_to_heap.md)。

---

## 7. 优化的方法论（这才是面试真正想听的）

1. **先测量，再优化**。凭直觉猜热点的准确率极低。
2. **优化前定好目标**：P99 从 200ms 降到 50ms，还是 QPS 提升 30%？没有目标就没有终点。
3. **一次只改一个变量**，改完立刻量化验证。
4. **算法 > 数据结构 > 常数优化**。把 O(n²) 改成 O(n log n) 的收益，远超把常数抠掉 20%。
5. **权衡可读性**：`unsafe` 转换、手写汇编、极端的对象复用，都会显著提高维护成本。**只在被证实的瓶颈上做**。
6. **系统视角**：很多"Go 性能问题"其实是 SQL 缺索引、缓存没命中、序列化格式太重、网络往返太多。别在 Go 代码里死磕。

---

## 8. 场景题：QPS 上不去怎么办？

按顺序排查（面试可以边说边画）：

```
① 压测客户端本身是不是瓶颈？（单机 wrk/ghz 打不满是常事）
② 资源用满了吗？
   ├─ CPU 满 → CPU profile 找热点
   ├─ CPU 不满、延迟高 → 在等什么？trace / block profile
   ├─ 内存涨 → GC 压力 → allocs profile
   └─ 网络/磁盘满 → 系统层面优化
③ 有没有全局串行点？
   ├─ 全局锁、单个 channel、单例连接
   ├─ 日志同步写盘（改异步/批量）
   └─ GOMAXPROCS 被限制（容器场景，Go 1.25 前需要 automaxprocs）
④ 下游依赖是不是瓶颈？连接池是不是太小？
⑤ 长尾请求拖累整体？看延迟分布而不是平均值
```

---

## 参考

- [Profiling Go Programs](https://go.dev/blog/pprof)
- [Profile-guided optimization](https://go.dev/doc/pgo)
- [Diagnostics 官方指南](https://go.dev/doc/diagnostics)
- [runtime/metrics 包](https://pkg.go.dev/runtime/metrics)
