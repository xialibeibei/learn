# defer、panic、recover 面试题

> 这一块几乎全是「看代码写输出」的题，答对的关键是记住三条规则：
> **LIFO 出栈**、**参数注册时求值**、**return 不是原子操作**。

## 速查表

| 问题 | 一句话答案 |
|------|-----------|
| 执行时机 | 函数**返回前**（不是代码块结束），多个 defer 按后进先出 |
| 参数求值 | 注册 defer 那一刻就求值，闭包捕获的变量除外 |
| return 过程 | ① 给返回值赋值 → ② 执行 defer → ③ RET，所以命名返回值可被 defer 改 |
| 实现方式 | 1.13 栈上分配，1.14 起多数场景「开放编码」，开销降到 ns 级 |
| recover 生效条件 | 必须在 **defer 的函数体内直接调用**，且同一 goroutine |
| recover 不了什么 | fatal error：并发写 map、死锁、栈溢出、OOM |

---

## 1. 三条基本规则

```go
func main() {
	for i := 0; i < 3; i++ {
		defer fmt.Print(i, " ")
	}
} // 输出：2 1 0
```

规则一：**LIFO**，defer 被压进一条链表/栈，函数返回时逆序弹出。

```go
func main() {
	i := 0
	defer fmt.Println("A", i)        // 参数此刻求值 → 0
	defer func() { fmt.Println("B", i) }() // 闭包引用变量 → 执行时才读 → 1
	i++
}
// B 1
// A 0
```

规则二：**defer 语句的参数在注册时求值**，函数体（闭包）在执行时才跑。

```go
func f1() int {
	x := 5
	defer func() { x++ }()
	return x // 返回 5
}

func f2() (x int) {
	defer func() { x++ }()
	return 5 // 返回 6
}

func f3() (y int) {
	x := 5
	defer func() { x++ }()
	return x // 返回 5：y = x 已经赋值完，defer 改的是 x 不是 y
}

func f4() (x int) {
	defer func() (r int) { x++; return }() // defer 函数自身的返回值被丢弃
	return 1 // 返回 2
}
```

规则三：`return v` 会被编译成 **①`ret = v` → ②执行 defer → ③真正返回**。匿名返回值在第 ① 步就已经拷贝出去了，defer 改不到；命名返回值改的就是那个即将被返回的变量。

---

## 2. 循环里的 defer

```go
// 错误：所有文件到函数结束才关，长循环会耗尽 fd
func bad(paths []string) error {
	for _, p := range paths {
		f, err := os.Open(p)
		if err != nil {
			return err
		}
		defer f.Close()
		process(f)
	}
	return nil
}

// 正确：包一层函数，让 defer 在每轮结束时触发
func good(paths []string) error {
	for _, p := range paths {
		if err := func() error {
			f, err := os.Open(p)
			if err != nil {
				return err
			}
			defer f.Close()
			return process(f)
		}(); err != nil {
			return err
		}
	}
	return nil
}
```

golangci-lint 的 `gocritic` 有 `deferInLoop` 检查项，建议开启。

---

## 3. defer 的实现演进（性能题）

| 版本 | 实现 | 开销 |
|------|------|------|
| ≤1.12 | `deferproc` 在**堆**上分配 `_defer` 结构，挂到 g 的链表 | ~50ns，是普通调用的十几倍 |
| 1.13 | `deferprocStack`：`_defer` 分配在**栈**上 | 降约 30% |
| ≥1.14 | **开放编码（open-coded defer）**：编译器把 defer 调用直接内联到函数返回路径，用一个位图记录哪些 defer 需要执行 | ~1ns，接近直接调用 |

开放编码的生效条件（不满足则退回栈分配方案）：
1. 函数中 defer 数量 ≤ 8
2. `defer` 不出现在循环里
3. 没有禁用优化（未加 `-gcflags="-N -l"`）
4. `return` 语句数 × defer 数 ≤ 15

**结论**：现代 Go 里「defer 很慢所以别用」已经是过时经验。除非在纳秒级热循环里且已被 pprof 证实，否则该用就用，资源释放的正确性远比这点开销重要。

**panic 时怎么保证开放编码的 defer 也能执行？** 编译器会生成 `deferreturn` 相关元信息，栈展开时通过 [funcdata](https://github.com/golang/go/blob/master/src/runtime/panic.go) 找到位图并逐个调用。

---

## 4. panic 与 recover

```go
func safe() (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("panic recovered: %v\n%s", r, debug.Stack())
		}
	}()
	panic("boom")
}
```

**recover 生效的硬性条件**：

```go
// ❌ 不在 defer 中
recover()

// ❌ 在 defer 的嵌套函数里（不是直接调用）
defer func() { func() { recover() }() }()

// ❌ 跨 goroutine
go func() { panic("x") }() // 主 goroutine 的 recover 拦不住，进程崩溃

// ✅
defer func() { recover() }()
```

**panic 的执行过程**：
1. 停止当前函数后续语句
2. 按 LIFO 执行当前函数已注册的 defer
3. 有 defer 调用了 recover → panic 终止，从该函数正常返回
4. 没有 → 继续向调用栈上层展开，重复 2～3
5. 展开到栈顶仍无人 recover → 打印 panic 信息和所有 goroutine 栈，进程退出（exit code 2）

**recover 之后 panic 的信息还在吗？** `recover()` 返回 `panic()` 的参数。要拿调用栈必须在 recover 的同一个 defer 里调 `debug.Stack()`，因为栈还没被完全销毁。

---

## 5. 哪些崩溃 recover 不了？

以下是 **fatal error**（运行时 `throw`），不走 panic 机制，`recover` 一律无效：

- `concurrent map writes` / `concurrent map read and map write`
- `all goroutines are asleep - deadlock!`
- `stack overflow`（无限递归）
- `out of memory`
- 手动调用 `runtime.Goexit` 后无剩余 goroutine
- `unsafe` 引起的非法内存访问（可能直接 SIGSEGV）

**空指针解引用是 panic 还是 fatal？** 是 panic（`runtime error: invalid memory address or nil pointer dereference`），可以 recover，但通常说明有更深的 bug，recover 掉只是掩盖问题。

---

## 6. 工程实践

**该不该到处 recover？**

```go
// ✅ 应该 recover 的边界
// 1. HTTP/RPC 服务端中间件：单个请求 panic 不该拖垮整个进程
func Recovery() gin.HandlerFunc {
	return func(c *gin.Context) {
		defer func() {
			if r := recover(); r != nil {
				log.Printf("panic: %v\n%s", r, debug.Stack())
				c.AbortWithStatusJSON(500, gin.H{"error": "internal error"})
			}
		}()
		c.Next()
	}
}

// 2. 每个自己 go 出去的 goroutine 都要兜底，否则一个 panic 全进程死
func SafeGo(f func()) {
	go func() {
		defer func() {
			if r := recover(); r != nil {
				log.Printf("goroutine panic: %v\n%s", r, debug.Stack())
			}
		}()
		f()
	}()
}

// ❌ 不该做的：把 recover 当 try-catch，用 panic 做常规错误流程
```

原则：**panic 用于「程序无法继续」的不变量被破坏（编程错误）；可预期的失败一律用 error 返回**。库代码不应该把 panic 暴露给调用方，标准库里 `regexp.MustCompile` 这类 `Must` 前缀函数是仅有的例外（初始化期失败即崩溃）。

**defer 里的错误不要吞掉**：

```go
// ❌ 写文件时 Close 的错误可能包含"刷盘失败"，吞掉会丢数据还不知情
defer f.Close()

// ✅
defer func() {
	if cerr := f.Close(); cerr != nil && err == nil {
		err = cerr // 需要命名返回值 err
	}
}()
```

`errcheck` / golangci-lint 能检出被忽略的 `Close` 错误，见 [静态检查工具](../lint.md)。

---

## 7. 看代码说输出（自测）

```go
// 题 1
func main() {
	defer fmt.Println("1")
	defer fmt.Println("2")
	panic("boom")
	defer fmt.Println("3") // 不可达
}
// 2 / 1 / 然后 panic 栈
```

```go
// 题 2
func test() (result int) {
	defer func() { result *= 2 }()
	return 5
}
// 10
```

```go
// 题 3
func test() []int {
	s := []int{1, 2, 3}
	defer func() { s = append(s, 4) }() // 改的是局部变量，返回值已拷贝
	return s
}
// [1 2 3]
```

```go
// 题 4
func main() {
	var p *int
	defer func() {
		if r := recover(); r != nil {
			fmt.Println("recovered:", r)
		}
	}()
	fmt.Println(*p)
}
// recovered: runtime error: invalid memory address or nil pointer dereference
```

```go
// 题 5：defer 与 os.Exit
func main() {
	defer fmt.Println("never printed")
	os.Exit(0)
}
// 无输出：os.Exit 直接终止进程，不执行 defer
```

```go
// 题 6：多次 panic
func main() {
	defer func() { fmt.Println("recover:", recover()) }()
	defer func() { panic("second") }()
	panic("first")
}
// recover: second（后发生的 panic 会包住前一个，recover 拿到最新的那个）
```

---

## 参考

- [Defer, Panic, and Recover（官方博客）](https://go.dev/blog/defer-panic-and-recover)
- [runtime/panic.go 源码](https://github.com/golang/go/blob/master/src/runtime/panic.go)
- [Go 1.14 open-coded defer 提案](https://github.com/golang/proposal/blob/master/design/34481-opencoded-defers.md)
