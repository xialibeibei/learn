# Go 面试题整理

按知识点拆分的 Go 面试题集，每篇都包含「速查表 → 结论 → 原理 → 代码验证 → 追问」四层，可以当复习提纲，也可以当查漏工具。

内容对齐到 **Go 1.26**（2026-02-10 发布），涉及版本差异的地方都会标注生效版本——面试里说清版本是重要的加分点。

## 文档索引

### 基础与数据结构

| 文档 | 核心内容 |
|------|---------|
| [基础语法](./basic.md) | 值传递、new/make、iota、可比较类型、方法集、init 顺序、内存对齐、nil 的多种含义 |
| [切片 slice](./slice.md) | 底层结构、扩容规则（1.18 新公式）、共享底层数组的陷阱、截取导致的内存泄漏 |
| [map](./map.md) | hmap+bmap 与 **Swiss Table（1.24）** 两代实现、扩容与渐进式搬迁、并发不安全、LRU 手写 |
| [字符串](./string.md) | 不可变的原因、与 []byte 零拷贝互转、五种拼接方式性能、byte/rune 与遍历 |

### 类型系统与语言机制

| 文档 | 核心内容 |
|------|---------|
| [接口](./interface.md) | iface/eface/itab、**非空的 nil 接口**、类型断言、方法集、接口性能开销 |
| [defer / panic / recover](./defer.md) | LIFO 与参数求值时机、return 三步、开放编码 defer、recover 生效条件、fatal error |
| [错误处理](./error.md) | `%w` 与 Is/As/Join、包装原则、哨兵错误的替代、错误堆栈、官方放弃语法糖的结论 |
| [泛型](./generics.md) | 类型约束与 `~`、**GC Shape Stenciling 实现原理**、限制清单、何时不该用泛型 |

### 并发编程

| 文档 | 核心内容 |
|------|---------|
| [goroutine 与调度](./goroutine.md) | 与线程对比、栈增长、**五类泄漏场景**、并发数控制、优雅退出、数据竞争；完整排查见 [goroutine-leak.md](../goroutine-leak.md) |
| [channel](./channel.md) | hchan 结构与收发流程、关闭原则、select 机制、nil channel 妙用、内存模型保证 |
| [sync 与锁](./sync.md) | Mutex 正常/饥饿模式、RWMutex 写优先、WaitGroup/Once/Pool/Map、atomic、死锁排查 |
| [context](./context.md) | 四种实现、取消传播原理、WithValue 争议、Cause/WithoutCancel/AfterFunc |

### 运行时与性能

| 文档 | 核心内容 |
|------|---------|
| [GC 与内存管理](./gc-and-memory.md) | 三级分配器、三色标记与混合写屏障、GOGC/GOMEMLIMIT、**Green Tea GC**、内存上涨排查 |
| [性能优化与线上排查](./performance.md) | 七种 profile、CPU 飙高与延迟毛刺排查流程、benchmark 正确写法、**PGO**、优化方法论 |

### 工程与版本

| 文档 | 核心内容 |
|------|---------|
| [工程实践](./engineering.md) | Go Module 与 MVS、构建与交叉编译、测试体系（含 synctest）、项目分层、代码规范 |
| [版本特性](./versions.md) | 1.11～1.26 版本地图，重点展开 loopvar、迭代器、Swiss Table、synctest、Green Tea |
| [并发手写题](./coding.md) | 交替打印、协程池、令牌桶、singleflight、生产者消费者、分片计数器等 10 道白板题 |
| [对比题](./compare.md) | Go 并发 vs Java 线程（含 Loom）、Goroutine vs 协程库、error vs exception |

### 本仓库已有的原理长文

面试题里的原理部分大量引用了这几篇，建议配合阅读：

- [GMP 调度模型](../gmp.md)
- [内存管理](../memory.md)
- [垃圾回收（GC）](../gc.md)
- [内存逃逸](../escape_to_heap.md)
- [Channel 基础](../chan/base.md)
- [静态代码分析工具](../lint.md)
- [goroutine 泄漏排查](../goroutine-leak.md)

---

## 高频考点 TOP 15

按实际面试出现频率排序，时间紧就先看这些：

| # | 考点 | 位置 |
|---|------|------|
| 1 | slice 扩容规则与共享底层数组的坑 | [slice](./slice.md#2-扩容规则必考) |
| 2 | map 底层实现与并发不安全 | [map](./map.md#1-go-123-及以前hmap--bmap) |
| 3 | GMP 调度模型 | [gmp](../gmp.md) / [goroutine](./goroutine.md) |
| 4 | GC 三色标记与写屏障 | [gc-and-memory](./gc-and-memory.md#2-gc-的核心三色标记--写屏障) |
| 5 | channel 底层结构与关闭原则 | [channel](./channel.md) |
| 6 | 非空的 nil 接口 | [interface](./interface.md#2-最经典的坑非空的-nil-接口) |
| 7 | defer 执行顺序与返回值修改 | [defer](./defer.md#1-三条基本规则) |
| 8 | goroutine 泄漏的成因与排查 | [goroutine](./goroutine.md#2-goroutine-泄漏生产环境最常见的并发问题) / [完整排查](../goroutine-leak.md) |
| 9 | Mutex 的正常模式与饥饿模式 | [sync](./sync.md#1-syncmutex-的两种模式) |
| 10 | context 取消传播与必须 cancel 的原因 | [context](./context.md#2-取消是怎么传播的) |
| 11 | 内存逃逸的判断规则 | [escape_to_heap](../escape_to_heap.md) |
| 12 | 值传递、值/指针接收者、方法集 | [basic](./basic.md#5-值接收者和指针接收者怎么选) |
| 13 | 错误包装与 errors.Is/As | [error](./error.md#2-错误包装与-is--as--unwrapgo-113) |
| 14 | pprof 排查线上 CPU / 内存问题 | [performance](./performance.md#2-线上-cpu-飙高的排查流程) |
| 15 | Go 1.22 循环变量语义变更 | [versions](./versions.md#1-go-122for-循环变量的语义变更最容易被问) |

---

## 怎么用这份材料

**准备阶段**：按「基础 → 并发 → 运行时 → 工程」的顺序过一遍，每篇的速查表用来自测，答不上来的再看正文。

**答题技巧**：
1. **先给结论再展开**。面试官要的是「你知不知道」，铺垫太长会显得心虚。
2. **主动标注版本**。「Go 1.18 之前是⋯⋯之后改成了⋯⋯」这类回答的区分度非常高。
3. **原理题落到工程**。讲完 GC 原理接一句「所以线上排查时我会先看 gctrace 里的 GC 占比」，比纯背原理强得多。
4. **不知道就说不知道**，然后讲你会怎么查。硬编容易被追问穿。
5. **准备一个自己的实战案例**：一次线上排查、一次性能优化、一个并发 bug。八股是门槛，案例才是加分项。
