# 事件驱动模型：EventEmitter、一次与多次

> 前置：[JS 异步编程模型总览](async-model.md)。Node 自称「事件驱动」，但 EventEmitter **本身不异步**——异步的是 I/O 完成后谁去 `emit`。这篇把这个模型和其他三种通知机制划清边界。手写实现见 [coding-questions §1](coding-questions.md#1-手写-eventemitter)。

## 1. 模型在表达什么

Promise / 回调适合「**问一次，答一次**」。事件驱动适合「**一个源头，按名字通知，次数不定**」：

```
socket ── 'data'   ──► 可能几十次
        ── 'end'    ──► 一次
        ── 'error'  ──► 零或一次
        ── 'close'  ──► 一次
```

发布订阅的三要素：

| 要素 | EventEmitter 对应 |
|------|-------------------|
| 主题 | 事件名（字符串 / Symbol） |
| 订阅 | `on` / `once` |
| 发布 | `emit` |

和回调的差别：回调把 continuation **焊死在这一次调用上**；事件把 continuation **挂在对象的生命周期上**，来一次通知跑一次。

## 2. emit 是同步的

这是最常考的一点。

```js
const { EventEmitter } = require('node:events');
const e = new EventEmitter();

e.on('go', () => console.log('listener'));
console.log('before');
e.emit('go');
console.log('after');

// before → listener → after
```

`emit` 按注册顺序**当场**调用监听器，不进宏任务也不进微任务。所以：

1. 监听器里的重计算会**立刻卡住**当前调用栈，和在同步函数里写死循环没有区别
2. 监听器里 `throw`，后续监听器**不会执行**，异常沿 `emit` 的调用栈往上走
3. 「先 emit 再 on」会丢事件——没有内置回放（除非自己缓存）

```js
e.emit('ready');          // 此时没人听，事件蒸发
e.on('ready', handler);   // 永远收不到刚才那次
```

需要「错过也能等到」时，用状态位或改成 Promise：

```js
if (this.ready) handler();
else this.once('ready', handler);

// 或
await events.once(this, 'ready');   // 若已经 ready，应先判断，否则会挂住
```

## 3. 和 Promise 的边界

| | Promise | EventEmitter |
|--|---------|--------------|
| 结果次数 | 0 或 1（pending / settled） | 0~N |
| 通知时机 | 一定异步（微任务） | `emit` 同步 |
| 取消订阅 | 没有「退订 then」 | `off` / `removeAllListeners` |
| 多路监听 | 多个 `then` 都能拿到那一次值 | 多个 `on` 都能收到每一次 |
| 适合 | RPC、读配置、一次查询 | 连接、日志、UI、Stream 分片 |

把多次事件硬折成 Promise 会丢信息：

```js
// 只能拿到第一次 data，后面的 chunk 全丢
const first = await events.once(stream, 'data');
```

正确处理多次推送用 `for await` 或监听器 + 背压，见 [Stream](stream.md)。

反过来，把一次性结果做成事件也别扭：调用方不知道该 `on` 还是 `once`，也没有标准错误通道。一次性结果请返回 Promise。

**官方桥：**

```js
const { once, on } = require('node:events');

await once(emitter, 'ready');              // 下一次 ready，失败会听 'error'
for await (const [chunk] of on(stream, 'data')) {
  consume(chunk);
}
```

`once` 在 Node 11.13+ 可用，支持 `{ signal }` 取消。它解决的是「等下一次」，不是「订阅整个生命周期」。

## 4. error 事件的特殊规则

`EventEmitter` 触发 `'error'` 时，**如果一个监听器都没有，就同步 throw**，最终变成 `uncaughtException`。

```js
const e = new EventEmitter();
e.emit('error', new Error('boom'));   // 进程可以就此退出
```

因此：

1. 每个会出错的 emitter / stream / socket **必须** `on('error', ...)`
2. `pipeline` 优于 `pipe` 的原因之一就是统一接住 error 并销毁整条链，见 [Stream](stream.md#5-pipe-的致命缺陷与-pipeline)
3. 自己实现的类如果继承 EventEmitter，对外文档要写清会不会发 `error`

这和 Promise 的 `unhandledRejection` 是同一类「未观察的失败」，只是通道不同。进程级兜底见 [错误处理](error-handling.md#eventemitter-的-error-事件很特殊)。

## 5. 监听器泄漏

事件模型的生命周期比 Promise 长：`then` 在 settle 后可以丢掉引用，`on` 会一直挂着。

```js
// 每个请求都 on，从不 off → MaxListenersExceededWarning
app.on('request', () => {
  db.on('error', handler);
});
```

Node 默认每个事件最多 10 个监听器，超出就警告。**不要用 `setMaxListeners` 消音**，先查是不是真漏了。

常见修法：

| 场景 | 做法 |
|------|------|
| 只关心下一次 | `once` |
| 请求级订阅 | 请求结束时 `off`，或用 `{ signal: req.signal }`（Node 20+ `ee.on` 支持 AbortSignal） |
| 需要自动解绑 | `events.once` / `AbortController` |
| 对象自己就是短期的 | 让 emitter 随对象一起被回收，不要挂到全局 `app` 上 |

```js
const ac = new AbortController();
ee.on('data', handler, { signal: ac.signal });
req.on('close', () => ac.abort());   // 自动 off
```

## 6. Node 里事件驱动落在哪一层

```
你的业务
  ├─ EventEmitter（JS 层发布订阅）
  ├─ Stream（可读/可写 + 背压，内部仍是 EventEmitter）
  └─ net / http（连接与报文，对上暴露事件和流）
        └─ libuv 事件循环（epoll 等，真正的 I/O 多路复用）
```

口试时要能分开三层：

1. **libuv 事件循环**：操作系统通知「这个 fd 可读了」
2. **EventEmitter**：JS 里按名字分发
3. **业务异步模型**：你选择用回调、Promise 还是继续发事件

「Node 是事件驱动」指的是第 1 层 + 第 2 层的组合，不是说业务必须满屏 `on('xxx')`。现代业务编排更应该用 async/await，只在**真正有多次推送**的边界上暴露事件。

## 7. 和 Observable 的一句对照

RxJS Observable ≈ 「带取消和操作符的 EventEmitter」：

| | EventEmitter | Observable |
|--|--------------|------------|
| 推送 | 热的（不管有没有人听，emit 就发生） | 默认可冷可热 |
| 取消 | 手动 `off` | `unsubscribe` / `AbortSignal` |
| 变换 | 自己写 | `map` / `filter` / `switchMap` |
| Node 核心 | 内置 | 不是内置，Nest 拦截器里会碰到 |

没有 Rx 需求时，不必引入 Observable 来替代 EventEmitter。

## 8. 高频追问速答

**Q：EventEmitter 是异步的吗？**
`on`/`emit` 是同步 API。异步来自「谁在未来某个宏任务里调用 `emit`」。把 EventEmitter 说成微任务/宏任务是错的。

**Q：为什么 `error` 没有监听器要崩溃？**
失败必须被观察。没有监听器等于错误被丢弃，Node 选择快速失败，避免带病运行。Promise 在 Node 15+ 对 unhandledRejection 做了同样的选择。

**Q：`once` 和 Promise 哪个好？**
等下一次事件：`events.once`（能转 Promise，还能接 AbortSignal）。要组合多个一次性结果：先 `once` 成 Promise 再 `all`/`race`。要处理一串数据：不要 `once`。

**Q：自己 emit 时监听器里又 on/off 安全吗？**
`emit` 应先复制监听器数组再遍历，否则遍历中途 `off` 会跳过元素。Node 内置实现就是这么做的，手写时见 [coding-questions](coding-questions.md#1-手写-eventemitter)。

**Q：内存泄漏怎么查到事件上？**
`emitter.eventNames()` + `listenerCount`，或看 `MaxListenersExceededWarning`。堆快照里会看到大量同一函数的闭包，Retainers 指向某个长寿 emitter。

## 相关文档

| 文档 | 关系 |
|------|------|
| [异步编程模型总览](async-model.md) | 事件模型在五代里的位置 |
| [回调模型](callback.md) | 一次续延 vs 多次订阅 |
| [Promise 原理与手写](promise.md) | 一次性结果 |
| [Stream 流与背压](stream.md) | EventEmitter 上的流量控制 |
| [错误处理与进程稳定性](error-handling.md) | 未监听的 error |
| [手写题合集](coding-questions.md) | EventEmitter 实现细节 |
| [闭包](closure.md) | 监听器闭包持有大对象导致泄漏 |

## 参考资料

- [Node.js 官方文档 - Events](https://nodejs.org/api/events.html)
- [Node.js 官方文档 - events.once / on](https://nodejs.org/api/events.html#eventsonceemitter-name-options)
- [Node.js 官方文档 - Don't Block the Event Loop](https://nodejs.org/en/learn/asynchronous-work/dont-block-the-event-loop)
