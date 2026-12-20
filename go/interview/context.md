# context 面试题

> context 是 Go 服务端代码的骨架，考点在「取消是怎么传播的」「WithValue 该不该用」「不 cancel 会怎样」。

## 速查表

| 问题 | 一句话答案 |
|------|-----------|
| 解决什么问题 | 跨 API/goroutine 传递**取消信号、超时、请求域数据** |
| 四个方法 | `Deadline()` `Done()` `Err()` `Value()` |
| 取消怎么传播 | 树形结构，父 cancel 会递归 cancel 所有子节点 |
| 必须 cancel 吗 | 必须。`defer cancel()`，否则 context 和定时器会泄漏 |
| Done() 返回什么 | 一个 channel，取消时被 **close**（广播给所有等待者） |
| 能不能存进结构体 | 除极少数例外（如 `http.Request`），一律作为函数第一个参数传递 |

---

## 1. 接口与四种实现

```go
type Context interface {
	Deadline() (deadline time.Time, ok bool) // 截止时间
	Done() <-chan struct{}                   // 取消信号，被 close 表示取消
	Err() error                              // Canceled / DeadlineExceeded
	Value(key any) any                       // 请求域数据
}
```

| 实现 | 构造函数 | 说明 |
|------|---------|------|
| `backgroundCtx` / `todoCtx` | `Background()` / `TODO()` | 根节点，永不取消。`TODO` 语义是"还没想好用哪个" |
| `cancelCtx` | `WithCancel` | 手动取消 |
| `timerCtx` | `WithTimeout` / `WithDeadline` | 内含 `time.Timer`，到点自动 cancel（继承 cancelCtx） |
| `valueCtx` | `WithValue` | 携带一个 kv，没有取消能力 |
| `withoutCancelCtx` | `WithoutCancel`（Go 1.21） | 剥离取消信号但保留 Value |
| `afterFuncCtx` | `AfterFunc`（Go 1.21） | 取消时异步执行回调 |

---

## 2. 取消是怎么传播的

context 是一棵树，`WithCancel(parent)` 把新节点挂到父节点的 `children` 集合里。

调用链：`WithCancel` → `propagateCancel`（把自己注册进最近的可取消祖先） → 父节点 `cancel()` 时遍历 `children` 递归调用子节点的 `cancel()` → `close(done)` 广播。

```go
func (c *cancelCtx) cancel(removeFromParent bool, err, cause error) {
	c.mu.Lock()
	if c.err != nil { c.mu.Unlock(); return } // 已取消，幂等
	c.err = err
	close(c.done)                    // 广播：所有 <-ctx.Done() 同时返回
	for child := range c.children {
		child.cancel(false, err, cause) // 递归取消子节点
	}
	c.children = nil
	c.mu.Unlock()
	if removeFromParent {
		removeChild(c.Context, c)    // 从父节点摘除，防止内存泄漏
	}
}
```

**三个结论**：
1. **取消只向下传播，不向上**。子 context 取消不影响父和兄弟。
2. `cancel` 是**幂等**的，多次调用安全。第一次的原因会被保留。
3. `Done()` 用 close 而非发送值，因为要**一对多广播**。

**为什么必须 `defer cancel()`？**
- `WithCancel` 的子节点会被父节点持有引用，不 cancel 就一直挂在父节点的 children 里，请求结束了也不释放 → 内存泄漏。
- `WithTimeout` 还会额外泄漏一个 `time.Timer`，直到超时才释放。高 QPS 下这会累积成明显的内存和 timer 堆开销。
- `go vet` 的 `lostcancel` 检查能发现「cancel 未被调用」。

```go
ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
defer cancel() // 即使正常返回也要调用，用来提前释放资源
```

---

## 3. 正确使用姿势

```go
// ✅ 作为第一个参数，命名为 ctx
func GetUser(ctx context.Context, id int64) (*User, error)

// ✅ 每个可能耗时的操作都要能被取消
func worker(ctx context.Context, jobs <-chan Job) {
	for {
		select {
		case <-ctx.Done():
			return           // 及时退出，避免 goroutine 泄漏
		case j, ok := <-jobs:
			if !ok { return }
			process(ctx, j)  // 继续往下传，形成取消链
		}
	}
}

// ✅ 数据库、HTTP 调用都要传 ctx，超时才能真正生效
row := db.QueryRowContext(ctx, "SELECT ...")
req, _ := http.NewRequestWithContext(ctx, "GET", url, nil)

// ❌ 不要传 nil
// ❌ 不要存进结构体字段（会让生命周期不可控）
type Service struct{ ctx context.Context } // 反模式

// ❌ 不要在拿到 ctx 后忽略它的超时，自己另起一个更长的超时
```

**长耗时任务里的检查点**：

```go
for i, item := range items {
	if i%100 == 0 { // 不必每次都查，有开销
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}
	}
	process(item)
}
```

**异步任务不该直接用请求的 ctx**：

```go
// ❌ HTTP 请求返回后 ctx 立刻被取消，后台任务被误杀
go sendEmailAsync(r.Context(), user)

// ✅ Go 1.21+：剥离取消信号但保留 traceID 这类 Value
go sendEmailAsync(context.WithoutCancel(r.Context()), user)

// ✅ 或者给异步任务独立的超时
asyncCtx, cancel := context.WithTimeout(context.Background(), time.Minute)
go func() { defer cancel(); sendEmailAsync(asyncCtx, user) }()
```

---

## 4. WithValue 的争议

```go
// key 必须是自定义的非导出类型，防止跨包冲突
type ctxKey struct{} // 空结构体做 key，零分配且全局唯一
// 或 type ctxKey string; const traceIDKey ctxKey = "traceID"

func WithTraceID(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, ctxKey{}, id)
}

func TraceIDFrom(ctx context.Context) (string, bool) {
	id, ok := ctx.Value(ctxKey{}).(string)
	return id, ok
}
```

**为什么 key 不能用 string 字面量？** `ctx.Value("user")` 在不同包里可能撞车，后写的覆盖先写的，而且编译器完全查不出来。用非导出类型能保证只有本包能构造这个 key。

**性能特征**：`valueCtx` 是**链表**结构，`Value` 查找是 O(n) 逐层向上遍历。挂几十个值会让每次读都变慢，热路径上要注意。

**该放什么**：
- ✅ 请求 ID、trace ID、用户身份、语言/租户等**贯穿调用链的元数据**
- ❌ 函数的必需参数（应该显式声明，否则编译期查不出漏传）
- ❌ 可选配置、数据库连接、logger 实例（用依赖注入）

原则：**去掉 ctx 里的值后，函数应该还能跑（只是少了些附加信息）**。做不到就说明它应该是显式参数。

---

## 5. Go 1.20+ 的新增能力

```go
// Cause：拿到取消的"根本原因"，而不只是笼统的 context.Canceled（Go 1.20）
ctx, cancel := context.WithCancelCause(ctx)
cancel(errors.New("upstream returned 503"))
fmt.Println(ctx.Err())              // context.Canceled
fmt.Println(context.Cause(ctx))     // upstream returned 503

// 带原因的超时（Go 1.21）
ctx, cancel := context.WithTimeoutCause(ctx, time.Second, ErrSlowDownstream)

// AfterFunc：取消时触发清理，不用自己开 goroutine 守着 Done（Go 1.21）
stop := context.AfterFunc(ctx, func() { conn.Close() })
defer stop() // 返回 false 表示回调已经跑过或已被停止

// WithoutCancel：继承 Value，丢弃取消（Go 1.21）
bgCtx := context.WithoutCancel(ctx)
```

`context.Cause` 在排查「到底是谁取消了我」时非常有用，微服务链路里强烈建议用 `WithCancelCause` 替代 `WithCancel`。

---

## 6. 高频小题

**Q：`ctx.Err()` 有哪几种返回值？**
未取消返回 nil；主动取消返回 `context.Canceled`；超时返回 `context.DeadlineExceeded`。判断超时用 `errors.Is(err, context.DeadlineExceeded)`。

**Q：父 context 的超时比子的长/短会怎样？**
以**先到期的那个**为准。`WithTimeout(parent, 10s)` 而 parent 只剩 2s，则实际 2s 就取消——`WithDeadline` 内部会取两者中较早的 deadline。所以「链路总超时」天然向下收敛，这也是超时要从入口一路传下去的原因。

**Q：`Background()` 和 `TODO()` 有区别吗？**
运行时行为完全相同，都是空 context。区别是语义：`Background` 用于 main/init/测试等确定的根，`TODO` 表示"这里应该有个 ctx，但还没接上"，方便后续 grep 出来补全。

**Q：ctx 被取消后，正在执行的操作会立刻停止吗？**
不会。context 只是**发信号**，没有强制中断的能力。必须由代码主动 select `Done()` 或调用支持 ctx 的底层 API（如 `QueryContext`、`http.Request`）才会真正中断。这是最容易被误解的一点。

**Q：怎么给已有的阻塞函数加超时？**

```go
func withTimeout(ctx context.Context, f func() (int, error)) (int, error) {
	type result struct {
		v   int
		err error
	}
	ch := make(chan result, 1) // 缓冲 1：超时返回后发送方也能写完退出，避免泄漏
	go func() {
		v, err := f()
		ch <- result{v, err}
	}()
	select {
	case r := <-ch:
		return r.v, r.err
	case <-ctx.Done():
		return 0, ctx.Err() // 注意：f 仍在后台跑，只是结果被丢弃
	}
}
```
⚠️ 这只是「调用方不再等待」，被包装的函数**依然在消耗资源**。真正的取消必须由 f 自己支持 ctx。

**Q：context 是并发安全的吗？** 是。context 一旦创建就不可变，`WithXxx` 都是返回新节点，所以可以自由地在多个 goroutine 间共享。

---

## 7. 手写题：实现一个精简版 cancelCtx

```go
// myCancelCtx 精简版可取消 context，用于理解取消传播机制
//
// 实现要点：
// 1. done channel 用 close 广播，天然支持多接收者且幂等
// 2. cancel 时先记录错误再 close，保证 Err() 和 Done() 的可见性顺序
// 3. 用 mutex 保护并发 cancel，close 只执行一次
type myCancelCtx struct {
	context.Context               // 嵌入父 context，复用 Deadline/Value
	mu   sync.Mutex
	done chan struct{}
	err  error
}

func WithCancel(parent context.Context) (context.Context, func()) {
	c := &myCancelCtx{Context: parent, done: make(chan struct{})}
	// 监听父节点取消，向下传播
	if parent.Done() != nil {
		go func() {
			select {
			case <-parent.Done():
				c.cancel(parent.Err())
			case <-c.done:
			}
		}()
	}
	return c, func() { c.cancel(context.Canceled) }
}

func (c *myCancelCtx) Done() <-chan struct{} { return c.done }

func (c *myCancelCtx) Err() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.err
}

func (c *myCancelCtx) cancel(err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.err != nil {
		return // 幂等
	}
	c.err = err
	close(c.done)
}
```

**追问：标准库为什么不用 goroutine 监听父节点？** 因为每个 context 都开一个 goroutine 成本太高。标准库的做法是把子节点**注册**到最近的可取消祖先的 `children` map 里，父节点取消时同步遍历调用，零额外 goroutine。只有当父 context 是「自定义实现且无法识别」时才退化成上面这种 goroutine 监听方案。

---

## 参考

- [Go Concurrency Patterns: Context](https://go.dev/blog/context)
- [context 包文档](https://pkg.go.dev/context)
- [context 源码](https://github.com/golang/go/blob/master/src/context/context.go)
