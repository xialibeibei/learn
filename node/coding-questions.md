# Node.js 手写题合集

> 高频手写题按「必考 → 常考 → 加分」排列。已在其他文档展开的（[Promise](promise.md#3-手写符合-promisea-的实现)、[koa-compose](middleware.md#31-手写-koa-compose)、[并发限制 pLimit](async-await.md#32-限制并发数手写-plimit)、[Worker 线程池](worker-threads.md#5-线程池实现)）这里只留索引。

## 索引

| 题目 | 考点 | 位置 |
|------|------|------|
| 手写 Promise（A+） | 状态机、微任务、thenable | [promise.md](promise.md#3-手写符合-promisea-的实现) |
| 手写 `Promise.all/race/any/allSettled` | 组合逻辑 | [promise.md](promise.md#4-静态方法对比与实现) |
| 手写 `koa-compose` | 函数组合、洋葱模型 | [middleware.md](middleware.md#31-手写-koa-compose) |
| 手写并发限制 `pLimit` | 队列调度 | [async-await.md](async-await.md#32-限制并发数手写-plimit) |
| 手写指数退避重试 | 错误处理 | [async-await.md](async-await.md#34-带退避的重试) |
| 手写 Worker 线程池 | 多线程调度 | [worker-threads.md](worker-threads.md#5-线程池实现) |
| 手写 TCP 粘包解析 | Buffer 操作 | [buffer.md](buffer.md#7-tcp-粘包与拆包) |
| 手写 EventEmitter | 发布订阅 | 本文 §1，原理见 [事件驱动模型](event-driven.md) |
| 手写 LRU 缓存 | Map 有序性 | 本文 §2 |
| 手写 promisify | 回调转 Promise | 本文 §3，约定见 [回调模型](callback.md) |
| 手写深拷贝 | 递归、循环引用 | 本文 §4 |
| 防抖与节流 | 定时器 | 本文 §5 |
| 异步任务队列 / 调度器 | 控制流 | 本文 §6 |
| 大文件统计 | 流式处理 | 本文 §7 |

## 1. 手写 EventEmitter

Node 的核心基础设施，考察点是**同一事件多监听器**、**once 的自动移除**、**移除时不影响正在进行的遍历**。

```js
class EventEmitter {
  constructor() {
    this._events = new Map();     // eventName -> listener[]
    this._maxListeners = 10;
  }

  on(event, listener) {
    if (typeof listener !== 'function') throw new TypeError('listener 必须是函数');

    const listeners = this._events.get(event) || [];
    listeners.push(listener);
    this._events.set(event, listeners);

    // 与 Node 行为一致：超过阈值给出可能内存泄漏的警告
    if (listeners.length > this._maxListeners) {
      console.warn(`MaxListenersExceededWarning: ${listeners.length} 个 "${event}" 监听器`);
    }
    return this;
  }

  once(event, listener) {
    // 用包装函数实现：触发后先移除再执行
    const wrapper = (...args) => {
      this.off(event, wrapper);
      listener.apply(this, args);
    };
    wrapper.listener = listener;      // 保留原函数引用，便于 off(原函数) 时能匹配到
    return this.on(event, wrapper);
  }

  off(event, listener) {
    const listeners = this._events.get(event);
    if (!listeners) return this;

    const index = listeners.findIndex((l) => l === listener || l.listener === listener);
    if (index !== -1) listeners.splice(index, 1);
    if (listeners.length === 0) this._events.delete(event);
    return this;
  }

  emit(event, ...args) {
    const listeners = this._events.get(event);

    // 与 Node 一致：没有监听器的 'error' 事件直接抛出
    if (!listeners || listeners.length === 0) {
      if (event === 'error') throw args[0] instanceof Error ? args[0] : new Error('Unhandled error');
      return false;
    }

    // 复制一份再遍历：监听器内部可能 off 自己或新增监听器
    for (const listener of [...listeners]) {
      listener.apply(this, args);
    }
    return true;
  }

  listenerCount(event) {
    return this._events.get(event)?.length ?? 0;
  }

  removeAllListeners(event) {
    if (event === undefined) this._events.clear();
    else this._events.delete(event);
    return this;
  }
}
```

几个能加分的细节：

1. `emit` 时**复制监听器数组**，否则监听器里调 `off` 会导致遍历跳过元素
2. `once` 的包装函数上挂 `listener` 属性，使 `off(原函数)` 也能取消
3. 无监听器的 `error` 事件必须抛出（Node 的真实行为，见 [错误处理](error-handling.md#eventemitter-的-error-事件很特殊)）
4. **监听器是同步执行的**，`emit` 不会等待 async 监听器完成

## 2. 手写 LRU 缓存

利用 `Map` 保持插入顺序的特性，get/put 都是 O(1)。

```js
class LRUCache {
  /**
   * @param {number} capacity 最大条目数
   * @param {number} [ttl] 可选的过期时间（毫秒）
   */
  constructor(capacity, ttl) {
    if (capacity <= 0) throw new RangeError('capacity 必须大于 0');
    this.capacity = capacity;
    this.ttl = ttl;
    this.cache = new Map();
  }

  get(key) {
    if (!this.cache.has(key)) return undefined;

    const entry = this.cache.get(key);
    if (this.ttl && Date.now() > entry.expireAt) {
      this.cache.delete(key);
      return undefined;
    }

    // 命中后删除再插入，把它移到 Map 末尾（最近使用）
    this.cache.delete(key);
    this.cache.set(key, entry);
    return entry.value;
  }

  put(key, value) {
    if (this.cache.has(key)) this.cache.delete(key);
    else if (this.cache.size >= this.capacity) {
      // Map 迭代器的第一个元素就是最久未使用的
      this.cache.delete(this.cache.keys().next().value);
    }

    this.cache.set(key, {
      value,
      expireAt: this.ttl ? Date.now() + this.ttl : Infinity,
    });
  }
}
```

追问方向：

- **怎么做到线程/进程间共享？** 单进程内的 LRU 在 cluster 下每个 worker 一份，会有一致性问题，需要配合 Redis，见根目录 [多级缓存](../multi-level-cache.md)
- **过期的 key 什么时候清理？** 上面是惰性删除（访问时才判断）；条目多时还需要定期扫描，否则过期条目会一直占着容量
- **生产用什么？** `lru-cache` 包，支持按内存大小计量、`fetchMethod` 防击穿等

## 3. 手写 promisify

把 error-first 回调风格的函数转成返回 Promise 的函数。

```js
function promisify(original) {
  if (typeof original !== 'function') throw new TypeError('参数必须是函数');

  function fn(...args) {
    return new Promise((resolve, reject) => {
      // 追加一个 error-first 回调作为最后一个参数
      original.call(this, ...args, (err, ...values) => {
        if (err) return reject(err);
        resolve(values.length > 1 ? values : values[0]);
      });
    });
  }

  // 保留原函数的名字与原型，便于调试
  Object.setPrototypeOf(fn, Object.getPrototypeOf(original));
  Object.defineProperties(fn, Object.getOwnPropertyDescriptors(original));
  return fn;
}

const readFile = promisify(require('node:fs').readFile);
const content = await readFile('a.txt', 'utf8');
```

> Node 内置的 `util.promisify` 还支持 `util.promisify.custom` 符号：库作者可以指定自定义的 Promise 版实现（比如 `child_process.exec` 的 Promise 版返回 `{stdout, stderr}` 而不是单个值）。现在多数内置模块都直接提供了 `fs/promises`、`timers/promises` 这样的 Promise API，不需要再手动转换。

## 4. 手写深拷贝

```js
function deepClone(target, cache = new WeakMap()) {
  // 原始类型和函数直接返回
  if (target === null || typeof target !== 'object') return target;

  // 循环引用：已拷贝过的对象直接返回引用
  if (cache.has(target)) return cache.get(target);

  // 特殊对象单独处理
  if (target instanceof Date) return new Date(target);
  if (target instanceof RegExp) return new RegExp(target.source, target.flags);
  if (target instanceof Map) {
    const map = new Map();
    cache.set(target, map);
    target.forEach((v, k) => map.set(deepClone(k, cache), deepClone(v, cache)));
    return map;
  }
  if (target instanceof Set) {
    const set = new Set();
    cache.set(target, set);
    target.forEach((v) => set.add(deepClone(v, cache)));
    return set;
  }
  if (ArrayBuffer.isView(target)) return new target.constructor(target);

  // 普通对象/数组：保留原型链
  const clone = Array.isArray(target) ? [] : Object.create(Object.getPrototypeOf(target));
  cache.set(target, clone);

  // Reflect.ownKeys 能同时拿到 Symbol 键和不可枚举属性
  for (const key of Reflect.ownKeys(target)) {
    clone[key] = deepClone(target[key], cache);
  }
  return clone;
}
```

面试要点：

| 问题 | 回答 |
|------|------|
| 为什么用 `WeakMap` 而不是 `Map`？ | 弱引用，拷贝结束后不阻碍 GC 回收源对象 |
| `JSON.parse(JSON.stringify(x))` 有什么问题？ | 丢失 `undefined`、函数、`Symbol`；`Date` 变字符串；`Map`/`Set` 变空对象；循环引用直接抛错；大对象性能差 |
| 有内置方案吗？ | `structuredClone()`（Node 17+），支持循环引用与多数内置类型，但**不能拷贝函数**，遇到会抛 `DataCloneError` |
| 递归太深会怎样？ | 栈溢出，超深结构要改成显式栈的迭代实现 |

## 5. 防抖与节流

```js
/**
 * 防抖：连续触发只在停止 wait 毫秒后执行一次
 * @param {Function} fn
 * @param {number} wait
 * @param {boolean} immediate 是否在第一次触发时立即执行
 */
function debounce(fn, wait, immediate = false) {
  let timer = null;

  function debounced(...args) {
    const callNow = immediate && timer === null;
    if (timer) clearTimeout(timer);

    timer = setTimeout(() => {
      timer = null;
      if (!immediate) fn.apply(this, args);
    }, wait);

    if (callNow) fn.apply(this, args);
  }

  debounced.cancel = () => {
    clearTimeout(timer);
    timer = null;
  };
  return debounced;
}

/**
 * 节流：无论触发多频繁，每 wait 毫秒最多执行一次（时间戳 + 定时器双实现，保证末次也会执行）
 */
function throttle(fn, wait) {
  let lastTime = 0;
  let timer = null;

  return function (...args) {
    const now = Date.now();
    const remaining = wait - (now - lastTime);

    if (remaining <= 0) {
      if (timer) { clearTimeout(timer); timer = null; }
      lastTime = now;
      fn.apply(this, args);
    } else if (!timer) {
      // 保证最后一次触发也能执行
      timer = setTimeout(() => {
        lastTime = Date.now();
        timer = null;
        fn.apply(this, args);
      }, remaining);
    }
  };
}
```

Node 场景下的用途：文件监听（`fs.watch` 会重复触发）、批量日志上报、配置热更新、指标聚合上报。

## 6. 异步任务队列与调度器

```js
/**
 * 串行任务队列：保证任务按提交顺序依次执行，且互不重叠
 *
 * 适用场景：同一资源的顺序写入（如按顺序追加日志、串行化对同一订单的操作）
 */
class SerialQueue {
  constructor() {
    this.chain = Promise.resolve();
  }

  add(task) {
    // 把新任务接到链尾，返回它自己的结果 Promise
    const result = this.chain.then(() => task());
    // 链本身要吞掉错误，否则一个任务失败会阻断后续所有任务
    this.chain = result.catch(() => {});
    return result;
  }
}
```

「红绿灯」类题目（按固定顺序循环执行）：

```js
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));

async function trafficLight() {
  while (true) {
    console.log('红'); await sleep(3000);
    console.log('绿'); await sleep(2000);
    console.log('黄'); await sleep(1000);
  }
}
```

用 async 循环比回调递归清晰得多，这也是这题真正想考的点。

## 7. 流式统计大文件

```js
const fs = require('node:fs');
const readline = require('node:readline');

/**
 * 统计大日志文件中各状态码的出现次数
 *
 * 主要流程：
 * 1. 用可读流打开文件，避免一次性载入内存
 * 2. readline 逐行切分，自动处理 chunk 边界
 * 3. 逐行解析累加，内存占用与文件大小无关
 */
async function countStatus(file) {
  const rl = readline.createInterface({
    input: fs.createReadStream(file),
    crlfDelay: Infinity,
  });

  const stats = new Map();
  for await (const line of rl) {
    const status = line.match(/"\s(\d{3})\s/)?.[1];
    if (status) stats.set(status, (stats.get(status) ?? 0) + 1);
  }
  return stats;
}
```

追问「文件有 100GB 怎么办」：单机流式处理时间过长，就该考虑分片并行（按字节范围切分，每个 worker 处理一段，注意处理切分点的半行）+ 结果归并，或者直接上大数据方案。相关背景见 [Stream 与背压](stream.md)。

## 8. JS 基础手写题速查

这些不是 Node 特有，但常作为开胃题：

```js
// new
function myNew(Ctor, ...args) {
  const obj = Object.create(Ctor.prototype);
  const ret = Ctor.apply(obj, args);
  // 构造函数返回对象时以该对象为准
  return ret !== null && (typeof ret === 'object' || typeof ret === 'function') ? ret : obj;
}

// instanceof
function myInstanceof(left, right) {
  if (left === null || typeof left !== 'object') return false;
  let proto = Object.getPrototypeOf(left);
  while (proto !== null) {
    if (proto === right.prototype) return true;
    proto = Object.getPrototypeOf(proto);
  }
  return false;
}

// bind
Function.prototype.myBind = function (context, ...boundArgs) {
  const self = this;
  function bound(...args) {
    // 作为构造函数调用时，this 应指向新实例而非 context
    return self.apply(this instanceof bound ? this : context, [...boundArgs, ...args]);
  }
  bound.prototype = Object.create(self.prototype || null);
  return bound;
};

// 柯里化
function curry(fn) {
  return function curried(...args) {
    return args.length >= fn.length
      ? fn.apply(this, args)
      : (...rest) => curried.apply(this, [...args, ...rest]);
  };
}
```

## 相关文档

| 文档 | 关系 |
|------|------|
| [Promise 原理与手写](promise.md) | Promise 相关手写题 |
| [async/await 与并发控制](async-await.md) | 并发限制、重试 |
| [中间件与洋葱模型](middleware.md) | compose 实现 |
| [Buffer 与二进制处理](buffer.md) | 粘包解析 |
| [Stream 流与背压](stream.md) | 自定义流实现 |

## 参考资料

- [Node.js 官方文档 - Events](https://nodejs.org/api/events.html)
- [Node.js 官方文档 - util.promisify](https://nodejs.org/api/util.html#utilpromisifyoriginal)
- [MDN - structuredClone](https://developer.mozilla.org/zh-CN/docs/Web/API/Window/structuredClone)
