# worker_threads：CPU 密集任务与线程池

> Node 从 v10.5 引入、v12 起稳定的多线程能力。面试里常和 [多进程](process-cluster.md) 一起考：**什么时候用线程、什么时候用进程**。

## 1. 解决什么问题

Node 的短板是 CPU 密集任务：一段跑 2 秒的同步计算，会让**所有**并发请求都等 2 秒（[为什么](event-loop.md#6-阻塞事件循环什么操作要避免)）。

`worker_threads` 让这类计算跑在独立线程上：每个 worker 有**自己的 V8 Isolate、自己的事件循环、自己的堆内存**，但与主线程处于**同一个进程**内，可以共享 `ArrayBuffer` 内存。

## 2. worker_threads vs child_process

| 维度 | worker_threads | child_process |
|------|----------------|---------------|
| 隔离级别 | 同进程，不同线程 | 独立进程 |
| 创建开销 | 较小（几 ms ~ 几十 ms） | 较大（几十 ms ~ 上百 ms） |
| 内存开销 | 每个 worker 一份 V8 Isolate，约几 MB 起 | 完整 Node 进程，几十 MB |
| 通信 | 结构化克隆 + **可转移对象** + **共享内存** | JSON 序列化 IPC |
| 崩溃影响 | 可能拖垮整个进程（OOM 时） | 互不影响 |
| 适用 | CPU 密集计算，需要频繁/大数据量通信 | 执行外部程序，需要强隔离 |

一句话选型：**算数据用线程，跑程序用进程**。

## 3. 基本用法

```js
// main.js
const { Worker } = require('node:worker_threads');

function runTask(data) {
  return new Promise((resolve, reject) => {
    const worker = new Worker('./task.js', { workerData: data });

    worker.on('message', resolve);
    worker.on('error', reject);
    worker.on('exit', (code) => {
      if (code !== 0) reject(new Error(`Worker 异常退出，code=${code}`));
    });
  });
}

const result = await runTask({ n: 40 });
```

```js
// task.js
const { parentPort, workerData } = require('node:worker_threads');

function fib(n) {
  return n < 2 ? n : fib(n - 1) + fib(n - 2);
}

parentPort.postMessage(fib(workerData.n));   // 计算完把结果发回主线程
```

也可以把代码内联，避免额外文件（适合小任务和动态生成的代码）：

```js
const worker = new Worker(
  `
  const { parentPort, workerData } = require('node:worker_threads');
  parentPort.postMessage(workerData.a + workerData.b);
  `,
  { eval: true, workerData: { a: 1, b: 2 } }
);
```

主要 API：

| API | 作用 |
|-----|------|
| `isMainThread` | 判断当前是否主线程 |
| `workerData` | 创建时传入的初始数据（结构化克隆，只读快照） |
| `parentPort` | worker 中与主线程通信的端口 |
| `MessageChannel` / `MessagePort` | 建立任意两方之间的通信通道 |
| `worker.terminate()` | 强制终止，返回 Promise |
| `resourceLimits` | 限制 worker 的堆大小等资源 |
| `receiveMessageOnPort` | 同步接收消息（配合 Atomics 做同步调用） |

## 4. 通信机制的三个层次

### 4.1 结构化克隆（默认）

`postMessage` 的数据走**结构化克隆算法**，比 JSON 强：支持 `Map`、`Set`、`Date`、`RegExp`、`BigInt`、循环引用、`ArrayBuffer`。但仍不支持函数、类实例的原型链、DOM 对象。

代价是**拷贝**：传 100MB 数据就要复制 100MB，大数据下这个开销可能超过计算本身。

### 4.2 转移所有权（transferList）

对 `ArrayBuffer` 等可转移对象，可以**移交所有权**而不是拷贝，接近零成本：

```js
const buf = new ArrayBuffer(100 * 1024 * 1024);

// 第二个参数列出要转移的对象
worker.postMessage({ buf }, [buf]);

console.log(buf.byteLength);   // 0 —— 所有权已转移，发送方不能再用
```

### 4.3 共享内存（SharedArrayBuffer + Atomics）

真正的共享，双方看到同一块内存，不存在拷贝和所有权转移：

```js
// 主线程
const shared = new SharedArrayBuffer(4 * 1000);
const arr = new Int32Array(shared);

const worker = new Worker('./sum.js', { workerData: { shared } });
```

```js
// sum.js
const { workerData, parentPort } = require('node:worker_threads');
const arr = new Int32Array(workerData.shared);

// 多线程并发写同一块内存时，必须用 Atomics 保证原子性
Atomics.add(arr, 0, 1);
Atomics.store(arr, 1, 42);
const v = Atomics.load(arr, 1);

// Atomics.wait / notify 可以实现线程间阻塞等待（注意：主线程上 wait 会卡死事件循环）
parentPort.postMessage('done');
```

> `SharedArrayBuffer` 只能存放二进制数据（数字），传结构化对象仍需序列化。共享内存意味着要自己处理竞态，`Atomics` 是唯一安全的读写方式。

## 5. 线程池实现

频繁 `new Worker` 的创建开销会吃掉多线程收益，生产中必须池化。

```js
const { Worker } = require('node:worker_threads');
const { AsyncResource } = require('node:async_hooks');
const { EventEmitter } = require('node:events');
const path = require('node:path');

const kTaskInfo = Symbol('kTaskInfo');
const kWorkerFreedEvent = Symbol('kWorkerFreedEvent');

// AsyncResource 让异步调用栈能贯穿线程边界，便于 AsyncLocalStorage 与调试
class WorkerPoolTaskInfo extends AsyncResource {
  constructor(callback) {
    super('WorkerPoolTaskInfo');
    this.callback = callback;
  }

  done(err, result) {
    this.runInAsyncScope(this.callback, null, err, result);
    this.emitDestroy();
  }
}

/**
 * 固定大小的 Worker 线程池
 *
 * 主要流程：
 * 1. 构造时预创建 numThreads 个 worker，全部标记为空闲
 * 2. runTask 提交任务：有空闲 worker 就立即派发，否则进队列等待
 * 3. worker 返回结果后归还到空闲列表，并触发事件唤醒排队任务
 * 4. worker 出错时销毁并补建一个新的，保持池容量恒定
 */
class WorkerPool extends EventEmitter {
  constructor(workerPath, numThreads) {
    super();
    this.workerPath = workerPath;
    this.numThreads = numThreads;
    this.workers = [];
    this.freeWorkers = [];
    this.tasks = [];

    // 1. 预创建
    for (let i = 0; i < numThreads; i++) this.addNewWorker();

    // 3. 有 worker 空闲下来时，取出排队任务继续执行
    this.on(kWorkerFreedEvent, () => {
      if (this.tasks.length > 0) {
        const { task, callback } = this.tasks.shift();
        this.runTask(task, callback);
      }
    });
  }

  addNewWorker() {
    const worker = new Worker(this.workerPath);

    worker.on('message', (result) => {
      worker[kTaskInfo].done(null, result);
      worker[kTaskInfo] = null;
      this.freeWorkers.push(worker);
      this.emit(kWorkerFreedEvent);
    });

    // 4. 异常 worker 不复用，销毁后补建
    worker.on('error', (err) => {
      if (worker[kTaskInfo]) worker[kTaskInfo].done(err, null);
      else this.emit('error', err);

      this.workers.splice(this.workers.indexOf(worker), 1);
      this.addNewWorker();
    });

    this.workers.push(worker);
    this.freeWorkers.push(worker);
    this.emit(kWorkerFreedEvent);
  }

  // 2. 提交任务
  runTask(task, callback) {
    if (this.freeWorkers.length === 0) {
      this.tasks.push({ task, callback });     // 无空闲线程，排队
      return;
    }

    const worker = this.freeWorkers.pop();
    worker[kTaskInfo] = new WorkerPoolTaskInfo(callback);
    worker.postMessage(task);
  }

  close() {
    for (const worker of this.workers) worker.terminate();
  }
}

module.exports = WorkerPool;
```

调用链：`new WorkerPool(path, 4)` → `addNewWorker` 预热 → `runTask` 派发或入队 → worker `message` 回调 → `WorkerPoolTaskInfo.done` 回调业务方 → 触发 `kWorkerFreedEvent` 继续消费队列。

使用：

```js
const pool = new WorkerPool(path.resolve(__dirname, 'task.js'), os.availableParallelism());

const runAsync = (task) =>
  new Promise((resolve, reject) => {
    pool.runTask(task, (err, result) => (err ? reject(err) : resolve(result)));
  });

app.post('/render', async (ctx) => {
  ctx.body = await runAsync({ template: ctx.request.body });
});
```

> 生产环境可以直接用成熟库：[piscina](https://github.com/piscinajs/piscina)（同一批作者，支持任务超时、取消、abort signal）。

## 6. 什么时候不该用 worker_threads

| 场景 | 原因 |
|------|------|
| I/O 密集任务 | 异步 I/O 本来就不占用主线程，开线程只会增加通信开销 |
| 任务非常小 | 通信和调度成本超过计算本身，得不偿失 |
| 需要传输超大对象且无法转移 | 结构化克隆的拷贝开销可能压过收益 |
| 需要强隔离（执行不可信代码） | 应该用独立进程甚至独立容器 |

一个判断标准：**单次任务的纯计算时间 > 10ms 且有稳定并发量**，才值得引入线程池。

## 7. 注意事项

1. **每个 worker 有独立的堆**：`--max-old-space-size` 对每个 worker 单独生效，可用 `resourceLimits` 精细限制

```js
new Worker('./task.js', {
  resourceLimits: { maxOldGenerationSizeMb: 256, maxYoungGenerationSizeMb: 32 },
});
```

2. **worker 里的 OOM 会终止整个进程**，不像子进程那样能独善其身
3. **worker 不共享模块缓存**：每个 worker 都要重新加载模块，启动重的框架时开销可观
4. **`process.exit()` 在 worker 中只会结束该线程**，不会结束进程
5. **stdout/stderr 默认转发到主线程**，可用 `stdout: true` 选项自行接管
6. **终止要给超时兜底**：`await worker.terminate()` 会中断执行中的 JS，但正在跑的原生代码无法被打断

## 8. 高频追问速答

**Q：有了 worker_threads，还需要 cluster 吗？**
需要。两者目标不同：cluster 解决**多核利用 + 进程级容灾**，worker 解决**单个请求中的 CPU 密集计算**。常见组合是 cluster（或容器副本）负责水平扩展，worker 池负责重计算。

**Q：worker_threads 是真正的多线程吗？**
是。它创建的是 OS 级线程，各自跑独立的 V8 Isolate 和事件循环。但**它们不共享 JS 对象**——只共享 `SharedArrayBuffer` 这种二进制内存，所以不会出现传统多线程语言中「多个线程改同一个对象」的数据竞争。

**Q：libuv 线程池和 worker_threads 是一回事吗？**
不是。libuv 线程池（默认 4 个）用于执行 `fs`、`dns.lookup`、`crypto`、`zlib` 等 C++ 层的阻塞操作，**不执行 JavaScript**；worker_threads 是能跑 JS 的独立线程。见 [事件循环](event-loop.md#5-libuv-线程池哪些异步走线程池)。

**Q：worker 里能用 `require` 吗？能连数据库吗？**
能，worker 是完整的 Node 运行环境。但每个 worker 都会建立自己的连接池，N 个 worker 就是 N 倍连接数，要相应调小单池大小。

**Q：怎么给 worker 任务加超时？**
在主线程用 `Promise.race` 加定时器，超时后 `worker.terminate()` 并从池中剔除、补建。注意 `terminate` 不保证能中断正在执行的原生扩展代码。

## 相关文档

| 文档 | 关系 |
|------|------|
| [多进程与 cluster](process-cluster.md) | 另一种利用多核的方式 |
| [事件循环六阶段](event-loop.md) | 为什么 CPU 密集会阻塞请求 |
| [V8 内存与 GC](memory-gc.md) | 每个 worker 的堆限制 |
| [Buffer 与二进制处理](buffer.md) | ArrayBuffer / TypedArray 基础 |
| [性能分析与线上排查](performance.md) | 判断瓶颈到底在不在 CPU |

## 参考资料

- [Node.js 官方文档 - Worker threads](https://nodejs.org/api/worker_threads.html)
- [Node.js 官方文档 - 线程池示例](https://nodejs.org/api/async_context.html#using-asyncresource-for-a-worker-thread-pool)
- [piscina - Node.js worker thread pool](https://github.com/piscinajs/piscina)
