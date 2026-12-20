# Node.js 事件循环：六个阶段与 libuv

> 事件循环是 Node.js 面试的绝对高频考点。这篇讲**阶段划分与调度机制**，微任务、`process.nextTick` 与执行顺序推演题在 [事件循环：微任务与执行顺序](event-loop-microtask.md)。

## 1. 一句话回答

Node.js 用**单线程**跑 JavaScript，把耗时的 I/O 交给 **libuv**（内核异步机制 + 线程池）去做，libuv 通过一个循环不断检查「哪些异步操作完成了」，把对应的回调放回主线程执行。这个循环分为 6 个阶段，每一轮完整的循环叫一次 **tick**。

面试时要能补充两点，才算答到点子上：

1. **「单线程」指的只是执行 JavaScript 的线程**，Node 进程本身是多线程的（libuv 线程池默认 4 个线程 + V8 的 GC / 编译线程等）
2. **不是所有异步都走线程池**：网络 I/O 走的是操作系统的 epoll / kqueue / IOCP，文件 I/O 和部分 CPU 密集型 API 才走线程池

## 2. 整体架构

```
┌─────────────────────────────────────────────┐
│              JavaScript 应用代码              │
├─────────────────────────────────────────────┤
│      Node.js 标准库（fs / net / http ...）     │
├──────────────────┬──────────────────────────┤
│   Node Bindings  │      C/C++ Addons        │
├──────────────────┼──────────────────────────┤
│        V8        │          libuv           │
│ （执行 JS、GC）    │ （事件循环、线程池、跨平台 I/O）│
└──────────────────┴──────────────────────────┘
```

| 组件 | 职责 |
|------|------|
| **V8** | 解析并执行 JavaScript，管理堆内存与垃圾回收 |
| **libuv** | 提供事件循环、线程池，屏蔽 epoll（Linux）/ kqueue（macOS）/ IOCP（Windows）差异 |
| **Node Bindings** | JS 与 C++ 之间的胶水层，把 `fs.readFile` 这类调用转发给 libuv |

## 3. 六个阶段

libuv 的事件循环按固定顺序轮转以下阶段，每个阶段都有自己的**回调队列（FIFO）**：

```
   ┌───────────────────────────┐
┌─>│           timers          │  执行 setTimeout / setInterval 到期回调
│  └─────────────┬─────────────┘
│  ┌─────────────┴─────────────┐
│  │     pending callbacks     │  执行上一轮延迟到本轮的系统级回调（如 TCP ECONNREFUSED）
│  └─────────────┬─────────────┘
│  ┌─────────────┴─────────────┐
│  │       idle, prepare       │  libuv 内部使用，业务代码接触不到
│  └─────────────┬─────────────┘      ┌───────────────┐
│  ┌─────────────┴─────────────┐      │   incoming:   │
│  │           poll            │<─────┤  connections, │  取回 I/O 事件、执行 I/O 回调
│  └─────────────┬─────────────┘      │   data, etc.  │  队列为空时可能在此阻塞等待
│  ┌─────────────┴─────────────┐      └───────────────┘
│  │           check           │  执行 setImmediate 回调
│  └─────────────┬─────────────┘
│  ┌─────────────┴─────────────┐
└──┤      close callbacks      │  执行 close 事件回调，如 socket.on('close')
   └───────────────────────────┘
```

### 3.1 timers（定时器阶段）

执行已经到期的 `setTimeout` / `setInterval` 回调。

关键点：**定时器不精确**。`setTimeout(fn, 100)` 的语义是「**至少** 100ms 后执行」。原因有三：

1. 事件循环可能正卡在 poll 阶段处理 I/O，回来时早就超过 100ms
2. 定时器精度受操作系统调度影响
3. `setTimeout(fn, 0)` 会被 Node 强制改写为 `setTimeout(fn, 1)`（`0` 不是合法值）

```js
const start = Date.now();
setTimeout(() => {
  console.log('实际延迟：', Date.now() - start); // 可能是 200ms 甚至更多
}, 100);

// 同步阻塞 200ms，定时器只能等它跑完
const end = Date.now() + 200;
while (Date.now() < end) {}
```

### 3.2 pending callbacks（待定回调阶段）

执行被推迟到本轮循环的**系统级操作回调**，典型的是 TCP 错误：某些 \*nix 系统上 `connect` 返回 `ECONNREFUSED` 时，错误回调会被挂到这个队列。业务代码基本不需要关心。

### 3.3 poll（轮询阶段，最核心）

这个阶段做两件事：

1. 计算应该阻塞多久等待 I/O
2. 执行 poll 队列里的 I/O 回调（读文件完成、socket 可读等）

**poll 阶段的决策逻辑**（面试常问「事件循环什么时候会阻塞」）：

```
poll 队列不为空？
├─ 是 → 同步执行队列中的回调，直到队列清空或达到系统上限
└─ 否 → 检查是否有 setImmediate 回调待执行？
        ├─ 有 → 立即结束 poll，进入 check 阶段
        └─ 无 → 检查是否有已到期的定时器？
                ├─ 有 → 结束 poll，回到 timers 阶段
                └─ 无 → 阻塞在这里等待新的 I/O 事件（epoll_wait）
```

一个纯网络服务空闲时，进程 CPU 占用接近 0，就是因为它阻塞在 poll 阶段的 `epoll_wait` 上，而不是在空转。

### 3.4 check（检查阶段）

只执行 `setImmediate` 的回调。`setImmediate` 的设计目的就是「**在当前 poll 阶段结束后立刻执行**」，名字有误导性，它并不比 `setTimeout(fn, 0)` 更「immediate」。

### 3.5 close callbacks（关闭回调阶段）

执行 `close` 事件的回调，如 `socket.on('close', fn)`、`readable.destroy()` 触发的清理。

## 4. setTimeout(fn, 0) 与 setImmediate 谁先执行

**经典面试题**。答案分两种情况：

### 4.1 在主模块（顶层同步代码）中：顺序不确定

```js
setTimeout(() => console.log('timeout'), 0);
setImmediate(() => console.log('immediate'));

// 多跑几次，输出顺序可能是：
// timeout, immediate
// immediate, timeout
```

原因：`setTimeout(fn, 0)` 实际是 1ms。事件循环启动需要耗时（进程准备、模块加载），进入 timers 阶段时：

- 若已经过去了 ≥1ms，定时器到期 → `timeout` 先输出
- 若还不到 1ms，timers 阶段空过 → 走到 check 阶段 → `immediate` 先输出

这个耗时受机器性能与当时负载影响，所以**结果不稳定**。

### 4.2 在 I/O 回调中：setImmediate 恒定先执行

```js
const fs = require('fs');

fs.readFile(__filename, () => {
  setTimeout(() => console.log('timeout'), 0);
  setImmediate(() => console.log('immediate'));
});

// 稳定输出：
// immediate
// timeout
```

原因：I/O 回调本身在 **poll 阶段**执行。执行完后，事件循环的下一站就是 **check 阶段**，`setImmediate` 立刻被执行；而 `setTimeout` 要等下一轮循环回到 timers 阶段。

> 记忆口诀：**poll 之后就是 check**，所以在 I/O 回调里 `setImmediate` 永远赢。

## 5. libuv 线程池：哪些异步走线程池

这是区分「背过八股」和「真懂」的问题。

| 类型 | 实现方式 | 是否占用线程池 |
|------|----------|----------------|
| **网络 I/O**（net / http / TCP / UDP） | epoll / kqueue / IOCP，内核级异步 | ❌ 不占用 |
| **文件 I/O**（fs.*） | 线程池中同步调用阻塞 API | ✅ 占用 |
| **DNS**：`dns.lookup` | 调 `getaddrinfo`，是阻塞的 | ✅ 占用 |
| **DNS**：`dns.resolve` 系列 | 走 c-ares 库，走网络异步 | ❌ 不占用 |
| **crypto**：`pbkdf2` / `scrypt` / `randomBytes`（异步版） | CPU 密集，扔到线程池 | ✅ 占用 |
| **zlib** 异步方法 | CPU 密集，扔到线程池 | ✅ 占用 |
| `child_process` / `worker_threads` | 独立进程 / 线程 | ❌ 不占用 |

线程池默认大小是 **4**，通过环境变量调整：

```bash
# 必须在 Node 进程启动前设置，进程内 process.env 改了无效
UV_THREADPOOL_SIZE=16 node app.js
```

```js
// 也可以在代码最顶部、任何异步操作发生前设置（不推荐，容易被打乱顺序）
process.env.UV_THREADPOOL_SIZE = 16;
```

**线程池被打满的表现**：大量文件读写或 `pbkdf2` 计算时，`dns.lookup` 也跟着变慢，进而拖慢所有 HTTP 外调（因为建连要先解析域名）。这是线上一类很隐蔽的雪崩。

验证一下：

```js
const crypto = require('crypto');
const start = Date.now();

// 默认线程池 4 个线程，跑 6 个 pbkdf2
for (let i = 0; i < 6; i++) {
  crypto.pbkdf2('pwd', 'salt', 200000, 64, 'sha512', () => {
    console.log(`任务 ${i} 完成，耗时 ${Date.now() - start}ms`);
  });
}

// 输出会明显分成两批：前 4 个几乎同时完成，后 2 个要等前面让出线程
```

排查手段与调优阈值见 [性能分析与线上排查](performance.md)。

## 6. 阻塞事件循环：什么操作要避免

事件循环被阻塞时，**整个进程的所有请求都在排队**，这是 Node 最容易踩的性能坑。

| 危险操作 | 替代方案 |
|----------|----------|
| `fs.readFileSync` 读大文件 | `fs.promises.readFile`，或用 [Stream](stream.md) 分块处理 |
| `JSON.parse` / `JSON.stringify` 处理超大对象 | 分片处理、流式 JSON 解析（`stream-json`），或丢给 [worker_threads](worker-threads.md) |
| 复杂正则（灾难性回溯 ReDoS） | 简化正则、限制输入长度，见 [Node.js 安全](security.md) |
| 大数组的 `sort` / 嵌套循环 | 分批处理 + `setImmediate` 让出，或 worker 线程 |
| 同步加密：`crypto.pbkdf2Sync` | 用异步版本 |
| `while` 轮询等待 | 用事件 / Promise |

**分批让出**的写法：

```js
// 差：一次性处理 100 万条，事件循环卡死数秒
function processAll(items) {
  for (const item of items) heavyWork(item);
}

// 好：每 1000 条让出一次，其他请求有机会被处理
function processInChunks(items, done, index = 0) {
  const end = Math.min(index + 1000, items.length);
  for (let i = index; i < end; i++) heavyWork(items[i]);

  if (end < items.length) {
    setImmediate(() => processInChunks(items, done, end));
  } else {
    done();
  }
}
```

> 用 `setImmediate` 而不是 `setTimeout(fn, 0)` 让出：前者只需走到 check 阶段，后者要等下一轮 timers，且有 1ms 的最小延迟。

## 7. 浏览器事件循环 vs Node 事件循环

| 对比项 | 浏览器 | Node.js |
|--------|--------|---------|
| 规范来源 | HTML 规范定义的 event loop | libuv 实现 |
| 宏任务队列 | 一个（渲染任务、定时器等混在一起，浏览器自行调度优先级） | 按阶段分成多个队列（timers / poll / check ...） |
| 每次取任务 | 每轮**只取一个**宏任务，然后清空微任务 | 每个阶段**尽量清空该阶段队列** |
| 渲染时机 | 微任务清空后可能触发渲染 | 无渲染 |
| 独有 API | `requestAnimationFrame`、`requestIdleCallback` | `setImmediate`、`process.nextTick` |
| 微任务优先级 | 只有一个微任务队列 | `nextTick` 队列优先于 Promise 微任务队列 |

细节见 [事件循环：微任务与执行顺序](event-loop-microtask.md)。

## 8. 高频追问速答

**Q：Node.js 是单线程的吗？**
执行 JavaScript 的主线程是单线程，但 Node 进程是多线程的：libuv 线程池（默认 4）、V8 的 GC 与后台编译线程、以及可选的 `worker_threads`。所以「Node 是单线程」只是对 JS 执行模型的描述。

**Q：为什么单线程还能扛高并发？**
因为 Web 服务的瓶颈通常是 I/O 等待而不是 CPU。传统 thread-per-connection 模型下，一万个连接就要一万个线程，光是上下文切换和栈内存就撑不住；Node 用一个线程 + 事件驱动，把等待时间全部复用起来。反过来，**CPU 密集型场景 Node 就不占优势**，需要 worker 线程或多进程。

**Q：事件循环卡住了怎么定位？**
用 `perf_hooks` 的 `monitorEventLoopDelay` 采集事件循环延迟直方图，配合 CPU Profile 找出耗时函数。具体见 [性能分析与线上排查](performance.md)。

**Q：一个 tick 里能执行多少个回调？**
每个阶段会尽量清空自己的队列，但有上限保护（如 poll 阶段受系统限制），防止某个阶段饿死后续阶段。timers 阶段也是执行完所有到期定时器为止。

**Q：`setImmediate` 和 `process.nextTick` 有什么区别？**
名字取反了：`nextTick` 是在**当前操作结束后立即执行**（比任何阶段都早），`setImmediate` 是在**下一次循环的 check 阶段**执行。官方也承认命名有历史包袱。详见 [微任务与执行顺序](event-loop-microtask.md)。

## 相关文档

| 文档 | 关系 |
|------|------|
| [微任务与执行顺序](event-loop-microtask.md) | nextTick / Promise 队列优先级与推演题 |
| [异步编程模型总览](async-model.md) | 回调 / 事件 / Promise 分别进哪条队列 |
| [Promise 原理与手写](promise.md) | 微任务是怎么产生的 |
| [Stream 与背压](stream.md) | 不阻塞事件循环地处理大数据 |
| [worker_threads 多线程](worker-threads.md) | CPU 密集任务如何不卡住事件循环 |
| [性能分析与线上排查](performance.md) | 事件循环延迟监控与 CPU Profile |

## 参考资料

- [Node.js 官方文档 - The Node.js Event Loop](https://nodejs.org/en/learn/asynchronous-work/event-loop-timers-and-nexttick)
- [Node.js 官方文档 - Don't Block the Event Loop](https://nodejs.org/en/learn/asynchronous-work/dont-block-the-event-loop)
- [libuv 官方文档 - Design overview](https://docs.libuv.org/en/v1.x/design.html)
