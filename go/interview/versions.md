# Go 版本特性面试题

> 「你用的 Go 版本有什么新特性」是筛选「只会写业务」和「关注语言演进」的高效问题。
> 本文按版本整理关键变更，并展开几个必考的重点。**最后更新：Go 1.26（2026-02-10 发布）**。

## 一句话版本地图

| 版本 | 发布 | 一句话记忆点 |
|------|------|-------------|
| 1.11 | 2018.08 | Go Module 实验性引入、WebAssembly |
| 1.13 | 2019.09 | **错误包装 `%w`**、`errors.Is/As`、defer 改栈分配、默认走 GOPROXY |
| 1.14 | 2020.02 | **基于信号的异步抢占**、defer 开放编码、Module 正式默认 |
| 1.16 | 2021.02 | **`//go:embed`**、`io/fs`、`go install pkg@version` |
| 1.17 | 2021.08 | **寄存器传参**（性能 +5%）、`//go:build` 新语法、模块图裁剪 |
| 1.18 | 2022.03 | **泛型**、模糊测试、workspace、`any` |
| 1.19 | 2022.08 | **`GOMEMLIMIT`** 软内存上限、`atomic.Int64` 等类型、内存模型文档 |
| 1.20 | 2023.02 | `errors.Join`、多重 `%w`、`unsafe.String/SliceData`、PGO 预览 |
| 1.21 | 2023.08 | **`min`/`max`/`clear` 内建**、`log/slog`、`slices`/`maps`/`cmp`、**PGO 正式**、toolchain 自动管理 |
| 1.22 | 2024.02 | **for 循环变量每轮新建**、`range` 整数、`net/http` 路由增强、`math/rand/v2` |
| 1.23 | 2024.08 | **`range over func` 迭代器**、`iter`/`unique` 包、Timer 行为修正 |
| 1.24 | 2025.02 | **map 换成 Swiss Table**、泛型类型别名、`sync.Map` 改 HashTrieMap、`go tool` 指令、`weak`/`os.Root` |
| 1.25 | 2025.08 | **`testing/synctest` 正式**、Green Tea GC 实验、**容器感知 GOMAXPROCS**、`json/v2` 实验、`WaitGroup.Go` |
| 1.26 | 2026.02 | **Green Tea GC 默认启用**、`new(expr)`、`errors.AsType`、`go fix` 重写成现代化工具、cgo 开销 -30% |

---

## 1. Go 1.22：for 循环变量的语义变更（最容易被问）

**变更前**（≤1.21）：循环变量在整个循环中**只有一个**，每轮迭代复用。

```go
for _, v := range []int{1, 2, 3} {
	go func() { fmt.Println(v) }() // 大概率打印 3 3 3
}
// 老写法必须：v := v  或  go func(v int){...}(v)
```

**变更后**（≥1.22）：**每轮迭代新建变量**，上面的代码输出 1/2/3（顺序不定）。

**生效条件**：由 `go.mod` 里的 `go` 指令决定。`go 1.22` 及以上才启用新语义，老模块升级工具链后行为不变——这是 Go 少见的「按模块版本切换语言语义」的机制，也是 Go 1 兼容性承诺的实现方式。

**面试延伸**：
- 这是 Go 历史上极少数**破坏性语义变更**，官方做了大量分析确认「依赖旧行为的代码几乎都是 bug」才敢改。
- 可用 `GOEXPERIMENT=loopvar`（1.21）或 `//go:build go1.22` 逐文件控制。
- **老项目升级时要注意**：如果代码里有 `defer` 或闭包**故意**依赖共享变量（极少见），行为会变。

同版本还有 `for range 整数`：

```go
for i := range 10 { fmt.Println(i) } // 0..9
for range 3 { doSomething() }        // 不需要变量时更清爽
```

---

## 2. Go 1.23：range over func（迭代器）

```go
import "iter"

// 返回一个迭代器
func Backward[T any](s []T) iter.Seq2[int, T] {
	return func(yield func(int, T) bool) {
		for i := len(s) - 1; i >= 0; i-- {
			if !yield(i, s[i]) { // yield 返回 false 表示调用方 break 了
				return
			}
		}
	}
}

// 像普通集合一样遍历
for i, v := range Backward([]string{"a", "b", "c"}) {
	fmt.Println(i, v)
}
```

三种签名：`iter.Seq[V] = func(yield func(V) bool)`、`iter.Seq2[K,V]`、以及无参的 `func(func() bool)`。

**为什么重要**：在此之前，自定义容器只能提供 `Next()` 方法或回调函数，写法各不相同。有了迭代器，**用户定义的类型可以直接用 `for range`**，标准库的 `maps.Keys`、`slices.Values`、`strings.SplitSeq`（1.24）都改成返回迭代器，做到惰性求值不分配中间切片。

⚠️ 迁移注意：`golang.org/x/exp/maps.Keys` 返回 `[]K`，标准库 `maps.Keys` 返回 `iter.Seq[K]`，切换时要用 `slices.Collect` / `slices.Sorted` 转换。

---

## 3. Go 1.24：map 换成 Swiss Table

查询命中快约 30%，内存略降，**业务代码零改动**。详见 [map 面试题](./map.md#2-go-124-起swiss-table)。

同版本其他值得说的：
- **泛型类型别名**：`type Set[T comparable] = map[T]struct{}` 终于合法。
- **`sync.Map` 换成 HashTrieMap**：写多场景性能大幅改善。
- **`weak` 包**：弱指针，配合 `runtime.AddCleanup`（替代有诸多陷阱的 `SetFinalizer`）实现缓存。
- **`os.Root`**：把文件操作限制在某个目录内，从根上防目录穿越攻击。
- **`go tool` 指令**：在 go.mod 里声明工具依赖，取代 `tools.go` 的空白导入 hack。
- **`encoding/json` 的 `omitzero` 标签**：终于能正确区分「零值」和「未设置」，解决了 `omitempty` 十年的语义混乱。

---

## 4. Go 1.25：synctest 与容器感知

**`testing/synctest` 正式发布**——测并发/超时代码的游戏规则改变者：

```go
func TestRetryBackoff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// 气泡内时间是虚拟的：所有 goroutine 阻塞时时钟瞬间跳到下一个定时器
		start := time.Now()
		retryWithBackoff(t.Context(), 5) // 真实要等几十秒
		fmt.Println(time.Since(start))   // 逻辑上过了几十秒，实际耗时几毫秒
		synctest.Wait()                  // 等气泡内所有 goroutine 阻塞，消除 flaky
	})
}
```
以前测超时逻辑要么 `time.Sleep` 拖慢 CI，要么自己抽象一层 Clock 接口污染业务代码，现在都不需要了。

**容器感知的 GOMAXPROCS**：运行时会读取 cgroup 的 CPU limit，K8s 里不再需要引入 [automaxprocs](https://github.com/uber-go/automaxprocs)。**这是很多线上性能问题的根因**——限 2 核的容器里按宿主机 64 核起调度，导致大量上下文切换和 GC worker 过多。

其他：`sync.WaitGroup.Go`（自动 Add/Done）、`runtime/trace.FlightRecorder`（持续录制、按需落盘）、`net/http.CrossOriginProtection`（内置 CSRF 防护）、`encoding/json/v2` 实验、Green Tea GC 实验。

---

## 5. Go 1.26：Green Tea GC 默认化

- **Green Tea GC 成为默认**，GC 开销降低 10%～40%，业务代码零改动。原理见 [GC 面试题](./gc-and-memory.md#5-green-tea-gcgo-125-实验--go-126-默认)。
- **`new` 接受表达式**：`p := new(42)` 直接得到 `*int`，`cfg.Timeout = new(30 * time.Second)`，告别 `func Ptr[T any](v T) *T` 这类样板。
- **泛型类型可自引用**：`type Node[T Node[T]]` 这类约束终于能写了。
- **`errors.AsType[T](err)`**：类型安全的 `errors.As`。
- **`go fix` 重写为现代化工具**：基于 analysis 框架的 ~24 个 modernizer，一键把老代码改写成新惯用法（比如 `interface{}` → `any`、手写循环 → `slices` 函数）。
- **cgo 基线开销降低约 30%**、`io.ReadAll` 快约 2 倍、pprof web UI 默认展示火焰图。
- 实验特性：`simd/archsimd`（SIMD 向量运算）、`runtime/secret`（安全擦除密钥内存）、`goroutineleak` profile（**运行时直接报告泄漏的 goroutine**，排查神器）。

---

## 6. 几个跨版本的重要机制

**toolchain 管理（1.21+）**：`go.mod` 里可以写 `toolchain go1.24.0`，当本地版本更低时 go 命令会**自动下载**对应工具链。配合 `go` 指令（语言版本）形成两层控制：`go 1.22` 决定语言语义，`toolchain` 决定用哪个编译器。

**版本支持策略**：官方只维护**最近两个大版本**的安全和 bug 修复。Go 1.26 发布后，1.24 就 EOL 了。生产环境保持在最近两个版本内是基本要求。

**Go 1 兼容性承诺**：老代码在新版本上仍能编译运行。破坏性变更通过 `go.mod` 的语言版本门控（如 loopvar）或 `GODEBUG` 开关（如 `GODEBUG=httplaxcontentlength=1`）提供过渡期。**面试可以聊这个机制的价值**——它是 Go 敢于持续改进运行时的底气。

---

## 7. 怎么答「你关注哪些新特性」

别背清单，挑 2～3 个**和你的工作真正相关**的展开，说清「解决了什么问题 + 你怎么用的」：

- 做**高并发服务**：Green Tea GC（1.26）+ 容器感知 GOMAXPROCS（1.25）+ PGO（1.21）——都是零代码改动的性能收益。
- 写**测试**：`testing/synctest`（1.25）让超时/重试逻辑的测试从 flaky 变确定性。
- 做**基础库**：泛型（1.18）+ `slices`/`maps`（1.21）+ 迭代器（1.23）大幅减少重复代码。
- 排查**线上问题**：`GOMEMLIMIT`（1.19）防 OOM、FlightRecorder（1.25）抓偶发毛刺、`goroutineleak` profile（1.26）查泄漏。

---

## 参考

- [Go 版本发布历史](https://go.dev/doc/devel/release)
- [Go 1.26 Release Notes](https://go.dev/doc/go1.26) / [Go 1.25](https://go.dev/doc/go1.25) / [Go 1.24](https://go.dev/doc/go1.24)
- [Go 1 兼容性承诺](https://go.dev/doc/go1compat)
