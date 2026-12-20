# 泛型面试题

> Go 1.18 引入泛型至今已有多个版本迭代，面试从「会不会用」逐渐转向「知不知道它怎么实现、什么时候不该用」。

## 速查表

| 问题 | 一句话答案 |
|------|-----------|
| 实现方式 | GC Shape Stenciling + 字典：按底层「形状」生成一份代码，运行时用字典传类型信息 |
| 比接口快吗 | 省掉装箱和类型断言，但字典间接调用可能抵消收益，**必须实测** |
| `any` 和 `interface{}` | 完全等价，`any` 是 Go 1.18 加的别名 |
| `comparable` 约束 | 表示支持 `==`/`!=` 的类型，可作 map key |
| `~int` 的波浪号 | 近似元素：底层类型是 int 的所有类型（含 `type MyInt int`） |
| 支持泛型方法吗 | **不支持**。方法不能有自己的类型参数，只能用接收者类型上的 |

---

## 1. 基本语法

```go
// 泛型函数
func Map[T, U any](s []T, f func(T) U) []U {
	r := make([]U, len(s))
	for i, v := range s {
		r[i] = f(v)
	}
	return r
}

// 泛型类型
type Stack[T any] struct {
	items []T
}

func (s *Stack[T]) Push(v T) { s.items = append(s.items, v) }

func (s *Stack[T]) Pop() (T, bool) {
	var zero T // 泛型里拿零值的标准写法
	if len(s.items) == 0 {
		return zero, false
	}
	v := s.items[len(s.items)-1]
	s.items = s.items[:len(s.items)-1]
	return v, true
}

// 使用：多数情况可省略类型实参（类型推导）
nums := []int{1, 2, 3}
strs := Map(nums, func(n int) string { return strconv.Itoa(n) })
var st Stack[string] // 泛型类型必须显式指定
```

---

## 2. 类型约束

约束就是接口，只不过接口里除了方法还能写「类型集」。

```go
// 类型集：联合 + 近似元素
type Integer interface {
	~int | ~int8 | ~int16 | ~int32 | ~int64
}

// 方法 + 类型集混合
type Stringer interface {
	~string
	String() string
}

// 标准库提供的
// cmp.Ordered（Go 1.21）：支持 < <= > >= 的类型
func Max[T cmp.Ordered](a, b T) T {
	if a > b {
		return a
	}
	return b
}

// comparable：支持 == 的类型
func Contains[T comparable](s []T, v T) bool {
	for _, x := range s {
		if x == v {
			return true
		}
	}
	return false
}
```

**`~int` 的意义**：

```go
type MyInt int

func Sum[T int](s []T) T          // MyInt 不满足
func Sum[T ~int](s []T) T         // MyInt 满足（底层类型是 int）
```
写约束时**默认加波浪号**，否则用户自定义类型全部用不了。

**`comparable` 的边界**：Go 1.20 起接口类型也「满足」`comparable`（虽然运行时比较不可比较的动态值仍会 panic），这个放宽是为了让 `map[K]V` 这类场景能用泛型封装。

**约束里的坑**：类型集包含多个底层类型时，只能做「所有成员都支持」的操作。比如 `~int | ~string` 能做 `<` 和 `+`，但不能做 `-`。

---

## 3. 泛型是怎么实现的（原理题）

三种主流方案：

| 方案 | 代表语言 | 优点 | 缺点 |
|------|---------|------|------|
| 单态化（每个类型生成一份代码） | C++、Rust | 运行时零开销 | 二进制膨胀、编译慢 |
| 类型擦除（装箱成 Object） | Java | 代码体积小 | 装箱开销、丢失类型信息 |
| **GC Shape Stenciling + 字典** | **Go** | 折中 | 有间接层，优化受限 |

Go 的做法：
1. 按 **GC 形状（GC shape）** 分组——底层内存布局和 GC 标记方式相同的类型共用一份实例化代码。所有指针类型形状相同（都是一个字的指针），共用一份；`int`、`float64`、`struct{a,b int}` 各是不同形状。
2. 每份实例化代码额外接收一个**字典（dictionary）** 参数，里面放具体类型的元信息、方法表、需要的运行时函数指针。

**推论（面试可展开）**：
- 用 `[]string`、`[]*User`、`[]map[string]int` 调同一个泛型函数，走的是**同一份机器码**（都是指针形状），方法调用要经过字典间接寻址，**无法内联**。
- 用 `int`、`float64` 调，各生成一份代码，性能接近手写。
- 所以「泛型一定比接口快」是错的，指针类型的泛型代码性能和接口差不多，甚至因为编译器优化机会更少而略慢。

---

## 4. 泛型的限制（高频追问）

```go
// ❌ 1. 方法不能有自己的类型参数
type Container[T any] struct{}
func (c Container[T]) Map[U any](f func(T) U) Container[U] // 编译错误
// 变通：写成包级泛型函数
func Map[T, U any](c Container[T], f func(T) U) Container[U]

// ❌ 2. 不能对类型参数直接做类型断言/type switch
func f[T any](v T) {
	// switch v.(type) {}   // 编译错误
	switch any(v).(type) {  // ✅ 先转 any
	case int:
	}
}

// ❌ 3. 结构体字段不能因类型参数不同而不同（没有模板特化）

// ❌ 4. 约束不能约束字段，只能约束方法和底层类型
type HasID interface{ ID int } // 不合法
// 变通：约束成有 GetID() 方法的接口

// ❌ 5. 类型参数不能作为匿名字段嵌入
```

**Go 1.24 起支持泛型类型别名**：`type Set[T comparable] = map[T]struct{}` 现在合法了。
**Go 1.26 起允许泛型类型在自己的类型参数列表中引用自身**，方便写 `type Node[T Node[T]]` 这类自引用结构。

---

## 5. 什么时候该用泛型？

**该用**：
- 容器/数据结构：Stack、Set、Queue、LRU、优先队列
- 通用算法：Map/Filter/Reduce、排序、二分
- 通用工具：`Ptr[T](v T) *T`、`Coalesce`、并发安全包装
- 想消除大量 `interface{}` + 类型断言的地方

**不该用**：
- 只有一两个类型会用 → 直接写两个函数更清楚
- 类型间行为不同 → 那是接口的活，不是泛型的活
- 只是为了少写几行 → 泛型让签名变复杂，可读性代价要算进去

官方原则：**先写具体实现，出现第三次重复时再考虑抽泛型**。

---

## 6. 实用泛型工具（可直接抄进项目）

```go
// Ptr 取任意值的指针，解决"字面量不能取地址"（常见于 API 请求体的可选字段）
func Ptr[T any](v T) *T { return &v }

// Deref 安全解引用，nil 时返回零值
func Deref[T any](p *T) T {
	if p == nil {
		var zero T
		return zero
	}
	return *p
}

// Filter 保留满足条件的元素
func Filter[T any](s []T, keep func(T) bool) []T {
	out := s[:0:0] // 不复用底层数组，避免改写入参
	for _, v := range s {
		if keep(v) {
			out = append(out, v)
		}
	}
	return out
}

// GroupBy 按 key 分组
func GroupBy[T any, K comparable](s []T, key func(T) K) map[K][]T {
	m := make(map[K][]T)
	for _, v := range s {
		k := key(v)
		m[k] = append(m[k], v)
	}
	return m
}

// SafeMap 并发安全的泛型 map
type SafeMap[K comparable, V any] struct {
	mu sync.RWMutex
	m  map[K]V
}

func NewSafeMap[K comparable, V any]() *SafeMap[K, V] {
	return &SafeMap[K, V]{m: make(map[K]V)}
}

func (s *SafeMap[K, V]) Get(k K) (V, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	v, ok := s.m[k]
	return v, ok
}

func (s *SafeMap[K, V]) Set(k K, v V) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.m[k] = v
}
```

---

## 7. 标准库里的泛型

Go 1.21 起这三个包已经把大部分手写工具函数替代掉了：

```go
import ("slices"; "maps"; "cmp")

slices.Contains(s, v)
slices.Index(s, v)
slices.Sort(s)                       // 有序类型直接排
slices.SortFunc(s, func(a, b T) int { return cmp.Compare(a.Age, b.Age) })
slices.BinarySearch(s, v)
slices.Max(s) / slices.Min(s)
slices.Reverse(s)
slices.Clone(s) / slices.Compact(s) / slices.Insert(s, i, v...) / slices.Delete(s, i, j)

maps.Keys(m)   // Go 1.23 起返回 iter.Seq[K] 迭代器，不是切片
maps.Values(m)
maps.Clone(m)
slices.Sorted(maps.Keys(m)) // 把迭代器收集成有序切片

cmp.Compare(a, b) / cmp.Or(a, b, c) // Or 返回第一个非零值
```

⚠️ 注意 `maps.Keys` 在 `golang.org/x/exp/maps` 里返回 `[]K`，在标准库 `maps` 里返回迭代器 `iter.Seq[K]`，两者不能直接互换。

`sync.Map` 从 Go 1.20 起也有了泛型友好的用法，但它本身仍不是泛型类型；需要类型安全就用上面的 `SafeMap`。

---

## 8. 手写题：泛型 Result / Option

```go
// Result 承载"值或错误"，用于把多返回值塞进 channel 或切片
type Result[T any] struct {
	Value T
	Err   error
}

func Ok[T any](v T) Result[T]          { return Result[T]{Value: v} }
func Err[T any](err error) Result[T]   { return Result[T]{Err: err} }

// 并发拉取并按原顺序收集结果
//
// 执行流程：
// 1. 预分配与输入等长的结果切片，靠下标写入避免加锁
// 2. 用 WaitGroup 等待全部任务完成
// 3. 调用方按下标读取，天然保序
func ParallelMap[T, U any](in []T, f func(T) (U, error)) []Result[U] {
	out := make([]Result[U], len(in))
	var wg sync.WaitGroup
	for i, v := range in {
		wg.Add(1)
		go func(i int, v T) { // Go 1.22 起可省略传参
			defer wg.Done()
			u, err := f(v)
			out[i] = Result[U]{Value: u, Err: err}
		}(i, v)
	}
	wg.Wait()
	return out
}
```

**追问：为什么下标写入不需要加锁？** 每个 goroutine 写不同下标，内存不重叠；`wg.Wait()` 建立了 happens-before 关系，主 goroutine 读到的一定是写完的值。但如果元素小于一个字并且共享缓存行，会有 false sharing 的性能问题（不是正确性问题）。

**追问：无限制地开 goroutine 有什么问题？** 见 [goroutine](./goroutine.md) 的并发数控制。

---

## 参考

- [An Introduction To Generics（官方博客）](https://go.dev/blog/intro-generics)
- [When To Use Generics](https://go.dev/blog/when-generics)
- [Generics implementation - GC Shape Stenciling 设计文档](https://github.com/golang/proposal/blob/master/design/generics-implementation-gcshape.md)
