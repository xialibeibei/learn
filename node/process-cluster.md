# 多进程：child_process、cluster 与优雅重启

> Node 的 JS 执行是单线程的，要吃满多核只有两条路：多进程（本文）和多线程（[worker_threads](worker-threads.md)）。这篇讲进程模型、cluster 的负载均衡原理，以及线上最常被追问的**零停机重启**。

## 1. 为什么需要多进程

| 原因 | 说明 |
|------|------|
| **利用多核** | 单个 Node 进程的 JS 只跑在一个核上，8 核机器只用 1/8 |
| **提高可用性** | 单进程崩溃 = 服务全挂；多进程下主进程可以拉起新 worker |
| **突破内存上限** | 64 位系统上 V8 老生代默认约 4GB（可调），多进程能横向扩展 |
| **隔离风险** | 某个 worker 内存泄漏时可以单独重启它 |

## 2. child_process 的四种创建方式

```js
const { spawn, exec, execFile, fork } = require('node:child_process');
```

| API | 底层 | 是否走 shell | 输出方式 | 典型场景 |
|-----|------|--------------|----------|----------|
| `spawn` | `posix_spawn` | 否 | **流式**（stdout 是 Readable） | 长时间运行、输出量大的命令，如 `ffmpeg` |
| `exec` | 起一个 shell 执行 | ✅ 是 | 缓冲后一次性回调（默认上限 1MB） | 简单命令，需要 shell 特性（管道、通配符） |
| `execFile` | 直接执行可执行文件 | 否 | 同 `exec` | 执行固定程序，比 `exec` 安全 |
| `fork` | `spawn` 的特例 | 否 | 流式 + **内置 IPC 通道** | 跑另一个 Node 脚本，需要父子通信 |

```js
// spawn：流式处理，内存友好
const ls = spawn('ls', ['-lh', '/usr']);
ls.stdout.on('data', (chunk) => console.log(chunk.toString()));
ls.on('close', (code) => console.log('退出码', code));

// exec：结果一次性返回，超过 maxBuffer 会报 ERR_CHILD_PROCESS_STDIO_MAXBUFFER
exec('cat /var/log/app.log | grep ERROR', { maxBuffer: 10 * 1024 * 1024 }, (err, stdout) => {
  if (err) return console.error(err);
  console.log(stdout);
});

// fork：父子进程通过 message 事件通信
const child = fork('./worker.js');
child.send({ cmd: 'start', payload: 1 });
child.on('message', (msg) => console.log('来自子进程：', msg));
```

### 安全提醒：不要把用户输入拼进 exec

```js
// ❌ 命令注入：filename = "a.txt; rm -rf /"
exec(`cat ${filename}`);

// ✅ 参数以数组传入，不经过 shell 解析
execFile('cat', [filename]);
```

详见 [Node.js 安全](security.md)。

### IPC 通信原理

`fork` 出来的子进程与父进程之间有一条 IPC 通道（Unix 上是 Unix domain socket，Windows 上是命名管道）。传输的数据会被 **JSON 序列化**，因此：

1. 不能传函数、`undefined`、循环引用（`Date` 会变成字符串）
2. 大对象序列化开销明显，高频通信要考虑改用 [worker_threads](worker-threads.md) 的共享内存
3. 除了普通消息，还能**传递句柄**（socket、server），这正是 cluster 的基础

```js
// 父进程把一个已建立的连接交给子进程处理
const server = net.createServer();
server.on('connection', (socket) => {
  child.send('socket', socket);      // 第二个参数是句柄
});

// 子进程
process.on('message', (msg, socket) => {
  if (msg === 'socket' && socket) socket.end('handled by child\n');
});
```

## 3. cluster 模块

### 3.1 基本用法

```js
const cluster = require('node:cluster');
const os = require('node:os');
const http = require('node:http');

if (cluster.isPrimary) {
  const cpus = os.availableParallelism();   // Node 18.14+，比 os.cpus().length 更准确（考虑容器 CPU 限制）
  console.log(`主进程 ${process.pid} 启动，fork ${cpus} 个 worker`);

  for (let i = 0; i < cpus; i++) cluster.fork();

  // worker 意外退出时自动补一个，避免容量衰减
  cluster.on('exit', (worker, code, signal) => {
    console.warn(`worker ${worker.process.pid} 退出（code=${code} signal=${signal}），重启中`);
    cluster.fork();
  });
} else {
  http.createServer((req, res) => {
    res.end(`handled by ${process.pid}\n`);
  }).listen(3000);

  console.log(`worker ${process.pid} 已启动`);
}
```

关键点：**多个 worker 都 `listen(3000)` 却不报 `EADDRINUSE`**，这是 cluster 做的手脚——worker 中的 `listen` 被劫持，实际是向主进程申请句柄。

> `cluster.isMaster` 在 Node 16 起已废弃，用 `cluster.isPrimary`。

### 3.2 两种负载均衡策略

```js
cluster.schedulingPolicy = cluster.SCHED_RR;    // 或 SCHED_NONE
// 也可用环境变量：NODE_CLUSTER_SCHED_POLICY=rr / none
```

| 策略 | 默认平台 | 工作方式 | 优缺点 |
|------|----------|----------|--------|
| **SCHED_RR**（轮询） | Linux / macOS 等非 Windows | 主进程 accept 连接，再通过 IPC 把 socket 句柄轮流分给 worker | 分配均匀；主进程成为中转点，有额外开销 |
| **SCHED_NONE** | Windows | 主进程创建监听 socket，把 fd 直接共享给所有 worker，各自 accept，由内核决定 | 无中转开销；**分配不均**，忙的 worker 可能拿到更多连接（惊群 / 内核偏好） |

Node 早期默认 SCHED_NONE，因为负载严重倾斜（少数 worker 吃掉 70% 请求）才在 v0.12 改为 RR。

### 3.3 SO_REUSEPORT：绕开 cluster 的新选择

Node **v22.12.0 / v23.1.0** 起，`net.Server.listen()` 支持 `reusePort` 选项，把负载均衡完全交给内核：

```js
// 每个进程独立创建 server，内核负责把连接分发给它们
server.listen({ port: 3000, reusePort: true });
```

| 对比 | cluster（SCHED_RR） | reusePort |
|------|---------------------|-----------|
| 分发者 | 主进程（用户态） | 内核 |
| 进程关系 | 必须有父子关系 | **完全独立的进程**，可以分别启停 |
| 额外开销 | 句柄经 IPC 传递 | 无 |
| 平台 | 全平台 | 仅 Linux 3.9+、FreeBSD 12+、Solaris 11.4、AIX 7.2.5+ 等；不支持的平台会**报错** |

进程完全独立这一点很有价值：配合容器编排时，可以不用 cluster，直接跑 N 个独立进程/容器。

### 3.4 cluster 的局限

| 局限 | 说明与对策 |
|------|------------|
| 内存不共享 | 每个 worker 是独立的 V8 堆，本地缓存要各存一份；共享状态放 Redis |
| 定时任务会跑 N 次 | 定时任务放主进程，或用分布式锁抢占执行权 |
| WebSocket 会话粘连 | 连接落在哪个 worker 不可控，跨 worker 推送要走 Redis 订阅，见根目录 [WebSocket 长连接网关的扩缩容](../websocket-scaling.md) |
| 内存占用是 N 倍 | 每个 worker 都有一份完整的 V8 + 模块代码，小机器上要控制 worker 数 |
| 主进程挂了全完 | 主进程要保持轻量，不要在里面做业务逻辑 |

## 4. 零停机重启（面试高频）

直接 `kill` 再启动会丢掉正在处理的请求。正确的滚动重启：**逐个替换 worker，新 worker `listening` 后再让老 worker 优雅退出**。

```js
// 主进程：收到 SIGHUP 时滚动重启所有 worker
process.on('SIGHUP', async () => {
  const workers = Object.values(cluster.workers);

  for (const worker of workers) {
    // 1. 先起新的，等它真正开始监听
    const newWorker = cluster.fork();
    await new Promise((resolve) => newWorker.once('listening', resolve));

    // 2. 通知老 worker 停止接受新连接
    worker.send('shutdown');
    worker.disconnect();

    // 3. 兜底：超时未退出就强杀，避免卡死在长连接上
    const timer = setTimeout(() => worker.kill('SIGKILL'), 30_000);
    worker.once('exit', () => clearTimeout(timer));
  }
});
```

```js
// worker：优雅关闭
let server;

process.on('message', (msg) => {
  if (msg !== 'shutdown') return;

  // 关闭监听，不再接受新连接；已建立的连接处理完后触发回调
  server.close(() => process.exit(0));

  // 主动断开 keep-alive 空闲连接，否则 close 会一直等
  server.closeIdleConnections?.();   // Node 18.2+
});
```

配套的健康检查配合方式：

1. 收到关闭信号后，先让 `/health` 返回非 200，等负载均衡器把自己摘掉（通常需要 3~15 秒）
2. 再 `server.close()` 停止接受新连接
3. 等待存量请求处理完 / 超时
4. 关闭数据库连接池等资源，最后退出

细节见 [错误处理与进程稳定性](error-handling.md)。

## 5. 进程管理方案选型

| 方案 | 适用场景 | 说明 |
|------|----------|------|
| **原生 cluster** | 想完全掌控、依赖少 | 需要自己实现重启、监控、日志切分 |
| **PM2** | 传统虚拟机 / 物理机部署 | 内置 cluster 模式、日志管理、`pm2 reload` 零停机、监控面板 |
| **Docker + 编排** | 容器化部署（主流） | 一个容器跑**一个** Node 进程，副本数交给 K8s；进程崩溃由容器重启策略兜底 |

容器环境下的关键结论：**不要在容器里再套 cluster**。理由是编排系统已经在做多副本调度，套一层 cluster 会让资源限额、健康检查、优雅停机都变复杂。若单容器分配了多核，可用 `reusePort` 起多个独立进程，或干脆调小容器规格、增加副本数。

容器里还要注意 CPU 数的识别：

```js
// ❌ 在容器中会读到宿主机的核数（比如 64），fork 出远超配额的 worker
os.cpus().length;

// ✅ Node 18.14+ 会考虑 cgroup 限制与 CPU 亲和性
os.availableParallelism();
```

## 6. 进程信号与僵尸进程

| 信号 | 含义 | Node 中的处理 |
|------|------|---------------|
| `SIGTERM` | 请求终止（`kill` 默认、K8s 停止容器） | **应该监听并优雅退出** |
| `SIGINT` | Ctrl+C | 同上 |
| `SIGKILL` | 强杀 | **无法捕获**，进程立即消失 |
| `SIGHUP` | 终端断开，常被约定为「重载配置」 | 可自定义 |

```js
for (const sig of ['SIGTERM', 'SIGINT']) {
  process.once(sig, () => gracefulShutdown(sig));
}
```

**PID 1 问题**：容器里 Node 常常是 PID 1，而 PID 1 不会自动回收子进程，也不享有默认信号处理。表现为 `Ctrl+C` 杀不掉容器、僵尸进程堆积。解决方式是加一个 init：

```dockerfile
# 方式一：docker run --init
# 方式二：镜像内使用 tini
ENTRYPOINT ["/sbin/tini", "--", "node", "server.js"]
```

另外，Dockerfile 里用 `CMD node server.js`（shell 形式）会让 Node 变成 shell 的子进程而收不到信号，应该用 exec 形式 `CMD ["node", "server.js"]`。

## 7. 高频追问速答

**Q：cluster 是怎么做到多个进程监听同一端口的？**
worker 里的 `listen` 并不会真的 bind 端口。它通过 IPC 向主进程发起请求，主进程负责真正的 bind/listen；之后按调度策略，要么把 accept 到的连接句柄发给 worker（SCHED_RR），要么把监听 fd 共享给 worker 各自 accept（SCHED_NONE）。

**Q：worker 数量设置多少合适？**
CPU 密集型贴近核数；I/O 密集型可以略多于核数，但收益有限。真实做法是压测出拐点，而不是套公式。容器里以 `availableParallelism()` 为准，并给主进程留余量。

**Q：`fork` 和 `spawn` 的关系？**
`fork` 是 `spawn` 的语法糖：固定用当前的 Node 可执行文件、自动建立 IPC 通道。它**不是** Unix 的 `fork(2)` 系统调用，不会复制父进程内存。

**Q：多进程之间怎么共享数据？**
① 外部存储（Redis / DB），最常用；② IPC 消息传递，注意序列化开销；③ 共享内存需要用 [worker_threads](worker-threads.md) 的 `SharedArrayBuffer`，进程间做不到。

**Q：某个 worker 内存泄漏怎么办？**
主进程监控每个 worker 的 `process.memoryUsage().rss`（或用 `pm2 --max-memory-restart`），超阈值时先 fork 新的再优雅退掉旧的。这是止血手段，根因排查见 [V8 内存与 GC](memory-gc.md)。

## 相关文档

| 文档 | 关系 |
|------|------|
| [worker_threads 多线程](worker-threads.md) | 另一条吃满多核的路，适合 CPU 密集 |
| [错误处理与进程稳定性](error-handling.md) | 优雅停机与崩溃兜底 |
| [V8 内存与 GC](memory-gc.md) | 单进程内存上限与泄漏排查 |
| [性能分析与线上排查](performance.md) | 多进程下如何采集 profile |
| [WebSocket 长连接网关的扩缩容](../websocket-scaling.md) | 多进程 / 多实例下的连接与消息路由 |

## 参考资料

- [Node.js 官方文档 - Cluster](https://nodejs.org/api/cluster.html)
- [Node.js 官方文档 - Child process](https://nodejs.org/api/child_process.html)
- [Node.js 官方文档 - net.Server.listen 的 reusePort 选项](https://nodejs.org/api/net.html#serverlistenoptions-callback)
- [PM2 Cluster Mode 文档](https://pm2.keymetrics.io/docs/usage/cluster-mode/)
