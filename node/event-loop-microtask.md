# 事件循环：微任务、nextTick 与执行顺序

> 承接 [事件循环：六个阶段与 libuv](event-loop.md)。上一篇讲阶段划分，这篇专攻**队列优先级**和**输出顺序推演题**——笔试里出现频率最高的一类题。

## 1. 任务分类

Node.js 中的「任务」分成三档，优先级从高到低：

| 档次 | 归属队列 | 触发者 |
|------|----------|--------|
| **1. nextTick 队列** | `process.nextTick()` | Node 独有，不属于标准微任务 |
| **2. 微任务队列** | `Promise.then/catch/finally`、`queueMicrotask()`、`await` 之后的代码、`MutationObserver`（浏览器） | V8 提供 |
| **3. 宏任务** | `setTimeout` / `setInterval`（timers 阶段）、I/O 回调（poll 阶段）、`setImmediate`（check 阶段）、`close` 回调 | libuv 各阶段队列 |

核心规则只有一条，但必须背准：

> **每执行完一个宏任务（以及每个阶段切换时），先清空 nextTick 队列，再清空微任务队列；两个队列都清空后，才继续下一个宏任务。**

配套的两条推论：

1. nextTick 队列清空过程中新加入的 nextTick，**仍在本次清空中执行**（所以能饿死事件循环）
2. 微任务执行中产生的 nextTick，要等**当前微任务队列全部清空后**才执行

## 2. process.nextTick 与 Promise.then 的关系

```js
process.nextTick(() => {
  console.log('nextTick 1');
  Promise.resolve().then(() => console.log('promise in nextTick'));
});
process.nextTick(() => console.log('nextTick 2'));

Promise.resolve().then(() => {
  console.log('promise 1');
  process.nextTick(() => console.log('nextTick in promise'));
});
```

输出：

```
nextTick 1
nextTick 2
promise 1
promise in nextTick
nextTick in promise
```

逐步推演：

| 步骤 | nextTick 队列 | 微任务队列 | 输出 |
|------|---------------|------------|------|
| 同步代码结束 | `[nt1, nt2]` | `[p1]` | — |
| 清空 nextTick：执行 nt1 | `[nt2]` | `[p1, pInNt]` | `nextTick 1` |
| 清空 nextTick：执行 nt2 | `[]` | `[p1, pInNt]` | `nextTick 2` |
| nextTick 空 → 转微任务：执行 p1 | `[ntInP]` | `[pInNt]` | `promise 1` |
| 继续清空微任务：执行 pInNt | `[ntInP]` | `[]` | `promise in nextTick` |
| 微任务空 → 回头清 nextTick | `[]` | `[]` | `nextTick in promise` |

### nextTick 会饿死事件循环

```js
// 危险：递归 nextTick，事件循环永远进不到下一阶段
let i = 0;
function loop() {
  if (i++ < Infinity) process.nextTick(loop);
}
loop();

setTimeout(() => console.log('永远不会执行'), 0);
```

而换成 `setImmediate` 递归就是安全的——每轮只执行一次，事件循环仍能正常轮转：

```js
function loop() {
  setImmediate(loop); // 安全：不阻塞其他阶段
}
loop();
setTimeout(() => console.log('这行会正常输出'), 0);
```

> 官方建议：**优先用 `setImmediate`**。`process.nextTick` 只在两类场景有必要：① 需要在函数返回给调用方前抛出错误或完成初始化；② 保证 API 的异步一致性（避免「有时同步、有时异步」的 Zalgo 问题）。

### nextTick 的正当用途：消除 Zalgo

```js
// 差：有缓存时同步回调，无缓存时异步回调，调用方难以预期执行顺序
function getData(key, cb) {
  if (cache[key]) return cb(null, cache[key]);   // 同步
  fetchFromDB(key, cb);                          // 异步
}

// 好：保证任何路径都异步回调
function getData(key, cb) {
  if (cache[key]) {
    return process.nextTick(() => cb(null, cache[key]));
  }
  fetchFromDB(key, cb);
}
```

## 3. async / await 在事件循环中的位置

`await` 本质是「Promise.then + 暂停函数执行」的语法糖：`await` 右侧表达式**同步求值**，右侧之后的所有代码相当于放进 `.then()` 回调，也就是一个微任务。

### 3.1 经典题

```js
async function async1() {
  console.log('async1 start');
  await async2();
  console.log('async1 end');
}
async function async2() {
  console.log('async2');
}

console.log('script start');

setTimeout(() => console.log('setTimeout'), 0);

async1();

new Promise((resolve) => {
  console.log('promise1');
  resolve();
}).then(() => console.log('promise2'));

console.log('script end');
```

输出：

```
script start
async1 start
async2
promise1
script end
async1 end
promise2
setTimeout
```

关键：`await async2()` 中，`async2()` 是**同步调用**的（所以 `async2` 先于 `promise1` 输出），而 `console.log('async1 end')` 被挂成微任务，排在 `promise2` 之前入队。

### 3.2 await 的微任务开销（V8 优化前后）

```js
const p = Promise.resolve();

(async () => {
  await p;
  console.log('after:await');
})();

p.then(() => console.log('tick:a'))
 .then(() => console.log('tick:b'));
```

| 环境 | 输出顺序 | 原因 |
|------|----------|------|
| Node 12+（V8 7.2 起） | `after:await` → `tick:a` → `tick:b` | `await` 一个原生 Promise 只需 **1 个微任务 tick** |
| Node 10 及更早 | `tick:a` → `tick:b` → `after:await` | 旧规范中 `await` 要走 `promiseResolve` + 两次额外 then，共 **3 个 tick** |

> 现在线上跑的都是 Node 18+，按 1 tick 记即可。但面试官若拿这题考「你知不知道历史变更」，能说出 V8 的 `await` 优化（[v8.dev/blog/fast-async](https://v8.dev/blog/fast-async)）会是加分项。

注意：只有 `await` **原生 Promise** 才是 1 tick。`await` 一个 thenable 对象仍需额外的 tick 去调用它的 `then` 方法：

```js
(async () => {
  await { then(cb) { cb(); } };   // thenable，比原生 Promise 多消耗微任务 tick
  console.log('thenable done');
})();
```

## 4. 定时器与微任务的交错（Node 11 分水岭）

```js
setTimeout(() => {
  console.log('timer1');
  Promise.resolve().then(() => console.log('promise1'));
}, 0);

setTimeout(() => {
  console.log('timer2');
  Promise.resolve().then(() => console.log('promise2'));
}, 0);
```

| 版本 | 输出 | 行为 |
|------|------|------|
| **Node 11+**（含所有现行版本） | `timer1` `promise1` `timer2` `promise2` | 每执行**一个**定时器回调就清空一次微任务，与浏览器一致 |
| Node 10 及更早 | `timer1` `timer2` `promise1` `promise2` | 清空**整个** timers 队列后才处理微任务 |

Node 11 的这个改动让 Node 与浏览器的行为对齐，是很多老八股文过时的地方。

## 5. 综合推演题

### 题 1：nextTick + Promise + setTimeout

```js
console.log('1');

setTimeout(() => {
  console.log('2');
  process.nextTick(() => console.log('3'));
  Promise.resolve().then(() => console.log('4'));
}, 0);

process.nextTick(() => {
  console.log('5');
  setTimeout(() => console.log('6'), 0);
});

Promise.resolve().then(() => console.log('7'));

console.log('8');
```

输出：

```
1
8
5
7
2
3
4
6
```

推演：

1. 同步执行 → `1`、`8`
2. 同步栈清空，先清 nextTick 队列 → `5`（同时注册了定时器 6）
3. 再清微任务队列 → `7`
4. 进入 timers 阶段，执行定时器 2 的回调 → `2`
5. 该回调执行完，立刻清 nextTick → `3`，再清微任务 → `4`
6. timers 阶段继续处理已到期的定时器 6 → `6`

> 第 6 步有个前提：定时器 6 注册时也是 `0ms`（实际 1ms），到达 timers 阶段时通常已到期，因此在同一轮被执行。若机器极快导致它尚未到期，会推迟到下一轮——这属于定时器精度的固有不确定性。

### 题 2：I/O 回调中的完整顺序

```js
const fs = require('fs');

fs.readFile(__filename, () => {
  console.log('read file done');

  setTimeout(() => console.log('timeout in io'), 0);
  setImmediate(() => {
    console.log('immediate in io');
    process.nextTick(() => console.log('nextTick in immediate'));
  });
  process.nextTick(() => console.log('nextTick in io'));
  Promise.resolve().then(() => console.log('promise in io'));
});
```

输出：

```
read file done
nextTick in io
promise in io
immediate in io
nextTick in immediate
timeout in io
```

推演：

1. I/O 回调在 **poll 阶段**执行 → `read file done`
2. 回调结束，清 nextTick → `nextTick in io`，清微任务 → `promise in io`
3. poll 之后是 **check 阶段** → `immediate in io`
4. 该回调结束，清 nextTick → `nextTick in immediate`
5. 本轮走完，下一轮 **timers 阶段** → `timeout in io`

### 题 3：async 函数中的 nextTick

```js
async function main() {
  console.log('main start');
  process.nextTick(() => console.log('nextTick in main'));
  await null;                 // await 非 Promise 值，同样产生一个微任务
  console.log('after await');
}

main();
Promise.resolve().then(() => console.log('promise'));
console.log('sync end');
```

输出：

```
main start
sync end
nextTick in main
after await
promise
```

要点：`await null` 中的 `null` 会被 `Promise.resolve` 包装，`after await` 作为微任务入队，且**早于**后面注册的 `promise`；但整个微任务队列仍排在 nextTick 队列之后。

## 6. queueMicrotask 与 Promise.then 的区别

```js
queueMicrotask(() => console.log('microtask'));
Promise.resolve().then(() => console.log('promise'));
// 输出：microtask, promise（谁先注册谁先执行，同一队列）
```

两者进的是**同一个微任务队列**，差别在语义与错误处理：

| 对比 | `queueMicrotask` | `Promise.resolve().then` |
|------|------------------|--------------------------|
| 意图 | 「我只想排一个微任务」 | 「我在处理一个异步结果」 |
| 开销 | 无需创建 Promise 对象 | 至少创建 1 个 Promise |
| 抛错 | 触发 `uncaughtException` | 变成 rejected Promise，触发 `unhandledRejection` |

错误处理差异对稳定性影响很大，见 [错误处理与进程稳定性](error-handling.md)。

## 7. 高频追问速答

**Q：微任务队列会在什么时候被清空？**
每个宏任务回调执行完毕后，以及事件循环阶段切换时。Node 11 起与浏览器一致：**一个宏任务对应一次微任务清空**。

**Q：微任务里无限产生微任务会怎样？**
和递归 nextTick 一样会饿死事件循环——微任务队列不清空就不会推进到下一个阶段，进程表现为「假死」，但 CPU 满载。

**Q：`process.nextTick` 为什么优先级最高？**
它不在 libuv 的阶段队列里，而是 Node 在 C++ 层每次从 JS 栈返回时主动去清空的队列。设计目的是给 Node 内部（以及用户）一个「在当前操作真正结束前插一脚」的机会。

**Q：`setImmediate` 和 `nextTick` 的名字是不是反了？**
是的，官方文档明确写了这一点，出于向后兼容没有改。理解上直接换名字记：`nextTick` ≈ `immediate`，`setImmediate` ≈ `nextTick`。

**Q：怎么快速判断一道输出题？**
按这个顺序扫：① 同步代码 → ② nextTick 队列 → ③ 微任务队列 → ④ timers → ⑤ poll（I/O 回调）→ ⑥ check（setImmediate）→ ⑦ close，并且在②③之外的每个宏任务后都插一次「②③」。

## 相关文档

| 文档 | 关系 |
|------|------|
| [事件循环六阶段与 libuv](event-loop.md) | 宏任务队列的阶段划分 |
| [回调模型](callback.md) | nextTick 消除 Zalgo 的正当用途 |
| [Promise 原理与手写](promise.md) | 微任务是如何被调度的 |
| [async/await 与并发控制](async-await.md) | await 的语法糖展开 |
| [错误处理与进程稳定性](error-handling.md) | 微任务中抛错的兜底处理 |

## 参考资料

- [Node.js 官方文档 - 事件循环、定时器与 process.nextTick](https://nodejs.org/en/learn/asynchronous-work/event-loop-timers-and-nexttick)
- [V8 Blog - Faster async functions and promises](https://v8.dev/blog/fast-async)
- [Node.js v11 中 timers 与 microtask 行为变更](https://github.com/nodejs/node/pull/22842)
