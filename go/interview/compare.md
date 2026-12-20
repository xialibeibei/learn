# 对比题：Go 并发 vs Java 线程、Goroutine vs 协程库、error vs exception

> 开放题，考察的是「你能不能把设计取舍讲清楚」，不是背参数。
> 2026 年答这类题必须把 **Java Virtual Thread（Project Loom）** 算进去，再说「Java 线程很重所以 Go 更快」会被追问穿。
> 相关：[GMP](../gmp.md)、[goroutine](./goroutine.md)、[错误处理](./error.md)、[defer/panic](./defer.md)。

## 速查表

| 问题 | 一句话答案 |
|------|-----------|
| Go 并发和 Java 线程差在哪 | 调度模型：Go 从一开始就是 M:N + 2KB 栈；传统 Java 是 1:1 OS 线程。Loom 之后 Java 也有虚拟线程，差距收窄到「运行时集成深度」和「生态习惯」 |
| Goroutine 是协程吗 | 是**有栈、可抢占、运行时调度**的 M:N 协程，和 Python/JS/Kotlin 那种无栈、染色、协作式 suspend 不是一类东西 |
| 为什么 Go 用 error 不用异常 | 错误是普通值，控制流可见、成本固定；`panic` 只留给不变量被破坏。官方 2025 年明确不再加 `try`/`?` 语法糖 |
| 现在还该不该吹「Go 并发完胜 Java」 | 不该。对 Loom 之后的 Java，要改口为「模型相似，Go 的取消/调度/工具链更一体，Java 的生态和隔离模型更成熟」 |

---

## 1. Go 并发 vs Java 线程

### 1.1 先对齐三代 Java

不先说清「你说的 Java 是哪一代」，后面全是错的。

| | 传统 Java 平台线程 | Java 21+ 虚拟线程（Loom） | Go goroutine |
|---|---|---|---|
| 映射 | 1:1 OS 线程 | M:N，挂在 carrier thread 上 | M:N，挂在 M/P 上 |
| 初始栈 | 约 1MB，固定 | 很小，按需增长 | 2KB，连续栈拷贝增长 |
| 创建成本 | μs～数十 μs + 1MB | 接近 goroutine | 数百 ns |
| 调度者 | OS CFS | JVM 调度器 + 少量 carrier | Go 运行时 GMP |
| 抢占 | OS 抢占 | 大部分阻塞点卸载；纯计算仍可能占住 carrier | 1.14 起信号异步抢占 |
| 阻塞 IO | 卡住一条 OS 线程 | 多数 JDK IO 会卸载虚拟线程 | netpoll，G 挂起、M 还给 P |
| 同步原语 | `synchronized` / `j.u.c` | 虚拟线程感知的锁；Pinning 是坑 | `mutex` / channel / `select` |
| 取消 | interrupt + InterruptedException，历史包袱重 | 仍偏 interrupt；Structured Concurrency 在补 | `context` 从标准库贯穿 |
| 数据共享默认姿势 | 共享内存 + 锁 | 一样 | 官方口号是 channel，实际锁用得同样多 |

**2026 年的正确开场**：传统 Java 线程和 goroutine 差一个数量级；**Loom 把「能开多少并发」这条追平了大半**。面试官要听的是你知不知道追平之后，剩下的差异在哪。

### 1.2 还没被 Loom 抹平的差异

**1. 运行时和语言是一体的**

Go 的编译器、调度器、netpoll、channel、`select`、`context`、pprof、race detector 是同一套运行时。写 `go f()` 就是创建可调度实体，没有「这是平台线程还是虚拟线程」的分叉。

Java 现在是两套并发实体并存：`Thread.start` 默认仍是平台线程，虚拟线程要 `Thread.ofVirtual()` / `Executors.newVirtualThreadPerTaskExecutor()`。库如果在虚拟线程里做了 pinning（长时间持有 `synchronized`、JNI），carrier 会被钉死，吞吐立刻掉回平台线程水平。Go 没有这个分叉，cgo 占 M 是类似问题，但心智模型更简单：G 进 cgo 就占 M，见 [goroutine 泄漏 6.11](../goroutine-leak.md#611-cgo-阻塞占住-m线程和-goroutine-一起胀)。

**2. 取消是一等公民**

Go 里超时、取消、链路透传是 [context.Context](https://pkg.go.dev/context#Context)，标准库 HTTP/SQL/gRPC 都认它。Java 的取消长期靠 `interrupt` 和 `Future.cancel`，受检异常把调用链弄得很吵；Structured Concurrency（预览了好几轮）在补「任务树 + 统一取消」，但还不是每个库的默认契约。

**3. 通信原语**

Go 的 [channel](./channel.md) + [select](./channel.md#3-select-的机制) 是语言级多路等待，可以直接表达「IO、超时、取消」三选一。Java 要拼 `CompletableFuture`、`BlockingQueue`、`Selector` 或第三方响应式库，表达力够，但不是「写出来就是一种东西」。

**4. 工具和事故形态**

- Go：`go test -race`、`pprof/goroutine`、`GOMAXPROCS`、容器感知（1.25+）都是运行时自带。
- Java：线程 dump、JFR、jstack 非常成熟；虚拟线程 dump 的可读性还在追。`OutOfMemoryError: unable to create native thread` 是平台线程时代的经典事故，虚拟线程时代换成「百万虚拟线程 + 堆/元数据爆了」。

**5. 隔离和生态**

Java 的线程优先级、线程组、`ThreadLocal`、安全经理（已删）、类加载隔离，是二十年企业生态长出来的。Go **故意不暴露 G 的 ID**，抵制 goroutine 局部存储，请求级数据走 context。`ThreadLocal` 在虚拟线程上还能用，但百万虚拟线程 × ThreadLocal 是新的内存坑；Go 里等价的坑是乱塞 `context.Value`。

### 1.3 怎么答「那现在选谁」

| 场景 | 更顺的一边 |
|------|-----------|
| 高并发 IO 服务、云原生、部署要静态二进制 | Go 仍然更省心 |
| 已有巨大 Java 业务、强一致的企业框架、虚拟线程已落地 | 没必要为了并发模型迁 Go |
| 纯计算密集 | 两者都要把并行度卡在核数附近，goroutine/虚拟线程数量不是优势 |
| 需要和 C 库大量同步交互 | 两边都疼（cgo pinning / JNI pinning） |

**追问：Go 的 channel 是不是一定比 Java 的队列好？** 不是。channel 有锁、有 sudog 队列，单通道吞吐往往不如 `ConcurrentLinkedQueue` + 专门的 disruptor。channel 赢在**编排和取消**，不赢在「同一种数据的极限 QPS」。见 [channel 怎么和锁选](./channel.md#7-高频小题)。

**追问：`GOMAXPROCS` 和 Java 线程池核心数是一个东西吗？** 近似但不是。`GOMAXPROCS` 是**同时在 CPU 上跑的 P 的数量**（可运行 G 的并行度），阻塞在 channel/IO 上的 G 可以远多于它。Java 平台线程池的 `max` 既限制并行度也限制阻塞任务数；虚拟线程执行器通常不设上限，要自己做信号量限流——这反而和 Go 的「随便 `go`，用 channel 限流」接近了。

---

## 2. Goroutine vs 协程库

### 2.1 先把「协程」拆开

「协程」不是一个实现，是一类能暂停/恢复的控制流。按实现可以切三刀：

| 维度 | 含义 | 典型 |
|------|------|------|
| 有栈 / 无栈 | 暂停时要不要保存整条调用栈 | 有栈：Go、Lua、Java 虚拟线程；无栈：Python asyncio、JS async、Kotlin、C++20 |
| 谁调度 | 语言运行时，还是用户态事件循环 | Go/JVM 运行时；asyncio / Node 是事件循环；Kotlin 看 Dispatcher |
| 协作 / 抢占 | 不主动让出时会不会被打断 | 协作：asyncio、Lua、早期 Go；抢占：Go 1.14+、OS 线程、Loom 在阻塞点卸载 |

Goroutine 的准确归类：**有栈、对称（都能调度别人）、由运行时 M:N 调度、1.14 起可异步抢占的协程**。说「Go 没有协程，只有 goroutine」是营销话术；说「goroutine 就是 Python 那种 coroutine」是概念错误。

### 2.2 无栈协程的核心代价：函数染色

[What Color is Your Function](https://journal.stuffwithstuff.com/2015/02/01/what-color-is-your-function/) 说的就是这件事：

```text
蓝色函数（同步）不能直接等红色函数（async）的结果
红色函数可以调蓝色，但调用链一旦染红，一路红到顶
```

```python
# Python：async 是颜色
async def fetch():
    return await aiohttp.get(url)   # 红

def compute():
    return fetch()                  # 错：蓝调红，要么改 async，要么 run_until_complete
```

```go
// Go：没有颜色。任何函数都可以 go，也可以同步等
func fetch() ([]byte, error) { return http.Get(url) }

func compute() {
    go fetch()          // 并发
    fetch()             // 同步
}
```

无栈协程要靠编译器把函数切成状态机（CPS / state machine），`await` 点之外没有完整栈，所以：

- 不能在任意深层调用处暂停，只能在标了 `suspend`/`async` 的点暂停。
- 调试栈是拼出来的，中间的同步辅助函数经常「消失」。
- 和现有同步生态两套 API（`os.path` vs `aiofiles`，`socket` vs `asyncio.open_connection`）。

Go 的代价换到了别的地方：**每个 G 都有真实栈，栈不够就 [morestack](https://github.com/golang/go/blob/master/src/runtime/stack.go) 整栈拷贝**。换来的是「普通函数就能阻塞」，标准库不用出两套。

### 2.3 和几个主流实现逐项比

| | Go goroutine | Python asyncio / JS | Kotlin coroutine | Lua coroutine | Java 虚拟线程 |
|---|---|---|---|---|---|
| 栈 | 有栈，2KB 起 | 无栈状态机 | 无栈状态机 | 有栈 | 有栈，按需 |
| 颜色 | 无 | 有（`async`/`await`） | 有（`suspend`） | 无，但要显式 `yield` | 无 |
| 调度 | GMP，work stealing | 单线程事件循环（默认可多 loop） | Dispatcher（Default/IO/Main） | 调用方 `resume`，无调度器 | JVM + carrier |
| 抢占 | 有（信号） | 无，一个 CPU 死循环卡死 loop | 协作，计算密集要自己切 | 无 | 阻塞点卸载，纯计算弱 |
| 取消 | `context` | `CancelledError` / `AbortController` | `Job.cancel` + `CancellationException` | 无标准 | interrupt / Structured Concurrency |
| 适用 | 服务端万级并发 IO | IO 密集、和生态绑死 | Android / 后端都有 | 游戏脚本、嵌入 | 改造现有同步 Java |

**Kotlin 是最容易被拿来对标的**：`launch`/`async` 看起来像 `go`，但 `suspend` 会染色，调度器要自己选，取消靠异常。Go 把这三件事收进运行时和 context，库作者更难「选错 Dispatcher」。

**Lua 是最容易被误认成 Go 的**：都有栈、都能在用户态切换，但 Lua 是**非对称、协作式、无调度器**——`resume` 的人是调用方，一个协程死循环就占死。Go 把调度权交给运行时，这是本质差别。

### 2.4 面试里常被追的三句

**Q：goroutine 切换一定比协程库快吗？**
不一定。无栈协程切换只恢复少量寄存器和状态机 PC，理论上比 Go 的栈切换更轻。Go 赢在**不用染色、能抢占、和 IO/GC 集成**，不是单次 switch 的纳秒数。

**Q：为什么 Go 不做成无栈的？**
无栈必须改语言（`async` 关键字）或改调用约定，和「普通函数就能阻塞」的目标冲突。Go 1.0 就赌了有栈 + 运行时拷贝栈；后来用连续栈修掉分段栈的 hot split，1.14 补上抢占，这条路已经自洽。

**Q：死循环会怎样？**
- asyncio / 早期 Go：loop 或调度器卡死，GC 都进不去。
- 现在的 Go：sysmon 发 `SIGURG` 抢占，见 [GMP 抢占](../gmp.md)。
- Kotlin：占住那个 Dispatcher 的线程，IO 调度器还活着，Default 可能被掏空。
- Lua：直到 `yield`。

---

## 3. error vs exception

### 3.1 两种模型

```go
// Go：错误是返回值，调用方必须看见
f, err := os.Open(path)
if err != nil {
    return fmt.Errorf("open %s: %w", path, err)
}
```

```java
// Java：错误是控制流，默认沿栈往上炸
try {
    var f = new FileInputStream(path);
} catch (IOException e) {
    throw new UncheckedIOException("open " + path, e);
}
```

| | error（Go） | exception（Java / Python / C#） |
|---|---|---|
| 本质 | 普通值，实现 `error` 接口 | 栈展开 + 类型匹配的非局部跳转 |
| 调用方 | 签名里看得见，漏处理是风格问题（`_ = f()`） | 未捕获就终止当前线程 / 进程 |
| 成本（失败路径） | 一次返回 + 包装，纳秒～几十纳秒 | 填栈、展开、匹配 catch，微秒级，失败是热路径时很贵 |
| 成本（成功路径） | 多一个返回值，可被寄存器消掉 | 零（不抛就不付） |
| 堆栈 | 标准库默认没有，要自己采 | 异常对象自带 |
| 组合 | `%w`、[errors.Is](https://pkg.go.dev/errors#Is) / [As](https://pkg.go.dev/errors#As) / [Join](https://pkg.go.dev/errors#Join) | cause chain、多个 catch、`try-with-resources` |
| 控制流 | 正向写，失败立刻 `return` | 成功路径干净，失败路径藏在另一边 |

Go 并不是「没有异常」：[panic](./defer.md#4-panic-与-recover) 就是异常，只是被规定成**编程错误**（空指针、下标越界、不变量坏了），不是业务失败。`recover` 只在 `defer` 里生效，而且拦不住 fatal（并发写 map、死锁）。这是刻意把两条路分开。

### 3.2 为什么 Go 选 error

官方和社区反复讲过的几条，面试按这个顺序说就稳：

1. **控制流可见**。`if err != nil` 啰嗦，但「这里会失败、失败怎么走」写在页面上。异常让成功路径好看，代价是调用点看不出会不会炸，Java 的受检异常想补这一点，结果把签名污染得更厉害。
2. **失败是常态**。网络、磁盘、解码失败不是「例外」，用例外机制表达会把昂贵的栈展开变成热路径。error 的成功路径和失败路径成本接近。
3. **错误是值，能当数据传**。可以放进 channel、放进 `[]error`、用 [errors.Join](https://pkg.go.dev/errors#Join) 合并、在包边界翻译成领域错误。异常当数据传要包进 `CompletionException` 这类壳。
4. **不想要隐藏的控制流**。`try`/`?`/`check` 提案争论了七年，2025 年 Go 团队发文宣布**不再为错误处理加语法糖**，理由就是始终达不成共识，而现有写法足够清楚。见 [error 篇第 6 节](./error.md#6-if-err--nil-写得烦怎么办)。

### 3.3 两边各自的坑（追问用）

**Go 的坑**

- 漏检查：`_ = f()` 或只用日志不返回，错误被吞。靠 `errcheck` / golangci-lint。
- [非空的 nil 接口](./interface.md#2-最经典的坑非空的-nil-接口)：`var p *MyError; return p` 让 `err != nil` 为 true。
- 没有堆栈：线上要在最内层采一次，见 [错误堆栈](./error.md#5-错误堆栈)。
- 包装过度或断裂：`%v` 当 `%w` 用，调用方 `errors.Is` 失败。

**异常的坑**

- 用异常做控制流（`throw` 当 break），既慢又难读。
- 受检异常导致「捕获后空着」或包成 RuntimeException 往上抛，类型信息丢了。
- `catch (Exception e)` 一把梭，把编程错误和业务失败混在一起——这正是 Go 用 panic/error 要拆开的东西。
- 异步里异常容易丢（线程池 `execute` 不取 `Future`），Go 的等价物是「没人收的 error channel」或「goroutine 里 panic 没 recover」。

### 3.4 对照着答「Java 的 catch 和 errors.As 像不像」

像，都是「按类型从一串失败信息里取出结构化内容」。不像的是机制：

```go
var pe *os.PathError
if errors.As(err, &pe) { // 沿 Unwrap 链找，不跳栈
    log.Println(pe.Path)
}
```

```java
} catch (FileNotFoundException e) { // 栈展开停在这个帧
    log.info(e.getMessage());
}
```

[errors.As](https://pkg.go.dev/errors#As) / Go 1.26 的 [errors.AsType](https://pkg.go.dev/errors#AsType) 是普通函数调用；`catch` 是运行时沿着栈帧找 handler。所以 Go 的错误处理**不会因为多包一层就突然变贵**，Java 的 `catch` 本身不贵，**抛的时候**贵。

### 3.5 怎么答「你觉得哪种更好」

不要站队。更好的回答是**匹配失败率**：

- 失败是业务常态（IO、校验、下游超时）→ 值更好，Go 选对了。
- 失败几乎不该发生（断言、不变式）→ 异常更好，Go 用 panic，Java 用 RuntimeException，其实收敛了。
- 真正讨厌的是「用一种机制表达两种失败」。Go 的问题是有人用 panic 当业务错误；Java 的问题是有人用异常当普通分支。

工程折中两边都在长：Java 越来越多返回 `Optional` / `Result` 类型；Go 的 `if err != nil` 靠 IDE 折叠和「错误只处理一次」的纪律减噪。谁也不该指望语言再变一次来拯救自己。

---

## 4. 三道题串起来的答法（2 分钟版）

可以按这个口播，面试官一般不会再往下挖除非你说错：

1. **并发实体**：Go 从 1.0 就是 M:N + 小栈 + 运行时调度；传统 Java 是 1:1 平台线程。Loom 之后 Java 也有虚拟线程，**「能开多少并发」不再是 Go 的独占优势**。
2. **和协程库的差别**：goroutine 有栈、不染色、可抢占；asyncio/Kotlin 是无栈状态机，函数有颜色，调度器要自己挑。Go 付的是栈拷贝，换的是标准库只有一套。
3. **错误**：失败当值返回，控制流可见、成本稳定；真正的崩溃才 panic。异常把「罕见失败」处理得很漂亮，但把「常态失败」变贵、变隐式。Go 团队已经决定不在语法上再改一次。

然后主动补一句自己的案例（一次 goroutine 泄漏、一次把 Java 异常吞掉导致的事故、一次 context 取消没传到下游），开放题就收住了。

---

## 参考

- [Go Memory Model](https://go.dev/ref/mem)
- [JEP 444: Virtual Threads](https://openjdk.org/jeps/444)
- [What Color is Your Function](https://journal.stuffwithstuff.com/2015/02/01/what-color-is-your-function/)
- [Error handling and Go](https://go.dev/blog/error-handling-and-go)
- [Go 官方：不再为错误处理增加语法（2025）](https://go.dev/blog/error-syntax)
- [GMP 调度模型（本仓库）](../gmp.md)
