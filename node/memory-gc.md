# V8 内存结构、垃圾回收与内存泄漏排查

> 这块是「有没有真处理过线上问题」的照妖镜。概念（分代 GC）要清楚，**排查手段**（堆快照三次对比）更要能讲出操作步骤。

## 1. V8 内存结构

```
Node 进程内存（RSS）
├── V8 堆（Heap）
│   ├── 新生代（New Space，Young Generation）
│   │   ├── From 空间（使用中）
│   │   └── To 空间（空闲，用于复制）
│   ├── 老生代（Old Space）
│   │   ├── 指针空间（含引用其他对象的对象）
│   │   └── 数据空间（纯数据，如字符串）
│   ├── 大对象空间（Large Object Space）：超过页大小的对象，直接分配、不移动
│   ├── 代码空间（Code Space）：JIT 编译后的机器码
│   └── Cell / Map 空间：隐藏类等内部结构
├── 堆外内存（External）：Buffer、ArrayBuffer
└── 栈（Stack）：调用栈、局部变量（默认约 984KB，可用 --stack-size 调整）
```

查看当前限制与用量：

```js
const v8 = require('node:v8');

console.log(v8.getHeapStatistics().heap_size_limit / 1024 / 1024, 'MB');
console.log(process.memoryUsage());
```

| `process.memoryUsage()` 字段 | 含义 |
|------------------------------|------|
| `rss` | Resident Set Size，进程占用的物理内存总量（含堆、栈、代码段） |
| `heapTotal` | V8 已向系统申请的堆大小 |
| `heapUsed` | V8 堆中实际使用的部分 |
| `external` | 绑定到 V8 的 C++ 对象内存，含 Buffer |
| `arrayBuffers` | `ArrayBuffer` / `SharedArrayBuffer` 占用（`external` 的子集） |

**堆大小上限**：Node 12 起，默认上限根据机器可用内存动态计算，64 位机器上常见为 2~4GB。不要凭记忆认定某个数值，用上面的 `heap_size_limit` 实测。显式设置：

```bash
node --max-old-space-size=4096 app.js      # 老生代上限 4GB
node --max-semi-space-size=64 app.js       # 单个 semi-space 64MB（新生代 = 2 倍）
```

> **容器场景必须显式设置**：Node 默认按宿主机内存推算堆上限，容器 limit 是 1GB 而 Node 以为自己有 4GB，结果就是 V8 还没触发 GC，进程已经被内核 OOM Killer 干掉（退出码 137，且**没有任何 JS 层日志**）。经验值：`--max-old-space-size` 设为容器 limit 的 70~75%，剩下的留给堆外内存和运行时开销。

## 2. 分代垃圾回收

分代假说：**绝大多数对象生命周期极短**。因此把堆分成两代，用不同算法：

| 特征 | 新生代 | 老生代 |
|------|--------|--------|
| 存放 | 新创建的对象 | 存活久的对象 |
| 大小 | 小（几十 MB） | 大（GB 级） |
| 算法 | Scavenge（复制） | Mark-Sweep + Mark-Compact |
| 频率 | 频繁（毫秒级） | 较少 |
| 停顿 | 很短 | 较长，需靠增量/并发优化 |
| 优化取向 | 空间换时间 | 时间换空间 |

### 2.1 新生代：Scavenge（Cheney 算法）

新生代被平分为 From 和 To 两个 semi-space，任何时刻只用其中一个。

```
回收流程：
1. 新对象分配在 From 空间
2. From 空间满 → 触发 Scavenge
3. 遍历 From 中的存活对象，复制到 To 空间（顺序排列，天然完成整理）
4. 清空 From，交换 From / To 的角色
```

代价是**一半空间被浪费**，但新生代本身很小，且复制算法只处理存活对象——新生代存活率通常很低（<20%），所以速度极快。

**晋升到老生代**的两个条件（满足其一）：

1. 对象**经历过一次 Scavenge 仍存活**（第二次被复制时晋升）
2. 复制时 To 空间使用率**超过 25%**（避免影响下一轮的 From 空间使用）

### 2.2 老生代：标记清除与标记整理

**Mark-Sweep（标记清除）**：

```
1. 标记：从 GC Roots（全局对象、执行栈、活跃闭包等）出发遍历，可达对象打标记
2. 清除：回收未被标记的对象
```

问题是产生**内存碎片**——总空闲够，但没有连续空间放大对象。

**Mark-Compact（标记整理）**：在清除后把存活对象向一端移动，消除碎片。代价是移动成本高，V8 只在内存吃紧（如需要分配大对象却碎片化严重）时才做。

### 2.3 减少停顿的优化（Orinoco 项目）

朴素的全堆标记会造成明显的 STW（Stop-The-World）停顿。V8 的应对：

| 技术 | 做法 |
|------|------|
| **增量标记（Incremental Marking）** | 把标记拆成小步，与 JS 执行交替进行；用**三色标记法**（白=未访问、灰=待处理、黑=已处理）记录进度 |
| **并发标记（Concurrent Marking）** | 标记工作放到后台线程，主线程几乎不停 |
| **并行清除 / 整理（Parallel）** | 多个辅助线程同时清理 |
| **惰性清除（Lazy Sweeping）** | 按需清理页面，不必一次性扫完 |

**写屏障（Write Barrier）**：增量/并发标记期间，JS 仍在改引用关系，可能出现「黑色对象新引用了白色对象」——这个白对象会被漏标误删。写屏障会拦截这类赋值，把对象重新变灰，保证正确性。这也是并发 GC 有额外运行时开销的原因。

观察 GC 行为：

```bash
node --trace-gc app.js
# [12345:0x...]     1250 ms: Scavenge 15.2 (17.1) -> 3.4 (18.1) MB, 1.2 / 0.0 ms
# [12345:0x...]     3410 ms: Mark-Compact 120.5 (140.2) -> 60.1 (135.0) MB, 45.6 / 0.0 ms
#                            ↑类型     GC前(总) -> GC后(总)              耗时
```

**危险信号**：Mark-Compact 后的内存**持续走高**（如 60 → 80 → 100MB 且不回落），基本可以判定为内存泄漏。

## 3. 内存泄漏的六大来源

| 来源 | 典型代码 | 修复 |
|------|----------|------|
| **全局变量 / 模块级容器** | `global.cache[key] = data`、模块顶层的 `const map = new Map()` 只增不删 | 加容量上限和 TTL（LRU） |
| **未移除的事件监听器** | 每次请求都 `emitter.on(...)`，从不 `off` | 用 `once`，或在清理逻辑里 `removeListener` |
| **未清理的定时器** | `setInterval` 的回调闭包持有大对象 | 组件销毁时 `clearInterval` |
| **闭包引用** | 回调闭包意外持有整个大对象 | 只保留需要的字段 |
| **未 settle 的 Promise** | 等待一个永不到来的事件，`then` 链上的闭包无法回收 | 加超时兜底 |
| **Buffer / 外部资源** | 大量 Buffer 缓存、未关闭的 socket / 文件句柄 | 限制缓存、确保 `destroy` |

事件监听器泄漏最典型，Node 会主动警告：

```
MaxListenersExceededWarning: Possible EventEmitter memory leak detected.
11 data listeners added to [Socket]. Use emitter.setMaxListeners() to increase limit
```

> 看到这个警告**不要靠 `setMaxListeners` 消音**，先确认是不是真泄漏。

### 用 WeakMap / WeakRef 避免泄漏

```js
// ❌ Map 强引用 key，即使 req 已结束也无法回收
const meta = new Map();
meta.set(req, { startedAt: Date.now() });

// ✅ WeakMap 的 key 是弱引用，req 无人引用时会被 GC，条目自动消失
const meta = new WeakMap();
meta.set(req, { startedAt: Date.now() });
```

`FinalizationRegistry` 可以在对象被回收时收到通知（用于诊断，不要用它做资源释放，回收时机不可预期）：

```js
const registry = new FinalizationRegistry((key) => {
  console.log(`对象 ${key} 已被回收`);
});
registry.register(someObject, 'connection:123');
```

## 4. 内存泄漏排查流程

### 4.1 第一步：确认是不是泄漏

```js
// 定时打点，观察趋势
setInterval(() => {
  const m = process.memoryUsage();
  logger.info({
    rss: (m.rss / 1048576).toFixed(1),
    heapUsed: (m.heapUsed / 1048576).toFixed(1),
    external: (m.external / 1048576).toFixed(1),
  }, 'memory');
}, 30_000);
```

判断依据：

| 现象 | 判断 |
|------|------|
| heapUsed 锯齿上升，但每次 GC 后**回不到原点**，长期单调递增 | 堆内泄漏 |
| heapUsed 平稳但 **rss / external 持续上升** | 堆外泄漏（Buffer、原生模块、未关闭的 socket） |
| 内存高但稳定在某个平台期 | 可能只是缓存/池，不是泄漏 |

### 4.2 第二步：抓堆快照

```bash
# 方式一：向进程发信号，就地生成快照（Node 12+），不需要改代码
node --heapsnapshot-signal=SIGUSR2 app.js
kill -SIGUSR2 <pid>

# 方式二：代码中主动生成
```

```js
const v8 = require('node:v8');
v8.writeHeapSnapshot(`/tmp/heap-${Date.now()}.heapsnapshot`);
```

```bash
# 方式三：开 inspector，用 Chrome DevTools 远程连接（可采集实时分配）
node --inspect=0.0.0.0:9229 app.js
# 浏览器打开 chrome://inspect
```

> 生成快照会**暂停进程**（大堆可能好几秒）并占用与堆等量的内存，线上操作要挑低峰、单实例摘流后进行。

### 4.3 第三步：三快照对比法

这是定位泄漏对象最有效的方法：

```
1. 服务启动、预热完成后 → 抓快照 A（基线）
2. 施加一段业务压力（或等待若干分钟）→ 手动触发 GC → 抓快照 B
3. 重复同样的压力 → 再次 GC → 抓快照 C
4. 在 Chrome DevTools 的 Memory 面板载入三个快照
5. 选择快照 C，视图切到 Comparison，Base 选 B（也看 B 对 A）
6. 关注 Delta 为正、且在 B→C 中持续增长的对象类型
7. 展开实例，看 Retainers（引用链），找到「是谁一直持有它」
```

手动触发 GC 需要暴露 `gc()`：

```bash
node --expose-gc app.js
```

```js
global.gc();     // 只在排查时使用，不要留在生产代码里
```

DevTools 中的两个关键指标：

| 指标 | 含义 |
|------|------|
| **Shallow Size** | 对象自身占用的内存 |
| **Retained Size** | 该对象被释放后能连带回收的总内存——**这才是找泄漏源要看的** |

### 4.4 辅助工具

| 工具 | 用途 |
|------|------|
| [clinic.js](https://clinicjs.org/) | `clinic doctor` 一键诊断，能区分是 CPU、事件循环还是 GC 问题 |
| [heapdump](https://github.com/bnoordhuis/node-heapdump) | 老牌快照工具，现在基本可被 `v8.writeHeapSnapshot` 替代 |
| `--trace-gc` / `--trace-gc-verbose` | 观察 GC 频率与回收效果 |
| `perf_hooks` 的 `PerformanceObserver` | 统计 GC 累计耗时占比 |
| Prometheus + `prom-client` | 常态化采集 `nodejs_heap_size_used_bytes` 等指标 |

```js
const { PerformanceObserver, constants } = require('node:perf_hooks');

new PerformanceObserver((list) => {
  for (const entry of list.getEntries()) {
    if (entry.duration > 100) {
      logger.warn({ kind: entry.detail?.kind, duration: entry.duration }, 'GC 停顿过长');
    }
  }
}).observe({ entryTypes: ['gc'] });
```

## 5. 一个真实的排查案例模板

面试讲经历时，按这个结构说会很清晰：

1. **现象**：服务每隔约 6 小时被重启一次，退出码 137，无 JS 异常日志
2. **初判**：137 = 128 + 9，说明是被 SIGKILL 杀的，容器 OOM，不是 V8 主动抛的 heap out of memory
3. **确认**：监控上 RSS 单调上升到容器 limit；`heapUsed` 却只有 300MB → 怀疑堆外
4. **定位**：`external` 与 RSS 同步上涨 → 检查 Buffer 相关逻辑，发现一个「按 userId 缓存用户头像 Buffer」的 Map 没有上限
5. **修复**：换成带容量上限和 TTL 的 LRU 缓存
6. **验证**：压测 2 小时，RSS 稳定在平台期，`--trace-gc` 显示 Mark-Compact 后内存能回落

> 缓存本身的设计要点（粒度、过期、更新、一致性）见根目录 [多级缓存与分布式缓存](../multi-level-cache.md)。

## 6. 高频追问速答

**Q：为什么新生代要浪费一半空间？**
Scavenge 是复制算法，必须有目标空间。新生代总量小（几十 MB），浪费的绝对值可接受，换来的是极快的回收速度和天然的内存整理。

**Q：什么是 GC Roots？**
GC 遍历的起点集合：全局对象、当前执行栈上的引用、活跃的闭包上下文、内置对象等。从 Roots 不可达的对象即可回收。

**Q：为什么 V8 有 4GB 左右的堆上限？**
历史上是浏览器场景的权衡：更大的堆意味着更长的 GC 停顿，而且 V8 早期用 32 位指针压缩来省内存。现在通过参数可以调高，但**超大堆的 Mark-Compact 停顿会很难受**，通常更好的选择是拆成多进程。

**Q：`heapUsed` 不涨但 RSS 涨，可能是什么？**
① Buffer / ArrayBuffer 等堆外内存；② 原生模块（C++ addon）泄漏；③ 内存碎片导致已释放的内存未归还系统；④ 未关闭的文件描述符 / socket。

**Q：Node 里的对象什么时候一定不会被回收？**
被 GC Roots 直接或间接引用时。常见的隐形 Root：模块级变量、`global`、活跃的定时器、注册中的事件监听器、未结束的 Promise 链。

## 相关文档

| 文档 | 关系 |
|------|------|
| [内存泄漏（JS 通用视角）](memory_leak.md) | 语言层面的泄漏成因与规避写法 |
| [闭包](closure.md) | 闭包持有引用导致泄漏的机制 |
| [性能分析与线上排查](performance.md) | CPU Profile、事件循环延迟、火焰图 |
| [Buffer 与二进制处理](buffer.md) | 堆外内存的主要来源 |
| [多进程与 cluster](process-cluster.md) | 内存超限时的重启兜底策略 |
| [多级缓存与分布式缓存](../multi-level-cache.md) | 本地缓存的容量与过期设计 |
| [线上故障排查思路](../troubleshooting.md) | 通用的排查方法论 |

## 参考资料

- [V8 Blog - Trash talk: the Orinoco garbage collector](https://v8.dev/blog/trash-talk)
- [V8 Blog - Concurrent marking in V8](https://v8.dev/blog/concurrent-marking)
- [Node.js 官方文档 - v8 模块](https://nodejs.org/api/v8.html)
- [Node.js 官方文档 - Memory diagnostics](https://nodejs.org/en/learn/diagnostics/memory)
