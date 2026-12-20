# 接口面试题

> 接口是 Go 类型系统的核心考点，最经典的题是「明明返回了 nil，为什么 `err != nil`」。

## 速查表

| 问题 | 一句话答案 |
|------|-----------|
| 底层结构 | 带方法的接口是 `iface{tab *itab, data unsafe.Pointer}`；空接口是 `eface{_type, data}` |
| 接口何时为 nil | **类型和值都为 nil** 才是 nil，只有值为 nil 不算 |
| 实现方式 | 隐式实现（duck typing），编译期静态检查 |
| 方法集 | `*T` 含全部方法，`T` 只含值接收者方法 |
| 类型断言失败 | 单返回值形式 panic，comma-ok 形式返回零值 + false |
| 性能开销 | 动态派发无法内联、参数常逃逸到堆 |

---

## 1. 底层结构

```go
// runtime/runtime2.go
type iface struct {   // 有方法的接口
	tab  *itab
	data unsafe.Pointer // 指向具体值（值太大或非指针时指向堆上的拷贝）
}

type eface struct {   // 空接口 interface{} / any
	_type *_type
	data  unsafe.Pointer
}

type itab struct {
	inter *interfacetype // 接口类型
	_type *_type         // 具体类型
	hash  uint32         // 类型哈希，type switch 快速比较用
	_     [4]byte
	fun   [1]uintptr     // 变长：具体类型实现接口方法的函数指针表
}
```

**关键点**：
- 接口值 = 「类型信息 + 数据指针」两个字，`unsafe.Sizeof(any(nil)) == 16`。
- `itab` 由「接口类型 + 具体类型」唯一确定，运行时有全局 itab 缓存（哈希表），首次组合时生成，之后复用。
- `data` 永远是指针。把 `int` 这种值类型装箱进接口时，需要把值搬到堆上（小整数 0～255 有静态缓存 `runtime.staticuint64s` 可复用），这就是「装箱导致逃逸」的来源。

```go
func main() {
	var i any = 42
	// 42 需要一个地址才能被 data 指向 → 触发逃逸
}
// go build -gcflags="-m" 会看到：42 escapes to heap
```

---

## 2. 最经典的坑：非空的 nil 接口

```go
type MyError struct{}

func (e *MyError) Error() string { return "my error" }

func mayFail() error {
	var p *MyError = nil // 具体类型的 nil 指针
	return p             // 装箱成 error：tab=*MyError 的 itab，data=nil
}

func main() {
	err := mayFail()
	fmt.Println(err == nil) // false ！！！
}
```

**原因**：接口值有两部分，`err` 的类型部分是 `*MyError`（非 nil），只有数据部分是 nil，所以 `err != nil`。

**正确写法**：

```go
func mayFail() error {
	var p *MyError
	if somethingWrong {
		p = &MyError{}
		return p
	}
	return nil // 直接返回字面量 nil，接口两部分都为 nil
}
```

**工程规则**：
1. 函数返回 `error` 时，成功路径**直接 `return nil`**，不要 `return` 一个可能为 nil 的具体错误类型变量。
2. 不要把具体错误类型作为返回值类型（`func f() *MyError`），一律用 `error`。
3. `go vet` 的 `nilness` 分析器和 golangci-lint 的 `nilerr`/`nilnil` 检查能发现部分此类问题。

**判断接口是否"真 nil"**：

```go
func isNil(i any) bool {
	if i == nil {
		return true
	}
	v := reflect.ValueOf(i)
	switch v.Kind() {
	case reflect.Ptr, reflect.Map, reflect.Slice, reflect.Chan, reflect.Func, reflect.Interface:
		return v.IsNil()
	}
	return false
}
```
（能写出来说明理解到位，但生产代码里出现它通常意味着上游设计有问题。）

---

## 3. 类型断言与 type switch

```go
var i any = "hello"

s := i.(string)        // 断言失败会 panic
s, ok := i.(string)    // comma-ok：失败返回零值 + false，不 panic

switch v := i.(type) {
case nil:
	fmt.Println("nil")
case string:
	fmt.Println("string", len(v))
case int, int64:       // 多类型 case 中，v 仍是 any 类型
	fmt.Println("integer")
case fmt.Stringer:     // 可以断言到接口
	fmt.Println(v.String())
default:
	fmt.Printf("%T\n", v)
}
```

**追问：断言到接口和断言到具体类型有什么不同？**
- 断言到具体类型：比较 `_type` 指针是否相等，O(1)。
- 断言到接口：需要检查具体类型是否实现了目标接口的所有方法，首次要构造 itab（走 `getitab`），之后走缓存。

**追问：`.(type)` 只能用在 switch 里吗？** 是的，语法上只允许出现在 type switch 中。

**追问：Go 1.26 的 `errors.AsType` 是什么？**
`errors.As` 的泛型版本，把「先声明目标变量再传指针」简化掉：

```go
// 旧写法
var pe *fs.PathError
if errors.As(err, &pe) { use(pe) }

// Go 1.26
if pe, ok := errors.AsType[*fs.PathError](err); ok { use(pe) }
```

---

## 4. 接口的实现是隐式的

Go 没有 `implements` 关键字，只要方法集覆盖了接口就算实现。好处是「接口可以由使用方定义」，解耦调用方和实现方。

**编译期断言实现关系**（推荐写在包里做保险）：

```go
var _ io.Writer = (*MyWriter)(nil)  // 不满足就编译报错，零运行时开销
```

**接口组合**：

```go
type Reader interface{ Read(p []byte) (int, error) }
type Writer interface{ Write(p []byte) (int, error) }

type ReadWriter interface {
	Reader
	Writer
}
```

Go 1.14 起允许嵌入的接口有重叠方法（签名必须一致）。

**接口设计原则**：
- 「接口越小越有用」，`io.Reader` 只有一个方法却能被无数类型实现。
- **接口应该定义在消费方而不是实现方**（"accept interfaces, return structs"）。返回具体类型让调用者拿到全部能力，接收接口让函数更通用。
- 别为了「以后可能有第二个实现」提前抽接口，YAGNI。

---

## 5. 接口的性能开销

| 开销点 | 说明 |
|--------|------|
| 动态派发 | 通过 itab 的 `fun` 表间接调用，**无法内联**，也无法做跨函数优化 |
| 装箱逃逸 | 值类型装进接口通常要在堆上分配 |
| 类型断言 | 具体类型断言很便宜；接口断言首次要查/建 itab |

```go
// 典型例子：fmt.Println(x) 会让 x 逃逸，因为参数是 ...any
// 热路径上打日志、拼字符串要小心
```

**去虚拟化（devirtualization）**：编译器如果能在编译期确定接口的具体类型（比如变量刚被赋值就调用），会把间接调用改写成直接调用甚至内联。近几个版本这块优化在持续增强，但不能依赖。

**结论**：接口是解耦利器，别在纳秒级热路径上滥用。优化前先 pprof，见 [性能优化](./performance.md)。

---

## 6. 接口值的比较

```go
var a any = 1
var b any = 1
fmt.Println(a == b) // true：类型相同、值相同

var c any = int64(1)
fmt.Println(a == c) // false：类型不同

var d any = []int{1}
var e any = []int{1}
// fmt.Println(d == e) // 编译能过，运行时 panic: comparing uncomparable type []int
```

规则：先比动态类型，不同直接 false；相同再比动态值；动态类型不可比较则运行时 panic。

**推论**：往 `map[any]V` 里塞 slice 做 key 会 panic；`any` 参与 `==` 前最好确认类型可比较。

---

## 7. 泛型出来之后还需要 `any` 吗？

需要，但场景收窄了。

| 场景 | 用什么 |
|------|--------|
| 编译期已知类型，只是想复用逻辑 | 泛型（类型安全、无装箱） |
| 运行时才知道类型（JSON 解码、插件、反射） | `any` + 类型断言 |
| 行为抽象（可替换的实现） | 接口 |

泛型不能替代接口：泛型解决的是「同一份代码适配多种类型」，接口解决的是「同一个调用点适配多种行为」。详见 [泛型](./generics.md)。

---

## 8. 手写题：用接口实现策略 + 中间件

```go
// Handler 处理一次请求
type Handler interface {
	Handle(ctx context.Context, req []byte) ([]byte, error)
}

// HandlerFunc 让普通函数也能当 Handler 用（标准库 http.HandlerFunc 同款技巧）
type HandlerFunc func(context.Context, []byte) ([]byte, error)

func (f HandlerFunc) Handle(ctx context.Context, req []byte) ([]byte, error) {
	return f(ctx, req)
}

// Middleware 包装 Handler，实现洋葱模型
type Middleware func(Handler) Handler

// Chain 按声明顺序组装中间件，先声明的在最外层
//
// 执行流程：
// 1. 从最后一个中间件开始向前包裹
// 2. 每层包裹返回新的 Handler
// 3. 最终返回最外层 Handler
func Chain(h Handler, mws ...Middleware) Handler {
	for i := len(mws) - 1; i >= 0; i-- {
		h = mws[i](h)
	}
	return h
}

// 用法
func Logging(next Handler) Handler {
	return HandlerFunc(func(ctx context.Context, req []byte) ([]byte, error) {
		start := time.Now()
		resp, err := next.Handle(ctx, req)
		log.Printf("cost=%v err=%v", time.Since(start), err)
		return resp, err
	})
}
```

考察点：函数类型实现接口的技巧、闭包捕获、中间件的包裹顺序。

---

## 参考

- [Go Data Structures: Interfaces（Russ Cox）](https://research.swtch.com/interfaces)
- [runtime/runtime2.go 源码](https://github.com/golang/go/blob/master/src/runtime/runtime2.go)
- [Go Wiki: CodeReviewComments - Interfaces](https://go.dev/wiki/CodeReviewComments#interfaces)
