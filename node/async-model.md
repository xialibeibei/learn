# JS 异步编程模型：演进、对比与选型

> 这篇回答「JS 有哪几种异步模型、为什么会演变成现在这样」。具体实现拆在：[回调](callback.md)、[事件驱动](event-driven.md)、[Promise](promise.md)、[async/await](async-await.md)。调度底层见 [事件循环](event-loop.md)。

## 1. 为什么 JS 必须异步

JS 执行是**单线程**的。如果读文件、等网络都同步卡住，整个页面或整个 Node 进程都停摆。

异步的本质不是「多线程并行算」，而是：

```
发起 I/O ──► 立刻返回，线程去干别的
                │
                ▼
         事件循环发现 I/O 完成
                │
                ▼
         把回调 / then / 监听器排进队列再执行
```

所以「异步编程模型」讨论的是：**完成通知怎么交到业务手里**。模型变的是 API 形态，底下都是同一套事件循环。

| 容易混的概念 | 实际含义 |
|--------------|----------|
| 异步 | 发起后不必当场拿到结果，稍后通过某种机制通知 |
| 并发 | 一段时间内有多件未完成的事（JS 靠事件循环交错，不是多核并行） |
| 并行 | 同一时刻多个核同时算，要 [worker_threads](worker-threads.md) / 多进程 |
| 非阻塞 | 调用本身不占用线程空等；异步 API 通常非阻塞，但 `fs.readFileSync` 是同步阻塞 |

## 2. 五种模型一张表

按出现顺序：

```
回调（CPS） → 事件 / 发布订阅 → Promise（一次结果） → Generator + co → async/await
                                                      ↘ Observable（多次结果，可选）
```

| 模型 | 完成通知 | 结果次数 | 错误怎么走 | 组合能力 | 典型 API |
|------|----------|----------|------------|----------|----------|
| **回调** | 把函数传进去 | 约定一次（库可能违约） | 第一个参数 `err` | 差，靠嵌套 | `fs.readFile`、早期 ajax |
| **事件驱动** | 订阅事件名 | **0~N 次** | `'error'` 事件 | 弱，靠约定 | `EventEmitter`、DOM、Stream |
| **Promise** | 返回一个对象 | **恰好一次** | `reject` / `catch` | 强（`all`/`race`） | `fetch`、`fs.promises` |
| **Generator + co** | `yield` 一个 Promise | 一次（逐步产出） | `gen.throw` | 中 | 历史方案，现已被 async 取代 |
| **async/await** | 同步看起来的暂停 | 一次 | `try/catch` | 强，可读性最好 | 现代默认写法 |
| **Observable** | 订阅一条流 | **0~N 次** | `error` 通道 | 强（操作符） | RxJS、部分 Nest 拦截器 |

面试里把前五种讲清楚就够。Observable 作为加分：它是「会多次推送的 Promise」，和 EventEmitter 更像，只是自带取消与操作符。

## 3. 演进在解决什么

每一代都是在补上一代交不出去的控制权。

```
回调：调用方把后续逻辑交出去（控制反转）
  → 事件：同一来源可以通知多次，但「等下一次」很难组合
    → Promise：把「未来的值」变成可传递对象，调用方拿回组合权
      → async/await：不再手写 then 链，错误回到 try/catch
```

| 上一代的痛 | 下一代怎么补 |
|------------|--------------|
| 回调嵌套、错误散落、不知道会不会被调两次 | Promise：状态机只 settle 一次，`then` 可组合 |
| `then` 链一旦分支就难读 | async/await：同步控制流 + 自动执行器 |
| Promise 只能表达「一个结果」 | 事件 / Stream / Observable：表达「一串结果」 |
| 回调有时同步有时异步（Zalgo） | Promise / nextTick：**永远异步通知** |

`util.promisify`、`fs.promises`、`events.once`、`stream/promises` 都是官方在把旧模型**接到 Promise 上**，而不是淘汰它们——Stream 和 EventEmitter 在「多次推送」这件事上仍然不可替代。

## 4. 和事件循环怎么对齐

模型决定**谁把任务放进队列**，不决定队列怎么转。

| 你写的代码 | 实际进哪条队列 |
|------------|----------------|
| `fs.readFile(cb)` 的 `cb` | poll 阶段的 I/O 回调（宏任务） |
| `emitter.emit('data')` 的监听器 | **同步**执行，不进队列（`emit` 当场调） |
| `promise.then(fn)` | 微任务队列 |
| `await x` 后面的代码 | 微任务（`x` 是原生 Promise 时通常 1 个 tick） |
| `setTimeout` / `setImmediate` | timers / check 阶段 |

关键推论：

1. **EventEmitter 不是异步原语**。`emit` 是同步调用栈。异步的是「谁在 I/O 完成后再 `emit`」。
2. Promise / async 的回调一定进微任务，所以能消灭 Zalgo。
3. 回调风格的库**可以**同步调用你的 callback，这正是 [回调模型](callback.md#3-zalgo问题) 最危险的地方。

阶段细节见 [事件循环六阶段](event-loop.md)，微任务顺序见 [微任务与执行顺序](event-loop-microtask.md)。

## 5. 同一件事的四种写法

读一个文件再解析 JSON：

```js
// 1. 回调
fs.readFile(path, 'utf8', (err, raw) => {
  if (err) return handle(err);
  try { handle(null, JSON.parse(raw)); }
  catch (e) { handle(e); }
});

// 2. 事件（Readable）
const stream = fs.createReadStream(path, { encoding: 'utf8' });
let raw = '';
stream.on('data', (c) => { raw += c; });
stream.on('end', () => handle(null, JSON.parse(raw)));
stream.on('error', handle);

// 3. Promise
fs.promises.readFile(path, 'utf8')
  .then((raw) => JSON.parse(raw))
  .then((obj) => handle(null, obj))
  .catch(handle);

// 4. async/await
try {
  const obj = JSON.parse(await fs.promises.readFile(path, 'utf8'));
  handle(null, obj);
} catch (e) {
  handle(e);
}
```

大文件不该用 1/3/4 整文件读进内存，该用 2 再配合 [Stream 与背压](stream.md)。选型看的是**数据形态**，不是哪个更新潮。

## 6. 怎么选

| 场景 | 选 | 原因 |
|------|----|------|
| 一次性 I/O（查库、HTTP、读小文件） | async/await | 错误路径清晰，好组合 |
| 需要「并行等多个结果」 | `Promise.all` / `allSettled` | 回调要手写计数器 |
| 0~N 次推送（连接、日志、UI 点击） | EventEmitter / Stream | Promise 只能 settle 一次 |
| 对接老库、C++ addon | 回调，外面包 `promisify` | 库的边界仍是 error-first |
| 大字节流 | Stream + `pipeline` | 背压、内存恒定 |
| 复杂事件流变换（前端/数据管道） | Observable（RxJS） | 操作符比手写 EventEmitter 强 |
| 新业务代码里写 Generator + co | **不要** | 已被 async/await 完全覆盖 |

一条经验：**对内用 async/await；对外暴露时，一次性结果给 Promise，多次推送给 EventEmitter/Stream。** 不要让同一个函数「有时回 Promise、有时收 callback」——Node 里这叫「continuation 风格混乱」，排查成本很高。

## 7. 取消、超时、组合：模型之间的缺口

| 能力 | 回调 | 事件 | Promise | async/await |
|------|------|------|---------|-------------|
| 取消 | 自己约定，无标准 | `off` / `destroy` | 本身不能，靠 `AbortSignal` | 同 Promise，把 signal 传下去 |
| 超时 | 自己 `setTimeout` | 同左 | `Promise.race` + 清定时器 | 同左，或 `AbortSignal.timeout` |
| 并行 | 手写计数 | 不擅长 | `all` / `allSettled` | `await Promise.all(...)` |
| 串行 | 嵌套或 async 库 | 不擅长 | then 链 | `for...of` + `await` |

Promise 拿回了组合权，但**取消不是一等公民**。Node 18+ 的标准补丁是 `AbortController`：事件、流、`fetch`、`fs`、`events.once` 都能接 `signal`。这是目前把「一次结果」和「多次推送」接在同一套取消语义上的方式。

```js
const ac = new AbortController();
setTimeout(() => ac.abort(), 3000);

const raw = await fs.promises.readFile(path, { signal: ac.signal });
```

## 8. 高频追问速答

**Q：JS 异步模型有哪些？**
按通知机制分：回调、事件（发布订阅）、Promise、async/await（Promise 的语法糖）。Generator + co 是历史过渡。多次推送用事件 / Stream / Observable，不要硬套 Promise。

**Q：Promise 能取代 EventEmitter 吗？**
不能。Promise 表达「一个未来的值」，EventEmitter 表达「一个会响若干次的源头」。`events.once(emitter, 'ready')` 只是把**其中一次**接成 Promise，不是替代整个发射器。

**Q：async/await 是新的异步模型吗？**
不是新的运行时机制。它不引入新队列，只是编译/引擎把暂停点收成 `then`。事件循环行为与手写 Promise 一致，见 [async/await](async-await.md#1-asyncawait-的本质)。

**Q：Node 为什么早期全是回调？**
当时没有 Promise 标准，libuv 完成通知的最自然映射就是 C 风格的 error-first callback。ES2015 有了 Promise，Node 8 有了 `util.promisify`，Node 10+ 各模块开始给 Promise API，模型是叠上去的，不是推倒重来。

**Q：面试官说「讲一下异步」怎么组织？**
① 单线程所以必须异步；② 通知机制的五代演进；③ 和事件循环哪条队列对齐；④ 一次结果 vs 多次推送怎么选；⑤ 取消用 AbortSignal。不要一上来默写 Promise 源码。

## 相关文档

| 文档 | 关系 |
|------|------|
| [回调模型](callback.md) | error-first、Zalgo、控制反转 |
| [事件驱动模型](event-driven.md) | EventEmitter、一次 vs 多次、与 Stream 的关系 |
| [Promise 原理与手写](promise.md) | 一次结果的状态机与组合 |
| [async/await 与并发控制](async-await.md) | 语法糖、Generator、并发限制 |
| [事件循环六阶段](event-loop.md) | 宏任务从哪来 |
| [微任务与执行顺序](event-loop-microtask.md) | then / await 何时跑 |
| [Stream 流与背压](stream.md) | 多次推送 + 流量控制 |

## 参考资料

- [MDN - 异步 JavaScript](https://developer.mozilla.org/zh-CN/docs/Learn_web_development/Extensions/Async_JS)
- [Node.js 官方文档 - 不要阻塞事件循环](https://nodejs.org/en/learn/asynchronous-work/dont-block-the-event-loop)
- [Isaac Schlueter - Design: An EventEmitter](https://blog.izs.me/2013/08/design-eventemitter)
