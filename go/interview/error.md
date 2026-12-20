# 错误处理面试题

> 考点从「`if err != nil` 写得烦不烦」这种开放题，到 `errors.Is/As` 的语义细节都有。
> 相关：[非空的 nil 接口](./interface.md#2-最经典的坑非空的-nil-接口)、[panic/recover](./defer.md)、[error vs exception](./compare.md#3-error-vs-exception)。

## 速查表

| 问题 | 一句话答案 |
|------|-----------|
| error 是什么 | 一个只有 `Error() string` 方法的接口，错误就是普通值 |
| `%w` 和 `%v` 区别 | `%w` 保留原错误可被 `Is/As` 追溯；`%v` 只是格式化成文本，链断了 |
| `errors.Is` vs `==` | `Is` 会沿 `Unwrap` 链逐层比较，还支持自定义 `Is` 方法 |
| 多个错误合并 | Go 1.20 的 `errors.Join`，或 `fmt.Errorf` 里写多个 `%w` |
| 何时 panic | 只在「不变量被破坏、无法继续」时；库对外一律返回 error |
| 标准库有堆栈吗 | 没有。需要堆栈自己包一层或用第三方库 |

---

## 1. 错误就是值

```go
type error interface {
	Error() string
}
```

三种造错误的方式：

```go
// 1. 哨兵错误（包级变量，供调用方比较）
var ErrNotFound = errors.New("not found")

// 2. 自定义错误类型（需要携带结构化信息时）
type ValidationError struct {
	Field string
	Msg   string
}

func (e *ValidationError) Error() string {
	return fmt.Sprintf("field %s: %s", e.Field, e.Msg)
}

// 3. 内联格式化
return fmt.Errorf("parse config %q: %w", path, err)
```

**`errors.New("x") == errors.New("x")` 吗？** 不等。`errors.New` 返回 `*errorString` 指针，比较的是地址，两次调用是两个对象。这个设计是刻意的——防止不同包里同名错误被误判相等。

---

## 2. 错误包装与 Is / As / Unwrap（Go 1.13+）

```go
var ErrNotFound = errors.New("not found")

func getUser(id int) (*User, error) {
	u, err := db.Query(id)
	if err != nil {
		// %w 把 err 包进去，形成错误链
		return nil, fmt.Errorf("getUser(%d): %w", id, err)
	}
	return u, nil
}

// 调用方
_, err := getUser(1)
if errors.Is(err, ErrNotFound) {         // 沿链找是否有 ErrNotFound
	// ...
}

var ve *ValidationError
if errors.As(err, &ve) {                 // 沿链找第一个能赋值给 *ValidationError 的
	fmt.Println(ve.Field)
}
```

**三个函数的分工**：

| 函数 | 用途 | 注意 |
|------|------|------|
| [errors.Unwrap](https://pkg.go.dev/errors#Unwrap) | 剥一层 | 一般不直接用，用 Is/As |
| [errors.Is](https://pkg.go.dev/errors#Is) | 判断链上**是不是**某个特定错误值 | 用于哨兵错误 |
| [errors.As](https://pkg.go.dev/errors#As) | 从链上**取出**某个类型的错误 | 第二参数必须是指向错误类型的指针 |

**自定义匹配逻辑**：给错误类型实现 `Is(target error) bool` 或 `As(any) bool`，`errors.Is/As` 会优先调用它。

```go
type HTTPError struct{ Code int }

func (e *HTTPError) Error() string { return http.StatusText(e.Code) }

// 让所有 4xx 都能被 errors.Is(err, ErrClient) 匹配到
func (e *HTTPError) Is(target error) bool {
	t, ok := target.(*HTTPError)
	return ok && t.Code/100 == e.Code/100
}
```

**Go 1.20 起支持多重包装**：

```go
err := fmt.Errorf("a: %w, b: %w", err1, err2) // 多个 %w
err := errors.Join(err1, err2, nil)           // nil 会被忽略；全 nil 则返回 nil
// Unwrap() []error 形式的链，Is/As 会做树形遍历
```

**Go 1.26 新增 [errors.AsType](https://pkg.go.dev/errors#AsType)**：`errors.As` 的泛型版，少写一个变量声明。

```go
if pe, ok := errors.AsType[*fs.PathError](err); ok {
	fmt.Println(pe.Path)
}
```

---

## 3. 什么时候该包装，什么时候不该

**包装的价值**：每层加上「我在做什么」，最终的错误信息自带一条调用路径。

```
getUser(42): query users: dial tcp 10.0.0.1:3306: connect: connection refused
```

**规则**：
1. **每层只包装一次，加的是上下文不是重复**。`fmt.Errorf("failed to get user: %w", err)` 里的 "failed to" 是废话，因为整条链拼出来会变成 "failed to A: failed to B: failed to C"。约定：小写开头、不加标点、只写"做了什么"。
2. **错误只处理一次**：要么记日志，要么向上返回，别又打日志又返回（同一个错误会被打印 N 遍）。
3. **要不要暴露 `%w`** 是 API 契约的一部分。用 `%w` 就等于承诺「下层错误类型是我的公开接口」，以后想换实现会破坏兼容；不想承诺就用 `%v` 断链。
4. **跨越模块边界时转换错误**：DAO 层的 `gorm.ErrRecordNotFound` 不应该泄漏到 HTTP handler，在 repository 层翻译成领域错误。

```go
func (r *userRepo) GetByID(ctx context.Context, id uint) (*User, error) {
	var u User
	if err := r.db.WithContext(ctx).First(&u, id).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrUserNotFound // 翻译成领域错误
		}
		return nil, fmt.Errorf("query user %d: %w", id, err)
	}
	return &u, nil
}
```

---

## 4. 哨兵错误的缺点与替代

```go
// 哨兵错误：调用方必须 import 你的包才能判断
var ErrNotFound = errors.New("not found")
```

问题：
- 形成 API 依赖，改名/删除是破坏性变更
- 无法携带上下文（哪个 id 没找到？）
- 大量哨兵会变成全局常量池

**替代方案：行为断言（behavior assertion）** —— 不关心具体是哪个错误，只关心它「能不能重试」：

```go
type temporary interface{ Temporary() bool }

func isTemporary(err error) bool {
	var t temporary
	return errors.As(err, &t) && t.Temporary()
}
```

**统一错误码（微服务常见做法）**：

```go
type AppError struct {
	Code    string `json:"code"`     // 业务错误码，前端据此分支
	Message string `json:"message"`  // 面向用户的文案
	cause   error  `json:"-"`        // 内部原因，不外泄
}

func (e *AppError) Error() string { return e.Code + ": " + e.Message }
func (e *AppError) Unwrap() error { return e.cause }

func (e *AppError) Wrap(err error) *AppError {
	return &AppError{Code: e.Code, Message: e.Message, cause: err}
}

var (
	ErrInvalidParam = &AppError{Code: "INVALID_PARAM", Message: "参数错误"}
	ErrUnauthorized = &AppError{Code: "UNAUTHORIZED", Message: "未授权"}
)
```

关键设计：**对外只暴露 Code + Message，内部原因通过 Unwrap 保留给日志**，避免把 SQL 语句、内网 IP 泄漏给客户端。

---

## 5. 错误堆栈

标准库的 error 不带堆栈，官方理由是「每层包装时加的上下文比机器生成的堆栈更有信息量，且堆栈很贵」。实践中排查线上问题还是想要堆栈：

```go
// 方案 1：github.com/pkg/errors（已归档，但仍广泛使用）
err = errors.WithStack(err)
fmt.Printf("%+v\n", err)

// 方案 2：自己在最底层包一次（推荐，可控且零依赖）
type stackErr struct {
	err   error
	stack []byte
}

func WithStack(err error) error {
	if err == nil {
		return nil
	}
	var se *stackErr
	if errors.As(err, &se) { // 已有堆栈就不重复采集
		return err
	}
	return &stackErr{err: err, stack: debug.Stack()}
}

func (e *stackErr) Error() string { return e.err.Error() }
func (e *stackErr) Unwrap() error { return e.err }
```

**要点**：堆栈只在**错误产生的最内层**采集一次，`debug.Stack()` 不便宜（微秒级），别每层都调。

---

## 6. `if err != nil` 写得烦怎么办？

这是开放题，考察的是有没有独立思考。可以答：

**语言层面**：Go 团队在 2025 年公开表示**不再推进错误处理的语法糖**（`try`、`check/handle` 等提案全部搁置），理由是社区始终无法就任何一个方案达成共识，而现有写法虽然啰嗦但足够清晰。所以「等语言改进」不是答案。

**工程层面能做的**：

```go
// 1. 提前 return，减少嵌套（happy path 靠左）
if err != nil {
	return err
}
// 正常逻辑继续

// 2. 把重复的错误检查收进一个类型（标准库 bufio.Scanner / sql.Rows 的做法）
type Writer struct {
	w   io.Writer
	err error
}

func (w *Writer) Write(p []byte) {
	if w.err != nil { // 出错后所有操作变成 no-op
		return
	}
	_, w.err = w.w.Write(p)
}

func (w *Writer) Err() error { return w.err }

// 3. errgroup 聚合并发错误
g, ctx := errgroup.WithContext(ctx)
g.Go(func() error { return taskA(ctx) })
g.Go(func() error { return taskB(ctx) })
if err := g.Wait(); err != nil { }

// 4. 用 defer 统一包装
func doSomething() (err error) {
	defer func() {
		if err != nil {
			err = fmt.Errorf("doSomething: %w", err)
		}
	}()
	// ...
}
```

---

## 7. 高频小题

**Q：`io.EOF` 算错误吗？**
它是流结束的**正常信号**，不是异常。`Read` 返回 `io.EOF` 时必须先处理已读到的 n 字节。`io.ReadFull` 在读到部分数据时返回 `io.ErrUnexpectedEOF`，两者要分开处理。

**Q：`err.Error()` 会不会 panic？**
`err` 为 nil 时会。所以永远先判 `if err != nil` 再取 `.Error()`，日志里也用 `%v`（对 nil 打印 `<nil>`）而不是 `err.Error()`。

**Q：错误信息该用中文还是英文？**
面向开发者的（日志、内部错误链）用英文小写不带标点，符合标准库惯例；面向终端用户的走独立的 Message 字段做国际化。

**Q：`errors.Is(err, nil)` 返回什么？**
`err` 为 nil 时 true，否则沿链找不到 nil 返回 false。别用它判空，直接 `err == nil`。

**Q：怎么给 error 加重试语义？**

```go
// 用类型/接口标记可重试，配合指数退避
func Retry(ctx context.Context, attempts int, f func() error) error {
	var err error
	for i := 0; i < attempts; i++ {
		if err = f(); err == nil || !isTemporary(err) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Duration(1<<i) * 100 * time.Millisecond):
		}
	}
	return fmt.Errorf("after %d attempts: %w", attempts, err)
}
```
注意退避要加抖动（jitter），否则大量客户端会同时重试形成二次冲击。

---

## 参考

- [Error handling and Go](https://go.dev/blog/error-handling-and-go)
- [Working with Errors in Go 1.13](https://go.dev/blog/go1.13-errors)
- [Go 官方：不再为错误处理增加语法（2025）](https://go.dev/blog/error-syntax)
- [errors 包文档](https://pkg.go.dev/errors)
