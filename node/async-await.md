# async/await 原理、错误处理与并发控制

> 前置：[Promise 原理与手写](promise.md)。这篇讲 `async/await` 的**语法糖展开**、**错误处理的坑**，以及工程中最实用的**并发控制**。

## 1. async/await 的本质

两句话：

1. `async` 函数**总是返回 Promise**。函数内 `return x` 等价于 `Promise.resolve(x)`，抛错等价于 `Promise.reject(err)`
2. `await` 是 **Generator + 自动执行器**的语法糖，暂停函数执行，把后续代码挂成微任务

```js
async function f() {
  return 1;
}
// 等价于
function f() {
  return Promise.resolve(1);
}
```

### 1.1 用 Generator 还原 async/await

```js
// async 版本
async function getUser(id) {
  const user = await fetchUser(id);
  const orders = await fetchOrders(user.id);
  return { user, orders };
}

// Generator 版本：完全等价
function* getUserGen(id) {
  const user = yield fetchUser(id);
  const orders = yield fetchOrders(user.id);
  return { user, orders };
}
```

差别只在于：Generator 需要有人不断调 `next()` 推进，`async` 函数则由引擎内置了这个「自动执行器」。手写这个执行器（也就是 `co` 库的核心）：

```js
/**
 * 自动执行 Generator，遇到 yield 的 Promise 就等它完成再推进
 * @param {GeneratorFunction} genFn
 * @returns {Function} 返回 Promise 的函数
 */
function co(genFn) {
  return function (...args) {
    const gen = genFn.apply(this, args);

    return new Promise((resolve, reject) => {
      // step 负责推进一次 Generator，key 是 'next' 或 'throw'
      function step(key, arg) {
        let result;
        try {
          result = gen[key](arg);
        } catch (err) {
          return reject(err);        // Generator 内抛错 → 整体 reject
        }

        const { value, done } = result;
        if (done) return resolve(value);

        // 把 yield 出来的值统一包成 Promise，完成后把结果回灌给 Generator
        Promise.resolve(value).then(
          (val) => step('next', val),
          (err) => step('throw', err)  // 用 gen.throw 把错误抛回 await 所在位置
        );
      }

      step('next');
    });
  };
}

// 用法：与 async 函数行为一致
const getUser = co(getUserGen);
getUser(1).then(console.log);
```

调用链：`co(genFn)` → 返回包装函数 → 内部 `step('next')` → `gen.next()` 拿到 Promise → `Promise.then` → 再次 `step` → 直到 `done`。理解了这个循环，就理解了 `await` 为什么能「暂停」。

### 1.2 await 在事件循环中的位置

`await` 右侧**同步求值**，右侧之后的代码进入微任务队列。详细推演题见 [微任务与执行顺序](event-loop-microtask.md)。

## 2. 错误处理

### 2.1 try/catch 能捕获什么

```js
async function demo() {
  try {
    await mayReject();          // ✅ 能捕获
    syncMayThrow();             // ✅ 能捕获
  } catch (err) {
    console.error(err);
  }
}
```

捕获不到的情况：

```js
async function demo() {
  try {
    // ❌ 没有 await，Promise 的 rejection 逃出了 try 块
    mayReject();

    // ❌ 回调里的异常在另一个调用栈上
    setTimeout(() => { throw new Error('boom'); }, 0);

    // ❌ 事件回调同理
    emitter.on('data', () => { throw new Error('boom'); });
  } catch (err) {
    console.error('捕获不到上面三种');
  }
}
```

前两种要靠 [错误处理与进程稳定性](error-handling.md) 里的 `uncaughtException` / `unhandledRejection` 兜底。

### 2.2 Promise.all 中的错误：注意「漏网的 rejection」

```js
// 隐患：a 失败后立即 reject，但 b 之后也失败的话，b 的 rejection 无人处理
try {
  await Promise.all([taskA(), taskB()]);
} catch (err) {
  // 只拿到 a 的错误；若 b 稍后也 reject，会触发 unhandledRejection
}
```

稳妥写法是用 `allSettled` 收集全部结果：

```js
const results = await Promise.allSettled([taskA(), taskB()]);
const failed = results.filter((r) => r.status === 'rejected');
if (failed.length) {
  logger.warn({ errors: failed.map((f) => f.reason) }, '部分任务失败');
}
```

### 2.3 Go 风格的错误返回

避免每个调用都套一层 try/catch，可以用一个小工具把错误变成返回值：

```js
/**
 * 把 Promise 的成功/失败统一成 [error, data] 元组
 */
function to(promise) {
  return promise.then((data) => [null, data]).catch((err) => [err, undefined]);
}

// 使用
const [err, user] = await to(fetchUser(id));
if (err) return ctx.throw(500, '用户查询失败');
```

### 2.4 保留调用栈

`async` 函数的错误栈在跨越 `await` 后曾经会丢失上层信息。Node 12+ 默认开启零成本 async stack traces，栈信息基本完整；但**从回调风格 API 转成 Promise 时**（如 `util.promisify` 包裹的老代码）仍可能断裂。定位困难时可临时开启：

```bash
node --stack-trace-limit=50 app.js
```

抛错时优先用 `Error` 对象并带上 `cause`，比字符串信息量大得多：

```js
try {
  await db.query(sql);
} catch (err) {
  throw new Error(`查询订单失败: orderId=${orderId}`, { cause: err });  // Node 16.9+
}
```

## 3. 并发控制（工程中最实用的部分）

### 3.1 串行 vs 并行

```js
// 串行：耗时 = t1 + t2 + t3
const a = await taskA();
const b = await taskB();
const c = await taskC();

// 并行：耗时 = max(t1, t2, t3)
const [a, b, c] = await Promise.all([taskA(), taskB(), taskC()]);
```

**只有存在数据依赖时才该串行**。代码 review 里连续几个无依赖的 `await` 是最常见的性能问题。

有依赖时也可以部分并行：

```js
const user = await fetchUser(id);
// 下面两个都只依赖 user，可以并行
const [orders, coupons] = await Promise.all([
  fetchOrders(user.id),
  fetchCoupons(user.id),
]);
```

### 3.2 限制并发数（手写 pLimit）

全并发同样危险：1000 个 ID 一次性 `Promise.all` 打给数据库，连接池瞬间打满。

```js
/**
 * 并发限制器：最多同时运行 limit 个任务
 * @param {number} limit 最大并发数
 * @returns {Function} 接收返回 Promise 的函数，返回同样的 Promise
 */
function pLimit(limit) {
  let activeCount = 0;
  const queue = [];

  // 一个任务结束后，从队列里取下一个补位
  const next = () => {
    activeCount--;
    if (queue.length > 0) queue.shift()();
  };

  const run = async (fn, resolve, reject) => {
    activeCount++;
    try {
      resolve(await fn());
    } catch (err) {
      reject(err);
    } finally {
      next();
    }
  };

  return (fn) =>
    new Promise((resolve, reject) => {
      const task = () => run(fn, resolve, reject);
      if (activeCount < limit) task();
      else queue.push(task);      // 超出并发上限，先排队
    });
}

// 使用：1000 个任务，最多 5 个并发
const limit = pLimit(5);
const results = await Promise.all(
  ids.map((id) => limit(() => fetchDetail(id)))
);
```

调用链：`pLimit(5)` → 返回 `limit` 函数 → 每次调用创建 Promise 并判断 `activeCount` → 未超限直接 `run`，超限则压入 `queue` → 任一任务在 `finally` 中调用 `next` 出队补位。

> 生产环境直接用 [p-limit](https://github.com/sindresorhus/p-limit)（ESM）或 [p-map](https://github.com/sindresorhus/p-map)（自带 `concurrency` 选项）即可，上面的实现主要用于面试手写。

### 3.3 分批执行

比并发限制更简单粗暴，但会有「木桶效应」（每批都要等最慢的那个）：

```js
async function inBatches(items, size, handler) {
  const results = [];
  for (let i = 0; i < items.length; i += size) {
    const batch = items.slice(i, i + size);
    results.push(...(await Promise.all(batch.map(handler))));
  }
  return results;
}
```

### 3.4 带退避的重试

```js
/**
 * 指数退避重试
 * @param {Function} fn 返回 Promise 的函数
 * @param {object} options retries 重试次数、baseDelay 基础延迟、shouldRetry 判定函数
 */
async function retry(fn, { retries = 3, baseDelay = 200, shouldRetry = () => true } = {}) {
  let lastErr;
  for (let attempt = 0; attempt <= retries; attempt++) {
    try {
      return await fn();
    } catch (err) {
      lastErr = err;
      if (attempt === retries || !shouldRetry(err)) break;

      // 指数退避 + 随机抖动，避免大量客户端同时重试造成二次冲击
      const delay = baseDelay * 2 ** attempt + Math.random() * 100;
      await new Promise((r) => setTimeout(r, delay));
    }
  }
  throw lastErr;
}

// 只对网络错误和 5xx 重试，4xx 直接失败
await retry(() => callApi(), {
  shouldRetry: (e) => e.code === 'ECONNRESET' || e.status >= 500,
});
```

> 重试要配合幂等性设计，否则可能造成重复下单。相关思路见根目录 [分布式数据一致性](../distributed-consistency.md)。

## 4. for await...of 与异步迭代器

处理「一批一批到来」的数据（分页拉取、消费流、读大文件）时最顺手：

```js
// 逐行读取大文件，内存占用恒定
const readline = require('node:readline');
const fs = require('node:fs');

const rl = readline.createInterface({
  input: fs.createReadStream('large.log'),
  crlfDelay: Infinity,
});

for await (const line of rl) {
  process(line);
}
```

自定义异步迭代器，把分页接口包成可迭代对象：

```js
async function* paginate(fetchPage, pageSize = 100) {
  let page = 1;
  while (true) {
    const items = await fetchPage(page, pageSize);
    if (items.length === 0) return;
    yield* items;                     // 逐条产出
    if (items.length < pageSize) return;
    page++;
  }
}

for await (const order of paginate(fetchOrderPage)) {
  await handle(order);                // 天然串行，不会一次性把全量数据装进内存
}
```

注意：`for await...of` 是**串行**的。需要并发时要自己配合 [3.2 的并发限制](#32-限制并发数手写-plimit)。

## 5. 顶层 await

只在 **ESM** 中可用（`.mjs` 或 `package.json` 中 `"type": "module"`）：

```js
// config.mjs
const config = await loadRemoteConfig();
export default config;
```

代价：顶层 `await` 会**阻塞该模块及其所有导入方**的求值。用在配置加载这类必须先完成的场景没问题，滥用会拖慢启动。CommonJS 中无法使用，只能用立即执行的 async 函数：

```js
(async () => {
  const config = await loadRemoteConfig();
  start(config);
})();
```

模块系统差异见 [CommonJS 与 ESM](module-system.md)。

## 6. AsyncLocalStorage：跨异步调用的上下文透传

面试里问到「怎么实现全链路 traceId」时，这是标准答案。它基于 `async_hooks`，能让上下文在 `await`、回调、定时器之间自动传递，不需要层层传参。

```js
const { AsyncLocalStorage } = require('node:async_hooks');
const { randomUUID } = require('node:crypto');

const als = new AsyncLocalStorage();

// 中间件：为每个请求建立独立的上下文
app.use((req, res, next) => {
  const store = new Map([['traceId', req.headers['x-trace-id'] || randomUUID()]]);
  als.run(store, next);
});

// 任意深度的调用栈里都能取到，无需传参
function logger(msg) {
  const traceId = als.getStore()?.get('traceId');
  console.log(JSON.stringify({ traceId, msg }));
}
```

注意事项：

1. 有一定性能开销（各版本持续优化中），高 QPS 服务上线前建议压测对比
2. `getStore()` 可能返回 `undefined`（不在 `run` 的上下文中调用时），必须做空值判断
3. 不要往 store 里塞大对象，请求结束前它无法被回收

## 7. 高频追问速答

**Q：async 函数里不写 await 会怎样？**
函数体全部同步执行，但返回值仍被包成 Promise。ESLint 的 `require-await` 规则会提示这种「假异步」函数。

**Q：await 一个非 Promise 值会怎样？**
会被 `Promise.resolve()` 包装，仍产生一个微任务，函数在此让出执行权。所以 `await 0` 是一种常见的「主动让出」写法（但让出的是微任务粒度，不能解除事件循环阻塞，那需要 `setImmediate`）。

**Q：async/await 比 Promise.then 性能差吗？**
现代 V8 中差距可以忽略，`await` 反而因为省去了闭包创建、栈帧可复用而在部分场景更快。可读性收益远大于性能差异。

**Q：怎么在 CommonJS 里优雅处理启动时的异步初始化？**
导出一个 Promise 或初始化函数，让调用方 `await` 它；不要在模块顶层用「即发即忘」的 async IIFE，否则调用方无法知道初始化是否完成，也捕获不到错误。

**Q：`await` 会阻塞事件循环吗？**
不会。`await` 让出执行权后，事件循环继续处理其他任务。真正阻塞事件循环的是同步的 CPU 密集计算，见 [事件循环](event-loop.md#6-阻塞事件循环什么操作要避免)。

## 相关文档

| 文档 | 关系 |
|------|------|
| [异步编程模型总览](async-model.md) | async/await 不是新的运行时模型 |
| [Promise 原理与手写](promise.md) | async/await 的底层 |
| [微任务与执行顺序](event-loop-microtask.md) | await 的调度时机 |
| [CommonJS 与 ESM](module-system.md) | 顶层 await 的前提 |
| [错误处理与进程稳定性](error-handling.md) | 捕获不到的异常怎么兜底 |
| [手写题合集](coding-questions.md) | 并发限制、重试、任务队列的更多变体 |

## 参考资料

- [MDN - async function](https://developer.mozilla.org/zh-CN/docs/Web/JavaScript/Reference/Statements/async_function)
- [Node.js 官方文档 - AsyncLocalStorage](https://nodejs.org/api/async_context.html)
- [V8 Blog - Faster async functions and promises](https://v8.dev/blog/fast-async)
