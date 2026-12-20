# GC 与内存管理面试题

> 原理详解见 [垃圾回收（GC）](../gc.md)、[内存管理](../memory.md)、[内存逃逸](../escape_to_heap.md)。
> 本文是面试问法版：怎么答、怎么串、以及最新版本（Green Tea GC）的变化。

## 速查表

| 问题 | 一句话答案 |
|------|-----------|
| 分配器模型 | 借鉴 TCMalloc：mcache（P 本地无锁）→ mcentral（按 size class）→ mheap（全局） |
| 对象分类 | tiny（<16B 无指针，合并分配）、small（≤32KB，走 size class）、large（>32KB，直接从 mheap 取） |
| GC 算法 | 并发三色标记 + 混合写屏障 + 非分代、非移动、标记清扫 |
| STW 有几次 | 两次（标记开始、标记终止），现代版本各在百微秒级 |
| 触发时机 | 堆达到 GOGC 目标、距上次超 2 分钟、`runtime.GC()` 手动触发、`GOMEMLIMIT` 压力 |
| 最新变化 | Green Tea GC 在 Go 1.25 实验、**Go 1.26 起默认启用**，GC 开销降 10%～40% |
| 怎么调优 | 先降分配（最有效），再调 `GOGC` / `GOMEMLIMIT`，最后才考虑 `sync.Pool` |

---

## 1. 内存分配的整体链路

```
对象分配
  ├─ 编译期逃逸分析：能放栈就放栈（最快，无 GC 成本）
  └─ 逃逸到堆
       ├─ tiny  (<16B 且不含指针) → mcache.tiny 合并块
       ├─ small (≤32KB)          → mcache.alloc[sizeclass] → mcentral → mheap
       └─ large (>32KB)          → 直接 mheap 分配连续 span
```

调用链：`new`/`make`/字面量取址 → [mallocgc](https://github.com/golang/go/blob/master/src/runtime/malloc.go) → mcache（无锁快路径）→ mcentral（`cacheSpanLock`）→ mheap（全局锁）→ 向 OS 申请（`sysAlloc`，64MB 为单位的 arena）。

**为什么要三级结构？** mcache 绑定 P，**分配路径完全无锁**，这是 Go 分配性能的关键。只有本地缓存耗尽才逐级向上加锁申请。

**size class**：把小对象归到 68 个规格（8B、16B、24B、32B⋯⋯），避免任意大小带来的碎片管理成本。代价是内部碎片——申请 17 字节实际占 24 字节。这也是为什么结构体字段顺序（内存对齐）会影响实际内存占用，见 [基础题](./basic.md#8-内存对齐结构体字段顺序为什么影响大小)。

---

## 2. GC 的核心：三色标记 + 写屏障

**三色抽象**：
- 白色：未被访问，回收候选
- 灰色：已访问但其引用还没扫完（在工作队列里）
- 黑色：自己和引用都已扫完

流程：根对象（栈、全局变量、寄存器）置灰 → 循环从灰色队列取对象、扫描其引用把白变灰、自己变黑 → 灰色队列空则标记结束，剩余白色对象全部回收。

**为什么需要写屏障？** 因为标记和用户代码**并发**执行。如果没有屏障，会发生「对象丢失」：

```
条件同时满足时白色对象会被误回收：
① 黑色对象新增了指向白色对象的引用
② 所有指向该白色对象的灰色路径都被删除
```

**两种不变式**：
- **强三色不变式**：黑色对象不允许指向白色对象（Dijkstra 插入屏障保证）
- **弱三色不变式**：黑色可指向白色，但该白色必须有其他灰色对象可达（Yuasa 删除屏障保证）

**Go 1.8 起的混合写屏障（Hybrid Write Barrier）**：

```
写屏障伪代码：
  shade(*slot)   // 删除屏障：把被覆盖的旧引用置灰
  shade(ptr)     // 插入屏障：把新写入的引用置灰
  *slot = ptr
```

配合「GC 开始时把所有栈上对象直接标黑」，实现了**栈上写操作无需屏障**（栈写太频繁，加屏障成本无法接受），从而**取消了重新扫描栈的第二次 STW**，把 STW 从毫秒级压到百微秒级。这是 Go GC 延迟表现的分水岭，面试必答点。

---

## 3. GC 的四个阶段与 STW

| 阶段 | 是否 STW | 做什么 |
|------|---------|--------|
| Sweep Termination | STW ① | 清扫上一轮残留的 span，准备开始 |
| Mark（并发标记） | 否 | 启用写屏障，25% 的 CPU 跑标记 worker，与用户代码并发 |
| Mark Termination | STW ② | 关闭写屏障、处理剩余工作、统计下一轮触发阈值 |
| Sweep（并发清扫） | 否 | 惰性清扫，分配时顺带清扫需要的 span |

**辅助标记（mutator assist）**：如果用户 goroutine 分配得太快，标记跟不上，运行时会强制它「按分配量比例干一部分标记工作」再继续。表现是**分配密集的代码段延迟突然升高**——这是 GC 压力大的典型信号，pprof 里能看到 `runtime.gcAssistAlloc`。

---

## 4. GC 触发时机与调优

**三个触发点**：
1. **堆增长**：`目标堆大小 = 上次存活堆 × (1 + GOGC/100)`。默认 `GOGC=100`，即堆翻倍就触发。
2. **定时**：距上次 GC 超过 2 分钟（`forcegcperiod`）强制触发一次。
3. **手动**：`runtime.GC()`（阻塞式，只在测试/特殊场景用）。

**两个旋钮**：

```bash
GOGC=100      # 默认。调大（如 400）→ GC 次数少、内存占用高、吞吐好
              # 调小（如 50）→ 内存省、GC 频繁、CPU 开销大
              # GOGC=off 关闭（必须配 GOMEMLIMIT，否则必然 OOM）

GOMEMLIMIT=4GiB  # Go 1.19 引入的软内存上限
                 # 接近上限时 GC 会更激进，是防 OOM 的正确姿势
```

**GOMEMLIMIT 的正确用法**（容器场景强烈推荐）：

```go
// 设成容器内存限额的 80%~90%，留出栈、运行时开销和非堆内存的余量
// K8s: GOMEMLIMIT = limits.memory * 0.85
```

它是**软限制**：Go 会尽力通过更频繁的 GC 把内存压下去，但如果活跃对象本身就超了，它不会 OOM kill 你，而是持续 GC（可能表现为 CPU 打满的"GC 死亡螺旋"）。所以要配合监控。

**ballast（内存压舱物）已过时**：`GOMEMLIMIT` 出来之前，大家用 `make([]byte, 10<<30)` 这种技巧抬高 GC 触发阈值。Go 1.19 之后不要再用这个 hack。

---

## 5. Green Tea GC（Go 1.25 实验 / Go 1.26 默认）

**要解决的问题**：传统标记算法逐个对象追指针，内存访问跳跃、CPU 缓存命中率低。现代机器上 GC 的瓶颈已经不是算力而是**内存延迟**，而且核数越多，争抢内存带宽越严重。

**做法**：不再以单个小对象为扫描单位，而是**以 span（同规格对象的连续内存块）为单位批量扫描**。把待扫描的工作按 span 聚合，扫描时连续访问一大块内存，大幅提升缓存局部性和预取效率。

**效果**：官方数据 GC 开销（占总 CPU 的比例）降低 10%～40%，小对象多、核数多的服务收益最明显。**业务代码零改动**。

**版本状态**：Go 1.25 `GOEXPERIMENT=greenteagc` 可选启用；**Go 1.26 起默认**，可用 `GOEXPERIMENT=nogreenteagc` 回退（官方计划在 1.27 移除这个逃生舱）。

**追问：Go 为什么不做分代 GC？**
分代假说（"大部分对象朝生夕死"）在 Go 里被削弱了：**逃逸分析已经把大量短命对象留在栈上**，能进堆的对象存活率相对更高，分代收益小于其代价（需要卡表/记忆集、更重的写屏障，且 Go 的写屏障要保持简单以维持低延迟）。官方多次评估后选择了「非分代 + 优化标记效率」的路线，Green Tea 正是这个方向的产物。

---

## 6. 排查 GC 问题的手法

```bash
# 1. 最快速的现场诊断：打印每轮 GC 的详细信息
GODEBUG=gctrace=1 ./app
# gc 12 @2.045s 3%: 0.021+1.9+0.015 ms clock, 0.17+0.35/1.8/0+0.12 ms cpu,
#   9->10->5 MB, 10 MB goal, 8 P
# 解读：第 12 轮 GC，程序启动 2.045s，GC 累计占 CPU 3%，
#       STW0.021ms + 并发标记 1.9ms + STW0.015ms，
#       堆从 9MB 增长到 10MB 触发、回收后剩 5MB，下轮目标 10MB

# 2. 内存分配画像
go tool pprof http://localhost:6060/debug/pprof/heap        # 当前存活（查泄漏）
go tool pprof -sample_index=alloc_objects \
  http://localhost:6060/debug/pprof/allocs                  # 累计分配次数（查 GC 压力源）

# 3. 看 GC 与调度的时间线
curl -o trace.out http://localhost:6060/debug/pprof/trace?seconds=5
go tool trace trace.out

# 4. 代码内埋点
var ms runtime.MemStats
runtime.ReadMemStats(&ms) // 注意：会 STW，别高频调用
// 更好的选择：runtime/metrics 包（无 STW，指标更细）
```

**关键指标含义**：

| 指标 | 含义 | 关注点 |
|------|------|--------|
| `HeapAlloc` | 当前存活堆对象字节数 | 持续单调上涨 = 泄漏 |
| `HeapSys` | 从 OS 申请的堆内存 | 和 RSS 对比看归还情况 |
| `NumGC` / GC 频率 | GC 轮次 | 每秒好几次 = 分配太猛 |
| `PauseTotalNs` | 累计 STW | 单次 > 1ms 需要深挖 |
| `gc CPU fraction` | GC 占 CPU 比例 | >10% 就该优化了 |

---

## 7. 降低 GC 压力的具体手段（按性价比排序）

1. **减少堆分配**——最有效，其余都是补救。
   ```bash
   go build -gcflags="-m -m" ./...   # 看哪些变量逃逸了，为什么
   go test -bench=. -benchmem        # 看 allocs/op，这个数字才是重点
   ```
2. **预分配容量**：`make([]T, 0, n)`、`make(map[K]V, n)`、`strings.Builder.Grow(n)`。
3. **值类型代替指针**：`[]User` 比 `[]*User` 少 n 次分配，且 GC 扫描时可以整体跳过（如果 User 内无指针）。
4. **避免隐式分配**：`fmt.Sprintf` → `strconv`；`interface{}` 装箱；闭包捕获变量；`[]byte`↔`string` 转换。
5. **复用对象**：`sync.Pool`（见 [sync](./sync.md#5-syncpool)）、复用 buffer、`buf = buf[:0]`。
6. **调 GOGC / GOMEMLIMIT**：内存有富余就把 GOGC 调大换吞吐。
7. **大对象特殊处理**：>32KB 直接走 mheap，频繁分配大对象会造成堆碎片，考虑池化或分块。

---

## 8. 内存持续上涨怎么排查？（场景题）

先分清**三种情况**：

| 现象 | 可能原因 | 定位方法 |
|------|---------|---------|
| `HeapAlloc` 涨 | 真泄漏：全局 map 只增不删、切片持有大数组、闭包捕获 | heap profile 对比两个时间点（`-base`） |
| `HeapAlloc` 平稳但 RSS 涨 | 内存未归还 OS（Go 用 `MADV_FREE` 时 RSS 不立即降）、堆碎片 | 看 `HeapIdle`/`HeapReleased`；`GODEBUG=madvdontneed=1` 强制立即归还 |
| goroutine 数涨 | goroutine 泄漏，每个至少占 2KB 栈 + 它引用的对象 | goroutine profile，见 [goroutine](./goroutine.md#2-goroutine-泄漏生产环境最常见的并发问题) |

```bash
# 对比两个时刻的堆快照，直接看出增量来自哪里
curl -o base.heap http://localhost:6060/debug/pprof/heap
sleep 600
curl -o now.heap http://localhost:6060/debug/pprof/heap
go tool pprof -base base.heap now.heap
```

**Go 里典型的"泄漏"清单**：
- goroutine 泄漏（最常见）
- 全局 map/切片当缓存但没有淘汰策略
- `time.Ticker` 忘了 `Stop`
- 大切片/大字符串截取后保留（见 [slice](./slice.md#4-经典陷阱切片截取导致的内存泄漏)）
- `context` 没有 cancel
- cgo 分配的内存（Go GC 完全看不到，必须手动 free）
- `runtime.SetFinalizer` 形成引用环，或 finalizer 阻塞导致对象堆积

---

## 9. 常见追问速答

**Q：Go 的 GC 是移动的（compacting）吗？** 不是。对象地址稳定，所以可以安全地把指针传给 cgo。代价是无法通过压缩消除堆碎片，靠 size class 机制缓解。

**Q：栈上的对象需要 GC 吗？** 不需要，函数返回即释放。但**栈会被 GC 扫描**（作为根），栈很深或 goroutine 很多时扫描成本不低。

**Q：Go 会把内存还给操作系统吗？** 会。`scavenger` 后台把长时间空闲的页归还，默认用 `MADV_FREE`（Linux 4.5+），这时 RSS 不会立刻下降，OS 在有压力时才真正回收——所以**监控看到 RSS 高不一定是问题**。

**Q：`runtime.GC()` 该不该在生产调用？** 一般不该，它会强制完整 STW GC。合理场景：压测前清理干扰、大批量任务之间主动释放、debug 时确认对象是否可达。

**Q：GC 和 STW 的关系，一次 GC 停顿多久？** 现代 Go（1.14+）两次 STW 通常各在 10～100μs，与堆大小基本无关（因为不再重扫栈）。如果观测到毫秒级停顿，八成是 goroutine 数量极多（栈扫描）或存在长时间不进入安全点的代码。

**Q：怎么知道一个变量分配在栈还是堆？** `go build -gcflags="-m"`。规则参考 [内存逃逸](../escape_to_heap.md)：指针被返回、赋给接口、被闭包捕获、大小超过栈帧限制、编译期大小不确定（如 `make([]int, n)`）都会逃逸。

---

## 参考

- [垃圾回收（本仓库）](../gc.md) / [内存管理（本仓库）](../memory.md) / [内存逃逸（本仓库）](../escape_to_heap.md)
- [A Guide to the Go Garbage Collector（官方）](https://go.dev/doc/gc-guide)
- [Green Tea GC 设计文档](https://github.com/golang/go/issues/73581)
- [runtime/mgc.go 源码](https://github.com/golang/go/blob/master/src/runtime/mgc.go)
