# 基础语法高频面试题

> 覆盖值传递、new/make、iota、结构体比较、方法集、init 顺序、内存对齐等「开场必问」的基础题。
> 深入题目见：[切片](./slice.md)、[map](./map.md)、[字符串](./string.md)、[接口](./interface.md)。

## 速查表

| 问题 | 一句话答案 |
|------|-----------|
| Go 是值传递还是引用传递 | 只有值传递，slice/map/chan 传的是「描述符/指针的拷贝」 |
| new 和 make 的区别 | new 返回 `*T` 且置零；make 只用于 slice/map/chan，返回已初始化的 `T` |
| 结构体能否用 == 比较 | 所有字段都可比较才行，含 slice/map/func 字段则编译报错 |
| 值接收者和指针接收者 | `*T` 的方法集含全部方法，`T` 的方法集只含值接收者方法 |
| init 执行顺序 | 导入包 → 包级变量 → init() → main()，同包内按文件名字典序 |
| 空结构体 `struct{}` | 占 0 字节，用于集合、信号通道、纯方法载体 |

---

## 1. Go 到底是值传递还是引用传递？

**结论**：Go 只有值传递（pass by value），没有引用传递。函数传参一律拷贝一份实参。

容易误判的原因是 slice、map、chan、函数、指针这些类型本身「就是」或「内含」指针，拷贝了描述符之后，两份描述符指向同一块底层数据，看起来像引用传递。

```go
package main

import "fmt"

type user struct{ name string }

func modifySlice(s []int)      { s[0] = 100 }        // 生效：底层数组共用
func appendSlice(s []int)      { s = append(s, 1) }  // 不生效：改的是形参这份 header
func modifyMap(m map[string]int) { m["a"] = 1 }      // 生效：hmap 指针拷贝
func modifyStruct(u user)      { u.name = "changed" }// 不生效：整个结构体被拷贝
func modifyPtr(u *user)        { u.name = "changed" }// 生效：通过指针改原对象

func main() {
	s := []int{0, 0}
	modifySlice(s)
	appendSlice(s)
	fmt.Println(s, len(s)) // [100 0] 2

	u := user{name: "origin"}
	modifyStruct(u)
	fmt.Println(u.name) // origin
	modifyPtr(&u)
	fmt.Println(u.name) // changed
}
```

**追问：为什么 `appendSlice` 不生效？**
切片头是 `struct { data *T; len, cap int }`，传参时拷贝了这三个字段。`append` 修改的是形参那份 `len`（甚至可能触发扩容换了 `data`），实参那份不受影响。想让 append 生效要么返回新切片，要么传 `*[]int`。

**追问：那大结构体传参要不要用指针？**
超过约 3 个机器字（一般 >64 字节）建议传指针，避免拷贝成本；但传指针会增加逃逸到堆的概率，见 [内存逃逸](../escape_to_heap.md)。

---

## 2. new 和 make 的区别

| 维度 | `new(T)` | `make(T, ...)` |
|------|----------|----------------|
| 适用类型 | 任意类型 | 只能是 slice、map、chan |
| 返回值 | `*T` | `T` 本身（非指针） |
| 初始化 | 只把内存清零 | 完成运行时结构的初始化 |

```go
p := new([]int)          // p 是 *[]int，*p == nil，不能直接用
s := make([]int, 0, 10)  // s 可直接 append

m := new(map[string]int)
// (*m)["a"] = 1        // panic: assignment to entry in nil map
m2 := make(map[string]int)
m2["a"] = 1             // OK
```

`new(T)` 等价于 `var t T; return &t`。底层都会走 [mallocgc](https://github.com/golang/go/blob/master/src/runtime/malloc.go)：`new` → newobject → mallocgc；`make([]T,...)` → makeslice → mallocgc。

**Go 1.26 新语法**：`new` 现在接受一个表达式做初始值，`p := new(42)` 得到 `*int`，省掉了「先声明临时变量再取地址」的样板代码。详见 [版本特性](./versions.md)。

---

## 3. iota 的坑

`iota` 是常量计数器，在每个 `const` 块中从 0 开始，**每换一行 ConstSpec 加 1**（不是每出现一次加 1）。

```go
const (
	a = iota      // 0
	b             // 1，隐式重复上一行表达式
	_             // 2，跳过
	d             // 3
)

const (
	x, y = iota, iota + 10 // x=0, y=10
	z, w                   // z=1, w=11
)

// 常见用法：位标志
const (
	Readable = 1 << iota // 1
	Writable             // 2
	Executable           // 4
)

// 常见用法：容量单位
const (
	_  = iota
	KB = 1 << (10 * iota) // 1024
	MB                    // 1048576
)
```

**追问：枚举类型怎么打印成字符串？** 定义 `type Status int` 并实现 `String() string`，或用 `stringer` 工具生成，见 [工程实践](./engineering.md)。

---

## 4. 哪些类型可以用 `==` 比较？

**可比较**：布尔、数值、字符串、指针、channel、接口，以及「元素/字段全部可比较」的数组和结构体。
**不可比较**：slice、map、func —— 只能和 `nil` 比。

```go
type A struct{ X int }
type B struct{ S []int }

fmt.Println(A{1} == A{1}) // true
// fmt.Println(B{} == B{}) // 编译错误：invalid operation, struct containing []int cannot be compared

// 数组可比较，切片不行
fmt.Println([2]int{1, 2} == [2]int{1, 2}) // true

// 深比较用 reflect.DeepEqual（慢，慎用在热路径）
fmt.Println(reflect.DeepEqual(B{[]int{1}}, B{[]int{1}})) // true
```

**追问：为什么 map 的 key 必须可比较？** 因为查找时要先比 hash，hash 相同再逐字段比 key。所以 `map[[]int]string` 编译不过，`map[interface{}]string` 能编译但塞进不可比较的动态类型会运行时 panic。

**追问：接口比较有什么坑？** 接口相等要求「动态类型和动态值都相等」，两个都非 nil 但类型不同时不相等；动态值不可比较时（如底层是 slice）运行时 panic。详见 [接口](./interface.md)。

---

## 5. 值接收者和指针接收者怎么选？

```go
type T struct{ n int }

func (t T) ValueMethod()  { t.n++ } // 操作的是副本，改不动原对象
func (t *T) PtrMethod()   { t.n++ } // 改原对象
```

**方法集规则（面试重点）**：

| 接收者类型 | `T` 的方法集 | `*T` 的方法集 |
|-----------|-------------|--------------|
| `func (t T)` | ✅ | ✅ |
| `func (t *T)` | ❌ | ✅ |

所以「只有 `*T` 实现了接口」时，把 `T` 赋给接口变量会编译报错：

```go
type Speaker interface{ Speak() }

type Dog struct{}
func (d *Dog) Speak() {}

var s Speaker = Dog{}   // 编译错误：Dog does not implement Speaker
var s2 Speaker = &Dog{} // OK
```

注意：`d := Dog{}; d.Speak()` 却能编译通过，因为对**可寻址**的变量，编译器自动改写为 `(&d).Speak()`。但接口赋值时不做这个自动取地址（接口里存的值不可寻址）。

**选择原则**：
1. 需要修改接收者 → 指针接收者
2. 结构体较大 → 指针接收者（避免拷贝）
3. 含 `sync.Mutex` 等不可复制字段 → 必须指针接收者（否则 `go vet` 报 copylocks）
4. 同一类型的方法**保持一致**，不要混用

---

## 6. init 函数与包初始化顺序

```
导入的包（递归、深度优先、每个包只初始化一次）
  → 包级变量（按依赖拓扑排序，不是书写顺序）
  → init()（同一文件内按书写顺序，同一包多文件按文件名字典序）
  → main()
```

```go
var a = b + 1 // a = 3，b 先初始化
var b = f()   // b = 2

func f() int { return 2 }

func init() { fmt.Println("init 1") }
func init() { fmt.Println("init 2") } // 同一文件允许多个 init
```

**追问**：
- `init` 不能被显式调用、不能有参数和返回值。
- 匿名导入 `import _ "github.com/go-sql-driver/mysql"` 就是为了只触发 init 注册驱动。
- init 里做重活会拖慢启动，也不方便测试；能延迟到 `sync.Once` 就别放 init。

---

## 7. 空结构体 `struct{}` 有什么用？

`unsafe.Sizeof(struct{}{}) == 0`，所有空结构体变量共享 [runtime.zerobase](https://github.com/golang/go/blob/master/src/runtime/malloc.go) 这个全局地址，不占堆内存。

```go
// 1. 集合（set）：只要 key，不要 value
set := make(map[string]struct{})
set["a"] = struct{}{}
_, ok := set["a"]

// 2. 信号通道：只传递「发生了」这个事实
done := make(chan struct{})
close(done) // 广播

// 3. 纯方法载体，无状态实现
type noopLogger struct{}
func (noopLogger) Info(string) {}
```

对比 `map[string]bool`：每个 value 多占 1 字节，语义上还多出「false」这个无意义状态。

---

## 8. 内存对齐：结构体字段顺序为什么影响大小？

```go
type Bad struct {
	a bool  // 1 字节 + 7 填充
	b int64 // 8
	c bool  // 1 + 7 填充
} // 24 字节

type Good struct {
	b int64 // 8
	a bool  // 1
	c bool  // 1 + 6 填充
} // 16 字节
```

规则：字段按自身对齐系数（`unsafe.Alignof`）对齐，结构体整体对齐系数取字段中最大的那个，尾部补齐到整体对齐系数的整数倍。

**优化手法**：字段按大小从大到小排列。热点结构体（每秒创建百万级）值得这么调，用 [fieldalignment](https://pkg.go.dev/golang.org/x/tools/go/analysis/passes/fieldalignment) 或 `go vet` 自动检查。更多见 [内存管理](../memory.md)。

**追问：空结构体作为最后一个字段为什么会被填充？** 若 `struct{}` 位于末尾，取它的地址会指向结构体外部，可能越界访问相邻对象，所以编译器会额外补齐对齐大小的字节。

---

## 9. nil 到底有几种含义？

`nil` 是预声明标识符，不同类型下语义不同，且**没有统一的类型**：

| 类型 | nil 含义 | 对 nil 的合法操作 |
|------|---------|-----------------|
| 指针 | 空指针 | 解引用 panic |
| slice | `data=nil, len=cap=0` | `len`/`cap`/`append`/`range` 都安全 |
| map | 无 hmap | 读安全（返回零值），写 panic |
| chan | 无 hchan | 读写永久阻塞，close panic |
| func | 未赋值 | 调用 panic |
| interface | 类型和值都为 nil | 调方法 panic |

```go
var s []int
s = append(s, 1)     // OK，nil 切片可直接 append
fmt.Println(len(s))  // 1

var m map[string]int
fmt.Println(m["a"])  // 0，读安全
// m["a"] = 1        // panic: assignment to entry in nil map

var ch chan int
// <-ch              // 永久阻塞 → deadlock
```

**nil channel 的实用价值**：在 `select` 中把某个 case 的 channel 置为 nil，可以「动态禁用」这个分支，见 [channel](./channel.md)。

---

## 10. 深拷贝与浅拷贝

Go 的赋值一律是浅拷贝（结构体逐字段拷贝，指针字段只拷指针）。

```go
// 切片深拷贝
dst := make([]int, len(src))
copy(dst, src)
// Go 1.21+ 更简洁
dst = slices.Clone(src)

// map 深拷贝（一层）
dst := maps.Clone(src) // Go 1.21+

// 结构体含指针/切片字段 → 手写 Clone 方法，或 JSON 序列化反序列化（慢、丢失非导出字段）
```

**注意** `slices.Clone` 和 `maps.Clone` 都是浅拷贝：元素本身若是指针，两份仍指向同一对象。

---

## 11. 其他速答题

**Q：为什么 Go 没有三元运算符？**
官方立场是可读性优先，嵌套三元难读。Go 1.21 起可用 `min`/`max` 内建函数覆盖部分场景，其余老实写 `if`。

**Q：`switch` 里要写 `break` 吗？**
不需要，Go 默认不穿透；想穿透用 `fallthrough`（无条件穿透到下一个 case，不再判断条件）。

**Q：标签（label）跳出多层循环？**

```go
outer:
	for i := 0; i < 3; i++ {
		for j := 0; j < 3; j++ {
			if j == 1 {
				continue outer // 或 break outer
			}
		}
	}
```

**Q：Go 有没有静态变量？**
没有。包级变量 + 首字母小写实现「包内静态」；函数内的持久状态用闭包捕获或包级变量。

**Q：字符串 `for range` 遍历出来的是什么？**
索引（字节下标）和 `rune`（码点），不是字节。见 [字符串](./string.md)。

**Q：`const` 能取地址吗？**
不能，常量没有内存地址；无类型常量在使用点才确定类型，精度可以超过 int64（编译期至少 256 位）。

---

## 参考

- [Go 语言规范](https://go.dev/ref/spec)
- [Effective Go](https://go.dev/doc/effective_go)
- [Go Wiki: CodeReviewComments](https://go.dev/wiki/CodeReviewComments)
