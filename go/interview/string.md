# 字符串面试题

> 考点集中在「不可变的原因」「与 []byte 互转的开销」「拼接方式的性能差异」「byte 和 rune 的区别」四块。

## 速查表

| 问题 | 一句话答案 |
|------|-----------|
| 底层结构 | `struct { str unsafe.Pointer; len int }`，16 字节，只读 |
| 为什么不可变 | 便于共享底层数组、可作 map key、字面量可放只读段 |
| `len("中文")` | 6，返回字节数不是字符数；字符数用 `utf8.RuneCountInString` |
| string 转 []byte | 默认要拷贝（O(n)），编译器在若干场景可优化掉 |
| 拼接首选 | 循环拼接用 `strings.Builder`，已知全部片段用 `strings.Join` |
| `s[i]` 返回什么 | `byte`（uint8），不是字符 |

---

## 1. 底层结构与不可变性

```go
// runtime/string.go
type stringStruct struct {
	str unsafe.Pointer // 指向字节数组
	len int            // 字节长度
}
```

```go
s := "hello"
fmt.Println(unsafe.Sizeof(s)) // 16
// s[0] = 'H'                 // 编译错误：cannot assign to s[0]
```

**为什么设计成不可变？**
1. **可以安全共享**：`s[1:3]` 直接复用底层数组不拷贝，赋值传参也只拷贝 16 字节的 header。
2. **可以作 map key**：可变的话哈希值会失效。
3. **字面量可放只读段**：多个相同字面量共享一份内存，运行时修改会触发段错误。
4. **天然并发安全**：多个 goroutine 读同一字符串无需同步。

**追问：修改字符串的正确姿势？**

```go
b := []byte(s)   // 拷贝一份
b[0] = 'H'
s = string(b)    // 再拷贝一份

// 含中文时按 rune 改
r := []rune(s)
r[0] = '你'
s = string(r)
```

---

## 2. string 与 []byte 互转的开销

**默认都要拷贝**，因为 `[]byte` 可写而 string 必须只读，共享内存会破坏不可变性。

调用链：`[]byte(s)` → [stringtoslicebyte](https://github.com/golang/go/blob/master/src/runtime/string.go)；`string(b)` → [slicebytetostring](https://github.com/golang/go/blob/master/src/runtime/string.go)。两者都可能走 mallocgc 分配（≤32 字节时用栈上的临时缓冲区，可避免堆分配）。

**编译器能免拷贝的几个特例**（记住这几个能直接答出加分点）：

```go
// 1. 用 []byte 当 map key 查询，不会产生新字符串
if v, ok := m[string(b)]; ok { }

// 2. 与字符串字面量比较
if string(b) == "hello" { }

// 3. range 遍历
for i, r := range string(b) { }

// 4. 拼接进 Builder / 参与 concat 的临时值
```

**真正的零拷贝（Go 1.20+ 官方 API，不要再手写 reflect.StringHeader）**：

```go
import "unsafe"

// []byte → string，零拷贝
func b2s(b []byte) string {
	return unsafe.String(unsafe.SliceData(b), len(b))
}

// string → []byte，零拷贝（危险：绝不能写入返回的切片）
func s2b(s string) []byte {
	return unsafe.Slice(unsafe.StringData(s), len(s))
}
```

⚠️ 使用红线：`b2s` 之后原 `[]byte` 不能再被修改（否则字符串内容会"变"）；`s2b` 得到的切片**只能读**，写入常量字符串会导致进程崩溃。仅在确认是性能瓶颈、且生命周期完全可控时使用，热路径外一律用标准转换。

---

## 3. 拼接性能：五种方式对比

```go
// ① + 号：每次都分配新字符串并拷贝，循环里是 O(n²)
s := ""
for i := 0; i < n; i++ { s += "x" }

// ② fmt.Sprintf：最慢，走反射 + 格式解析
s = fmt.Sprintf("%s%s", a, b)

// ③ strings.Builder：推荐，内部是 []byte，转 string 时零拷贝
var sb strings.Builder
sb.Grow(n)               // 预分配，能再快一截
for i := 0; i < n; i++ { sb.WriteString("x") }
s = sb.String()

// ④ bytes.Buffer：功能更全（实现 io.Writer/Reader），String() 需要拷贝
var buf bytes.Buffer
buf.WriteString("x")
s = buf.String()

// ⑤ strings.Join：片段已经在切片里时最优，会先算总长再一次性分配
s = strings.Join([]string{"a", "b", "c"}, "")
```

**量级参考**（拼接 10000 次，具体数值随机器变化）：`+` ≈ 数百 ms 且分配上万次；`Builder` ≈ 几十 µs 且分配十几次；`Builder + Grow` ≈ 十几 µs 且只分配 1 次。

**追问：Builder 为什么比 Buffer 快？**
`strings.Builder.String()` 用 `unsafe.String` 直接把内部 `[]byte` 转成字符串，不拷贝；`bytes.Buffer.String()` 必须拷贝，因为 Buffer 后续还可能被写入。

**追问：Builder 为什么不能拷贝？**
Builder 内部有个 `addr *Builder` 自检字段，拷贝后再写入会 panic `strings: illegal use of non-zero Builder copied by value`。原因就是 `String()` 返回的字符串与内部切片共享内存，允许拷贝会让两个 Builder 写同一块内存。传递时用 `*strings.Builder`。

**编译器优化**：少量固定片段的 `a + b + c` 会被编译器合并成一次 [concatstrings](https://github.com/golang/go/blob/master/src/runtime/string.go) 调用，只分配一次。所以「几个变量拼一下」直接用 `+` 反而最快最易读，**别为了炫技把所有 `+` 都改成 Builder**。

---

## 4. byte、rune 与遍历

```go
s := "hi，世界"

fmt.Println(len(s))                    // 12：字节数（中文和全角逗号各占 3 字节）
fmt.Println(utf8.RuneCountInString(s)) // 5：字符数
fmt.Println(s[0], s[3])                // 104 239：byte，第 3 个字节是"，"的首字节

// 按字节遍历
for i := 0; i < len(s); i++ {
	_ = s[i] // byte
}

// 按字符（rune / Unicode 码点）遍历，i 是字节下标不是字符序号
for i, r := range s {
	fmt.Printf("%d:%c ", i, r) // 0:h 1:i 2:， 5:世 8:界
}
```

| 类型 | 别名 | 含义 |
|------|------|------|
| `byte` | `uint8` | 一个字节 |
| `rune` | `int32` | 一个 Unicode 码点 |

Go 源码文件本身是 UTF-8，字符串字面量按 UTF-8 存储。`for range` 会自动解码 UTF-8，遇到非法字节序列返回 `utf8.RuneError`（`\uFFFD`）且步进 1 字节。

**经典题：字符串反转（要支持中文）**

```go
// Reverse 按 Unicode 码点反转字符串
//
// 注意：直接按 byte 反转会破坏多字节 UTF-8 编码，产生乱码
func Reverse(s string) string {
	r := []rune(s)
	for i, j := 0, len(r)-1; i < j; i, j = i+1, j-1 {
		r[i], r[j] = r[j], r[i]
	}
	return string(r)
}
```

⚠️ 严格来说 rune 级反转对「组合字符」（如带音标的字母、emoji 家族序列）仍会出错，真正正确要按字素簇（grapheme cluster）处理，需借助 [x/text](https://pkg.go.dev/golang.org/x/text)。面试答出 rune 方案 + 提一句这个边界即可。

---

## 5. 子串共享底层数组的坑

```go
func extract(huge string) string {
	return huge[:10] // 共享 huge 的底层数组
}
```

和切片一样，只要子串还活着，原始的大字符串内存就无法回收。要切断引用：

```go
return strings.Clone(huge[:10]) // Go 1.18+
```

⚠️ 反过来，正因为共享，`s[i:j]` 本身是 O(1) 的，不要误以为切子串很贵。

---

## 6. 其他高频小题

**Q：字符串比较 `==` 的复杂度？**
先比长度（O(1) 就能否掉大部分），长度相同再比指针（相同则直接相等），最后 `memequal` 逐字节比。

**Q：字符串能不能是 nil？**
不能。`string` 的零值是 `""`，不存在 nil 字符串。所以「空字符串」和「未设置」无法区分，需要区分时用 `*string` 或 `sql.NullString`。

**Q：`strconv.Itoa` 和 `fmt.Sprintf("%d", n)` 选哪个？**
`strconv.Itoa`，快一个数量级，且 `Sprintf` 会让参数逃逸到堆。同理 `strconv.FormatInt`、`strconv.ParseInt` 都优于 fmt 系列。

**Q：判断子串包含 / 前后缀？**

```go
strings.Contains(s, sub)
strings.HasPrefix(s, p)
strings.HasSuffix(s, suf)
strings.EqualFold(a, b) // 忽略大小写比较，比 ToLower 后比较更快且正确处理 Unicode
```

**Q：`strings.Split("", ",")` 返回什么？**
返回 `[""]`（长度为 1 的切片），不是空切片。这是很常见的空值处理 bug 来源。

**Q：字符串拼接大量数字，怎么最快？**

```go
var sb strings.Builder
buf := make([]byte, 0, 20)
for _, n := range nums {
	buf = strconv.AppendInt(buf[:0], n, 10) // 复用缓冲区，零分配
	sb.Write(buf)
}
```

---

## 参考

- [Strings, bytes, runes and characters in Go](https://go.dev/blog/strings)
- [runtime/string.go 源码](https://github.com/golang/go/blob/master/src/runtime/string.go)
- [strings 包文档](https://pkg.go.dev/strings)
