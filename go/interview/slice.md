# 切片（slice）面试题

> 切片是 Go 面试出现频率最高的数据结构，考点集中在「底层结构、扩容规则、共享底层数组导致的隐藏 bug」三块。

## 速查表

| 问题 | 一句话答案 |
|------|-----------|
| 底层结构 | `struct { array unsafe.Pointer; len int; cap int }`，24 字节（64 位） |
| 扩容规则（Go 1.18+） | 需要容量 > 2 倍旧容量则直接用需要值；旧容量 < 256 翻倍；否则按 `newcap += (newcap+3*256)/4` 迭代，最后按 size class 向上取整 |
| 数组 vs 切片 | 数组是值类型、长度是类型的一部分；切片是描述符，拷贝后共享底层数组 |
| nil 切片 vs 空切片 | 都可以 `append`/`len`；`nil` 序列化成 `null`，空切片成 `[]` |
| 最大的坑 | `append` 可能就地写、也可能换新数组，导致「有时影响原切片，有时不影响」 |

---

## 1. 切片的底层结构

```go
// runtime/slice.go
type slice struct {
	array unsafe.Pointer // 指向底层数组
	len   int            // 当前长度
	cap   int            // 从 array 起始位置到底层数组末尾的容量
}
```

```go
s := make([]int, 3, 8)
fmt.Println(unsafe.Sizeof(s)) // 24（64 位平台：指针 8 + len 8 + cap 8）
```

创建链路：`make([]T, len, cap)` → [makeslice](https://github.com/golang/go/blob/master/src/runtime/slice.go) → [mallocgc](https://github.com/golang/go/blob/master/src/runtime/malloc.go)。
`makeslice` 先用 [math.MulUintptr](https://pkg.go.dev/runtime/internal/math#MulUintptr) 检查 `cap * 元素大小` 是否溢出，再申请内存。

**追问：切片和数组的区别？**

| | 数组 `[3]int` | 切片 `[]int` |
|---|---|---|
| 长度 | 类型的一部分，编译期确定 | 运行时可变 |
| 传参 | 整体拷贝 | 拷贝 24 字节描述符，共享底层数组 |
| 比较 | 可以 `==` | 只能和 nil 比 |
| 用途 | 定长缓冲、map key、值语义 | 绝大多数场景 |

---

## 2. 扩容规则（必考）

Go 1.18 起的实现在 [nextslicecap](https://github.com/golang/go/blob/master/src/runtime/slice.go)：

```go
func nextslicecap(newLen, oldCap int) int {
	newcap := oldCap
	doublecap := newcap + newcap
	if newLen > doublecap {
		return newLen            // 一次 append 多个元素，直接用所需长度
	}
	const threshold = 256
	if oldCap < threshold {
		return doublecap         // 小切片：翻倍
	}
	for {
		// 大切片：约 1.25 倍起步，随容量增大逐渐平滑趋近 1.25
		newcap += (newcap + 3*threshold) >> 2
		if uint(newcap) >= uint(newLen) {
			break
		}
	}
	if newcap <= 0 {
		return newLen            // 溢出保护
	}
	return newcap
}
```

算完还没结束：`growslice` 会用 [roundupsize](https://github.com/golang/go/blob/master/src/runtime/msize.go) 把「元素大小 × 容量」向上对齐到内存管理的 size class，所以**实际 cap 常常大于公式算出来的值**。

调用链：append（编译器展开） → [growslice](https://github.com/golang/go/blob/master/src/runtime/slice.go) → nextslicecap → roundupsize → mallocgc → memmove 拷贝旧数据。

```go
s := make([]int, 0)
last := cap(s)
for i := 0; i < 2000; i++ {
	s = append(s, i)
	if cap(s) != last {
		fmt.Printf("len=%d cap=%d\n", len(s), cap(s))
		last = cap(s)
	}
}
// 1 1 / 2 2 / 3 4 / 5 8 / 9 16 ... 257 512 / 513 848 / 849 1280 ...
```

**追问：和 Go 1.17 之前有什么不同？**
老规则是「cap < 1024 翻倍，否则 ×1.25」，阈值 1024 处增长曲线有个突兀的断点，且 1.25 倍对中等切片浪费/复制都不理想。1.18 把阈值降到 256 并改成平滑过渡的公式。**面试时说清楚版本**，别只背老答案。

**追问：怎么避免扩容？**
预估容量后 `make([]T, 0, n)`。收益不只是少几次 `memmove`，更重要是少几次堆分配和 GC 扫描压力。

---

## 3. 经典陷阱：append 到底改没改原切片？

```go
a := []int{1, 2, 3, 4, 5}
b := a[1:3]                    // len=2 cap=4，与 a 共享底层数组
fmt.Println(len(b), cap(b))    // 2 4

b = append(b, 100)             // cap 够用 → 就地写入，覆盖了 a[3]
fmt.Println(a)                 // [1 2 3 100 5]  ← a 被改了

b = append(b, 200, 300)        // cap 不够 → 分配新数组
b[0] = 999
fmt.Println(a)                 // [1 2 3 100 5]  ← 这次 a 不受影响
```

**结论**：append 后是否影响原切片，取决于**当时 cap 够不够**。这种「有时共享有时不共享」的不确定性是线上 bug 的常客。

**防御手段：三索引切片（full slice expression）** `a[low:high:max]`，把 cap 限制成 `max-low`，强制下次 append 必然扩容、必然复制：

```go
b := a[1:3:3]      // len=2 cap=2
b = append(b, 100) // 必定分配新数组，a 安全
```

标准库里 `append(x[:i:i], y...)` 就是这个用法。Go 1.21 起也可以用 [slices.Clip](https://pkg.go.dev/slices#Clip)。

---

## 4. 经典陷阱：切片截取导致的内存泄漏

```go
func readHeader(data []byte) []byte {
	return data[:16] // data 可能是 10MB，只要返回值活着，10MB 都回收不了
}
```

底层数组是一个整体，只要还有任一切片引用它，整块内存就无法被 GC 回收。

**解法**：

```go
func readHeader(data []byte) []byte {
	return append([]byte(nil), data[:16]...) // 或 bytes.Clone / slices.Clone
}
```

**指针元素的变体**：

```go
// 「删除」最后一个元素后，底层数组仍持有那个指针，对象无法回收
s = s[:len(s)-1]

// 正确：先置零再截断
s[len(s)-1] = nil
s = s[:len(s)-1]
```

Go 1.21 的 [slices.Delete](https://pkg.go.dev/slices#Delete) 会自动把尾部空出来的槽位清零，优先用它。

---

## 5. nil 切片和空切片

```go
var a []int          // nil 切片：array=nil, len=0, cap=0
b := []int{}         // 空切片：array 指向 zerobase，len=0, cap=0
c := make([]int, 0)  // 同上

fmt.Println(a == nil, b == nil) // true false
fmt.Println(len(a), len(b))     // 0 0
a = append(a, 1)                // nil 切片可以直接 append

// 唯一有实际影响的地方：序列化
ja, _ := json.Marshal(a) // null
jb, _ := json.Marshal(b) // []
```

**工程建议**：接口返回列表时统一用空切片（或初始化 `make([]T, 0)`），避免前端拿到 `null` 还要判空。判断「是否有元素」永远用 `len(s) == 0`，不要用 `s == nil`。

---

## 6. copy 的行为

```go
n := copy(dst, src) // n = min(len(dst), len(src))，注意是 len 不是 cap
```

```go
dst := make([]int, 0, 10)
src := []int{1, 2, 3}
fmt.Println(copy(dst, src), dst) // 0 []  ← len(dst)=0，什么也没拷贝

dst = make([]int, len(src))
fmt.Println(copy(dst, src), dst) // 3 [1 2 3]
```

`copy` 支持重叠区域（底层是 `memmove`），也支持 `copy([]byte, string)` 这个特例。

---

## 7. 常见操作的标准写法

```go
// 删除下标 i（不保序，O(1)）
s[i] = s[len(s)-1]
s = s[:len(s)-1]

// 删除下标 i（保序，O(n)）
s = append(s[:i], s[i+1:]...)
// Go 1.21+
s = slices.Delete(s, i, i+1)

// 插入
s = slices.Insert(s, i, v)

// 原地过滤（复用底层数组，零分配）
out := s[:0]
for _, v := range s {
	if keep(v) {
		out = append(out, v)
	}
}
s = out

// 去重（已排序）
s = slices.Compact(s)

// 清零但保留容量（Go 1.21+）
clear(s)      // 所有元素置零值，len 不变
s = s[:0]     // 清空长度，保留 cap
```

Go 1.21 引入的 [slices](https://pkg.go.dev/slices) 包已经覆盖了 `Contains`、`Index`、`SortFunc`、`BinarySearch`、`Max`、`Min`、`Reverse`、`Equal` 等，新代码不要再手写。

---

## 8. `for range` 切片的两个考点

**考点一：range 表达式只求值一次**

```go
s := []int{1, 2, 3}
for i, v := range s {
	if i == 0 {
		s = append(s, 4) // 循环不会多跑一轮
	}
	_ = v
}
// 循环基于开始时那份 header 的副本，len 固定为 3
```

**考点二：循环变量（Go 1.22 前后行为不同）**

```go
for _, v := range []int{1, 2, 3} {
	go func() { fmt.Println(v) }()
}
```

- Go 1.21 及以前：`v` 是整个循环共享的一个变量，大概率打印 `3 3 3`，必须写 `v := v` 或传参。
- Go 1.22 起：每轮迭代新建变量，输出是 1/2/3 的某个顺序，老写法的坑被语言层面修掉了。生效条件是 `go.mod` 里声明的 Go 版本 ≥ 1.22。

细节见 [版本特性](./versions.md)。

**考点三：range 会拷贝元素**

```go
type big struct{ buf [1024]byte }
arr := make([]big, 100)
for _, v := range arr { // 每轮拷贝 1KB
	_ = v
}
for i := range arr {    // 只拿下标，零拷贝
	_ = arr[i].buf[0]
}
```

---

## 9. 手写题：实现一个不共享底层数组的 Split

```go
// SplitN 按分隔符切分并返回互不共享底层数组的子切片
//
// 执行流程：
// 1. 遍历原切片定位分隔符下标
// 2. 每段用 make + copy 复制，切断与原数组的引用关系
// 3. 处理末尾残留段
func SplitN(s []byte, sep byte) [][]byte {
	var out [][]byte
	start := 0
	// 1. 定位分隔符
	for i, b := range s {
		if b != sep {
			continue
		}
		// 2. 复制该段
		seg := make([]byte, i-start)
		copy(seg, s[start:i])
		out = append(out, seg)
		start = i + 1
	}
	// 3. 末尾段
	if start <= len(s) {
		seg := make([]byte, len(s)-start)
		copy(seg, s[start:])
		out = append(out, seg)
	}
	return out
}
```

考察点：是否意识到 `s[start:i]` 会共享底层数组、是否处理了空段和末尾段。

---

## 参考

- [Go Slices: usage and internals](https://go.dev/blog/slices-intro)
- [runtime/slice.go 源码](https://github.com/golang/go/blob/master/src/runtime/slice.go)
- [slices 包文档](https://pkg.go.dev/slices)
