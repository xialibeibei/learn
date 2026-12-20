# Promise 原理与手写实现

> 面试里 Promise 一般考三层：概念（状态机、链式）、手写（A+ 规范实现）、静态方法（`all` / `race` / `any` / `allSettled` 的差异与实现）。

## 1. Promise 解决了什么问题

回调风格有三个硬伤：

| 问题 | 表现 |
|------|------|
| **回调地狱** | 嵌套层级深，错误处理散落在每一层 |
| **控制反转** | 回调交给第三方库后，无法保证只调一次、一定被调用、不吞异常 |
| **无法组合** | 「并行三个请求都完成后继续」需要手写计数器 |

Promise 把「未来的值」变成一个**可传递、可组合的对象**，调用方重新拿回控制权：`then` 由 Promise 引擎保证只触发一次，异常沿链传递。

## 2. 状态机

```
            ┌──────────────┐
            │   pending    │
            └──┬────────┬──┘
       resolve │        │ reject
      ┌────────▼─┐   ┌──▼────────┐
      │ fulfilled│   │ rejected  │  状态一旦改变，不可逆、不可再变
      └──────────┘   └───────────┘
```

三条不变式：

1. 状态只能从 `pending` 单向流转，且只能变一次
2. `executor` 中的同步异常等价于 `reject`
3. `then` 的回调**永远异步执行**（放进微任务队列），即使 Promise 已经是 fulfilled

```js
const p = Promise.resolve(1);
p.then((v) => console.log('then', v));
console.log('sync');
// 输出：sync → then 1
```

## 3. 手写符合 Promise/A+ 的实现

### 3.1 基础骨架：状态与回调收集

```js
const PENDING = 'pending';
const FULFILLED = 'fulfilled';
const REJECTED = 'rejected';

class MyPromise {
  constructor(executor) {
    this.status = PENDING;
    this.value = undefined;
    this.reason = undefined;
    // pending 期间注册的 then 回调需要暂存，状态确定后再依次触发
    this.onFulfilledCallbacks = [];
    this.onRejectedCallbacks = [];

    const resolve = (value) => {
      if (this.status !== PENDING) return;  // 状态不可逆
      this.status = FULFILLED;
      this.value = value;
      this.onFulfilledCallbacks.forEach((fn) => fn());
    };

    const reject = (reason) => {
      if (this.status !== PENDING) return;
      this.status = REJECTED;
      this.reason = reason;
      this.onRejectedCallbacks.forEach((fn) => fn());
    };

    try {
      executor(resolve, reject);
    } catch (err) {
      reject(err);   // executor 同步抛错等价于 reject
    }
  }
}
```

### 3.2 then：链式调用的核心

`then` 必须返回一个**新的 Promise**，这是链式调用能成立的原因。

```js
then(onFulfilled, onRejected) {
  // 值穿透：非函数参数要被忽略，让值/错误继续沿链传递
  onFulfilled = typeof onFulfilled === 'function' ? onFulfilled : (v) => v;
  onRejected = typeof onRejected === 'function'
    ? onRejected
    : (e) => { throw e; };

  const promise2 = new MyPromise((resolve, reject) => {
    const runFulfilled = () => {
      // 用微任务保证异步语义，同时此时 promise2 已完成赋值
      queueMicrotask(() => {
        try {
          const x = onFulfilled(this.value);
          resolvePromise(promise2, x, resolve, reject);
        } catch (err) {
          reject(err);
        }
      });
    };

    const runRejected = () => {
      queueMicrotask(() => {
        try {
          const x = onRejected(this.reason);
          resolvePromise(promise2, x, resolve, reject);
        } catch (err) {
          reject(err);
        }
      });
    };

    if (this.status === FULFILLED) runFulfilled();
    else if (this.status === REJECTED) runRejected();
    else {
      // 仍在 pending，先把回调存起来
      this.onFulfilledCallbacks.push(runFulfilled);
      this.onRejectedCallbacks.push(runRejected);
    }
  });

  return promise2;
}
```

> 为什么一定要 `queueMicrotask`？除了满足「异步执行」的规范要求，还有个实现层面的原因：`new MyPromise(executor)` 中 executor 是**同步执行**的，此时 `promise2` 变量尚未完成赋值，直接引用会是 `undefined`。

### 3.3 resolvePromise：处理 then 的返回值

这是 A+ 规范中最容易写错的部分，负责处理「`then` 回调返回了另一个 Promise 或 thenable」的情况。

```js
function resolvePromise(promise2, x, resolve, reject) {
  // 1. 循环引用检测：p2 = p1.then(() => p2)
  if (promise2 === x) {
    return reject(new TypeError('Chaining cycle detected for promise'));
  }

  // 2. x 是对象或函数时，可能是 thenable
  if (x !== null && (typeof x === 'object' || typeof x === 'function')) {
    let called = false;   // thenable 可能来自不可信实现，防止重复调用
    try {
      const then = x.then;                       // 取 then 本身可能抛错（getter）
      if (typeof then === 'function') {
        then.call(
          x,
          (y) => {
            if (called) return;
            called = true;
            resolvePromise(promise2, y, resolve, reject);  // 递归展开嵌套 Promise
          },
          (r) => {
            if (called) return;
            called = true;
            reject(r);
          }
        );
      } else {
        resolve(x);       // 普通对象，直接兑现
      }
    } catch (err) {
      if (called) return;
      called = true;
      reject(err);
    }
  } else {
    // 3. 普通值
    resolve(x);
  }
}
```

### 3.4 catch 与 finally

```js
catch(onRejected) {
  return this.then(null, onRejected);   // catch 就是只传第二个参数的 then
}

finally(callback) {
  return this.then(
    // 关键：finally 不改变原有的值/错误，但要等 callback 返回的 Promise 完成
    (value) => MyPromise.resolve(callback()).then(() => value),
    (reason) => MyPromise.resolve(callback()).then(() => { throw reason; })
  );
}
```

`finally` 的两个易错点：

```js
Promise.resolve(1).finally(() => 2).then(console.log);        // 1，不是 2
Promise.resolve(1).finally(() => { throw new Error('x'); })
  .catch((e) => console.log('caught', e.message));            // caught x，finally 抛错会覆盖
```

### 3.5 验证实现是否合规

社区有官方测试套件，2872 条用例：

```bash
npm install -D promises-aplus-tests

# 需要在实现中暴露 deferred 适配器
npx promises-aplus-tests my-promise.js
```

```js
// my-promise.js 末尾
MyPromise.deferred = function () {
  const dfd = {};
  dfd.promise = new MyPromise((resolve, reject) => {
    dfd.resolve = resolve;
    dfd.reject = reject;
  });
  return dfd;
};
module.exports = MyPromise;
```

## 4. 静态方法对比与实现

| 方法 | 何时兑现 | 何时拒绝 | 返回值 |
|------|----------|----------|--------|
| `Promise.all` | **全部**成功 | **任一**失败（快速失败） | 结果数组，顺序与输入一致 |
| `Promise.allSettled` | **全部**结束（不论成败） | 永不拒绝 | `{status, value/reason}` 数组 |
| `Promise.race` | **第一个**结束的（成功或失败） | 同左 | 第一个结束者的结果 |
| `Promise.any` | **第一个**成功 | **全部**失败 | 第一个成功值 / `AggregateError` |

选型建议：

- 「几个接口都要拿到才能渲染」→ `all`
- 「几个接口都要发，失败的降级展示」→ `allSettled`（最常被漏掉的一个）
- 「加超时控制」→ `race`
- 「多个镜像源，谁先返回用谁」→ `any`

### 4.1 手写 Promise.all

```js
MyPromise.all = function (iterable) {
  return new MyPromise((resolve, reject) => {
    const items = Array.from(iterable);
    const results = new Array(items.length);
    let settledCount = 0;

    if (items.length === 0) return resolve([]);   // 空数组直接兑现

    items.forEach((item, index) => {
      // 非 Promise 值也要能处理，用 resolve 统一包装
      MyPromise.resolve(item).then(
        (value) => {
          results[index] = value;                 // 按下标写入，保证顺序
          if (++settledCount === items.length) resolve(results);
        },
        reject                                    // 任一失败立即整体失败
      );
    });
  });
};
```

### 4.2 手写 allSettled / race / any

```js
MyPromise.allSettled = function (iterable) {
  const items = Array.from(iterable).map((item) =>
    MyPromise.resolve(item).then(
      (value) => ({ status: 'fulfilled', value }),
      (reason) => ({ status: 'rejected', reason })
    )
  );
  return MyPromise.all(items);   // 转换成永不失败的 Promise 后复用 all
};

MyPromise.race = function (iterable) {
  return new MyPromise((resolve, reject) => {
    for (const item of iterable) {
      MyPromise.resolve(item).then(resolve, reject);  // 谁先落定谁生效，后续调用被状态锁忽略
    }
  });
};

MyPromise.any = function (iterable) {
  return new MyPromise((resolve, reject) => {
    const items = Array.from(iterable);
    const errors = new Array(items.length);
    let rejectedCount = 0;

    if (items.length === 0) {
      return reject(new AggregateError([], 'All promises were rejected'));
    }

    items.forEach((item, index) => {
      MyPromise.resolve(item).then(resolve, (err) => {
        errors[index] = err;
        if (++rejectedCount === items.length) {
          reject(new AggregateError(errors, 'All promises were rejected'));
        }
      });
    });
  });
};
```

### 4.3 用 race 做超时控制

```js
function withTimeout(promise, ms, message = 'timeout') {
  let timer;
  const timeout = new Promise((_, reject) => {
    timer = setTimeout(() => reject(new Error(message)), ms);
  });

  // finally 清理定时器，否则进程会被 pending 的定时器拖住不退出
  return Promise.race([promise, timeout]).finally(() => clearTimeout(timer));
}
```

> 注意 `race` 只是「不再等待」，**并不会取消**原来的 Promise——底层请求仍在跑。真正的取消要靠 `AbortController`：

```js
const controller = new AbortController();
setTimeout(() => controller.abort(), 3000);

const res = await fetch(url, { signal: controller.signal });
```

Node 18+ 内置 `fetch`，`AbortSignal.timeout(3000)` 可以更简洁地表达超时。

## 5. 常见陷阱

### 5.1 then 里返回 Promise 会被自动展开

```js
Promise.resolve(1)
  .then(() => Promise.resolve(2))   // 返回 Promise，会等它完成并取出值
  .then(console.log);               // 2
```

### 5.2 catch 之后链条会「恢复」

```js
Promise.reject(new Error('boom'))
  .catch((e) => 'recovered')        // catch 返回值使后续变成 fulfilled
  .then(console.log)                // recovered
  .catch(() => console.log('这里不会执行'));
```

### 5.3 forEach 中的异步不会被等待

```js
// 错：forEach 不认识 Promise，函数立刻返回，后面代码在请求完成前就执行了
async function wrong(ids) {
  ids.forEach(async (id) => { await save(id); });
  console.log('全部完成');   // 实际上一个都没完成
}

// 对：串行
async function serial(ids) {
  for (const id of ids) await save(id);
}

// 对：并行
async function parallel(ids) {
  await Promise.all(ids.map((id) => save(id)));
}
```

### 5.4 未处理的 rejection 会让进程退出

Node 15 起，`unhandledRejection` 的默认行为从警告变成**抛出并终止进程**。处理方式见 [错误处理与进程稳定性](error-handling.md)。

```js
Promise.reject(new Error('no catch'));
// Node 15+：[UnhandledPromiseRejection] 进程以非 0 退出码结束
```

### 5.5 循环中创建 Promise 的时机

```js
// 这里三个请求是"立刻并发发出"的，await 只是依次等结果
const promises = [fetch(a), fetch(b), fetch(c)];
for (const p of promises) await p;

// 这里才是真正的串行：上一个完成后才发起下一个
for (const url of [a, b, c]) await fetch(url);
```

## 6. 高频追问速答

**Q：Promise 是微任务吗？**
Promise 本身不是任务，它的 **`then` / `catch` / `finally` 回调**才作为微任务被调度。`new Promise(executor)` 里的 executor 是**同步执行**的。

**Q：手写 Promise 时为什么 then 要返回新 Promise，而不是 this？**
返回 `this` 会导致链上所有 `then` 共享同一个状态和值，`p.then(a).then(b)` 中 b 拿不到 a 的返回值，也无法表达「a 抛错后 b 变 rejected」。

**Q：Promise 能取消吗？**
标准 Promise 不能。可选方案：`AbortController`（Node 15+ 广泛支持，`fetch`、`fs`、`events.once` 都接受 `signal`）、包一层可取消的 wrapper，或用支持取消的库。

**Q：`Promise.all` 中一个失败了，其他的还会执行吗？**
会。`all` 只是**提前把结果 Promise 置为 rejected**，已发出的请求不会中断。需要真正停下来得配合 `AbortController`。

**Q：Promise 会导致内存泄漏吗？**
会。一个永远不 settle 的 Promise，它注册的 `then` 回调及闭包引用的对象都无法回收。典型场景：等待一个永远不会到来的事件、忘记 `clearTimeout` 的超时 Promise。排查见 [V8 内存与 GC](memory-gc.md)。

## 相关文档

| 文档 | 关系 |
|------|------|
| [异步编程模型总览](async-model.md) | Promise 在五代模型里的位置 |
| [回调模型](callback.md) | Promise 要解决的控制反转与 Zalgo |
| [事件驱动模型](event-driven.md) | 一次结果 vs 多次推送 |
| [async/await 与并发控制](async-await.md) | Promise 的语法糖与实战调度 |
| [微任务与执行顺序](event-loop-microtask.md) | then 回调何时被执行 |
| [错误处理与进程稳定性](error-handling.md) | unhandledRejection 的兜底 |
| [手写题合集](coding-questions.md) | 并发限制、重试、串行执行等衍生题 |

## 参考资料

- [Promises/A+ 规范](https://promisesaplus.com/)
- [MDN - Promise](https://developer.mozilla.org/zh-CN/docs/Web/JavaScript/Reference/Global_Objects/Promise)
- [Node.js 官方文档 - Discover Promises in Node.js](https://nodejs.org/en/learn/asynchronous-work/discover-promise)
