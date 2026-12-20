# 回调模型：error-first、Zalgo 与控制反转

> 前置：[JS 异步编程模型总览](async-model.md)。Promise / async 出现之前，Node 的默认异步接口就是回调。现在新代码不该再往下叠回调，但**读老库、写 addon、做 promisify** 仍然要懂这套约定。

## 1. 回调是什么

回调（callback）= **把「做完之后干什么」当成参数传进去**。这是续延传递风格（CPS，Continuation-Passing Style）在 JS 里的日常形态：函数不 `return` 最终值，而是调用你给的 continuation。

```js
function addAsync(a, b, cb) {
  setTimeout(() => cb(null, a + b), 10);
}

addAsync(1, 2, (err, sum) => {
  if (err) return console.error(err);
  console.log(sum);   // 3
});
```

和普通 `return` 的差别：

| | `return` | 回调 |
|--|----------|------|
| 结果何时可用 | 调用栈还在时 | 可能在当前栈结束之后 |
| 错误 | `throw` | 约定传给 `cb` |
| 调用方 | 拿到返回值再往下写 | 把后续逻辑写进 `cb`（控制权交出） |

## 2. Node 的 error-first 约定

Node 核心库统一成：

```js
function callback(err, result) { /* ... */ }
```

| 规则 | 含义 |
|------|------|
| 第一个参数是 `Error` 或 `null` | 成功时必须是 `null` / `undefined`，不要省略 |
| 成功值从第二个参数起 | 多个值就 `cb(null, a, b)`，Promise 化时通常收成数组或对象 |
| **只调用一次** | 成功和失败互斥；重复调用是 bug |
| 错误要 `return` 提前退出 | `if (err) return cb(err)`，避免成功路径接着跑 |

```js
// ✅
fs.readFile(path, 'utf8', (err, data) => {
  if (err) return cb(err);
  cb(null, data);
});

// ❌ 失败后没有 return，后面 JSON.parse 还会跑
fs.readFile(path, 'utf8', (err, data) => {
  if (err) cb(err);
  cb(null, JSON.parse(data));
});
```

`util.promisify` **只认**这套约定。第一个参数不是 error、或成功时还往 `cb` 里塞 Error 对象，转出来的 Promise 会行为错乱。手写见 [coding-questions §3](coding-questions.md#3-手写-promisify)。

## 3. Zalgo 问题

Zalgo = **同一 API 有时同步回调、有时异步回调**。调用方无法预知 `cb` 是在 `fn()` 返回前还是返回后执行。

```js
const cache = new Map();

function getUser(id, cb) {
  if (cache.has(id)) {
    cb(null, cache.get(id));          // 同步！
    return;
  }
  db.query('SELECT ...', (err, row) => {
    cache.set(id, row);
    cb(err, row);                     // 异步
  });
}

const user = { name: 'before' };
getUser(1, (err, row) => { user.name = row.name; });
console.log(user.name);
// 有缓存：打印的是数据库里的名字（cb 已经跑完）
// 无缓存：打印 'before'（cb 还没跑）
```

这会破坏：

1. 调用方对「当前函数是否已经返回」的假设
2. 基于「先注册监听再触发」的代码
3. 错误堆栈（同步 throw 能被外层 try/catch，异步不行）

修复：**所有路径都异步**，用 `process.nextTick` 或 `queueMicrotask` 推迟缓存命中：

```js
function getUser(id, cb) {
  if (cache.has(id)) {
    process.nextTick(() => cb(null, cache.get(id)));
    return;
  }
  db.query('SELECT ...', cb);
}
```

Promise 从规范上消灭了这个问题：`then` **永远**进微任务，即使 `Promise.resolve(1)`。这也是「为什么 Promise 比回调安全」的核心论据之一。

> `process.nextTick` 能饿死事件循环，正当用途几乎只剩「保证 API 异步一致性」。详见 [微任务与 nextTick](event-loop-microtask.md#nexttick-的正当用途消除-zalgo)。

## 4. 控制反转（Inversion of Control）

把 `cb` 交给第三方之后，你无法保证：

| 风险 | 后果 |
|------|------|
| 不调用 | 请求永远挂起，资源不释放 |
| 调用两次 | 重复写库、重复响应（`ERR_HTTP_HEADERS_SENT`） |
| 同步调用 | Zalgo |
| 吞掉异常 | `try { cb() } catch {}` 之后你这边毫无感知 |
| 调用时 `this` 被改掉 | 依赖 `this` 的回调静默出错 |

Promise 的价值就是把控制权收回来：引擎保证 `resolve`/`reject` 只生效一次，`then` 异步，异常变成 rejection。回调做不到这一点，除非每个库都自觉。

防御性写法（自己实现桥接时）：

```js
function onceCallback(cb) {
  let called = false;
  return (err, ...args) => {
    if (called) return;
    called = true;
    cb(err, ...args);
  };
}
```

`util.promisify` 内部也有类似的「只认第一次」逻辑。

## 5. 回调地狱与组合困境

```js
fs.readFile('a.json', (e1, a) => {
  if (e1) return fail(e1);
  fs.readFile('b.json', (e2, b) => {
    if (e2) return fail(e2);
    db.query('INSERT ...', (e3) => {
      if (e3) return fail(e3);
      done();
    });
  });
});
```

痛点不只是缩进：

1. **错误处理复制 N 份**，漏一个就成 uncaught
2. **并行要手写计数器**，还要处理「一个失败了其他还在飞」
3. **不能 `return` 中间结果**给外层，函数签名被 `cb` 污染
4. 复用某一步必须把整段嵌套剪出来

并行回调的经典易错实现：

```js
function allCallbacks(tasks, done) {
  const results = [];
  let pending = tasks.length;
  if (pending === 0) return done(null, []);

  tasks.forEach((task, i) => {
    task((err, value) => {
      if (err) return done(err);     // 后面的失败可能再次调用 done → 要套 once
      results[i] = value;
      if (--pending === 0) done(null, results);
    });
  });
}
```

这些正是 `Promise.all` / `allSettled` 后来标准化的东西，见 [Promise 静态方法](promise.md#4-静态方法对比与实现)。

## 6. 和 Promise / async 的桥接

### 6.1 回调 → Promise

```js
function readFileP(path) {
  return new Promise((resolve, reject) => {
    fs.readFile(path, 'utf8', (err, data) => {
      if (err) reject(err);
      else resolve(data);
    });
  });
}
```

生产中优先 `util.promisify` 或模块自带的 Promise API（`fs.promises`、`timers/promises`）。自己包一层时注意：

1. executor 里的同步 throw 会被 Promise 变成 reject，但 **`cb` 里 throw 不会**——必须自己 `try/catch` 再 `reject`
2. 不要在 resolve 之后还碰 `cb`
3. 多返回值（`child_process.exec` 的 `stdout, stderr`）要对齐库的 `promisify.custom`

### 6.2 Promise → 回调（给老接口）

```js
function asCallback(promise, cb) {
  promise.then(
    (v) => cb(null, v),
    (e) => cb(e),
  );
}
```

只有在必须实现「既返回 Promise 又收可选 cb」的兼容层时才用。新 API 不要再提供这种双入口。

### 6.3 永远不要混在同一条控制流里

```js
// ❌ then 和回调各走各的，错误会丢
doLegacy(arg, (err, v) => { /* ... */ });
doLegacy(arg).then(/* 如果 doLegacy 并不返回 Promise，这里是 undefined */);
```

## 7. 现在还该写回调吗

| 该 | 不该 |
|----|------|
| 实现底层库、C++ addon 的完成通知 | 业务编排、多层 I/O |
| 对接只提供回调的老依赖（外包一层 Promise） | 新公开 API 只暴露 callback |
| EventEmitter / Stream 的监听器（这是事件模型，不是 error-first 回调链） | 在 async 函数里再套一层无意义的 `cb` |

ESLint 的 `n/no-callback-literal`、`promise/prefer-await-to-callbacks` 能在业务代码里拦住新的回调链。

## 8. 高频追问速答

**Q：error-first 为什么 err 在前？**
成功值个数不固定，错误只有一个；放在第一位，调用方必须先看见它。这也让 `promisify` 有稳定的拆包规则。

**Q：回调里 throw 和传入 `cb(err)` 有什么区别？**
`cb(err)` 是约定通道，调用方能处理。`throw` 发生在别人的调用栈上：若在 I/O 回调里，会变成 `uncaughtException`；若对方用 `try/catch` 包住了 `cb()`，错误被吞。见 [错误处理](error-handling.md)。

**Q：什么是 Zalgo？**
同一函数有时同步、有时异步调用 callback。修复是统一异步。Promise 从规范层避免了它。

**Q：`util.promisify` 对所有回调都能用吗？**
只对 error-first、且只回调一次的函数可靠。`addEventListener`、`fs.watch`、自定义「成功在前」的库都不能直接套。

**Q：回调和 EventEmitter 是一回事吗？**
不是。回调通常约定一次；EventEmitter 按事件名可以响 0~N 次，`emit` 还是同步的。见 [事件驱动模型](event-driven.md)。

## 相关文档

| 文档 | 关系 |
|------|------|
| [异步编程模型总览](async-model.md) | 回调在五代模型里的位置 |
| [事件驱动模型](event-driven.md) | 多次通知，不要用回调链硬模拟 |
| [Promise 原理与手写](promise.md) | 回调痛点的直接解法 |
| [微任务与执行顺序](event-loop-microtask.md) | nextTick 消除 Zalgo |
| [手写题合集](coding-questions.md) | promisify 实现 |
| [错误处理与进程稳定性](error-handling.md) | 回调里的 throw 会漏到哪 |

## 参考资料

- [Node.js 官方文档 - Error-first callbacks](https://nodejs.org/en/learn/asynchronous-work/javascript-asynchronous-programming-and-callbacks)
- [Isaac Schlueter - Design: Promise](https://blog.izs.me/2013/08/design-promise)（从回调痛点讲到 Promise）
- [MDN - Introducing asynchronous JavaScript](https://developer.mozilla.org/zh-CN/docs/Learn_web_development/Extensions/Async_JS/Introducing)
