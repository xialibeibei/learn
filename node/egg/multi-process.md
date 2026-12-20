# Egg 多进程模型：Master、Agent 与 Worker

> Egg 面试里最能拉开差距的一题：「**为什么 Egg 要多一个 Agent 进程**」。答得出 Agent 的存在意义，说明真的理解了多进程下「有些事只能做一次」的困境。

## 1. 三种进程角色

```
                  ┌───────────────────┐
                  │      Master       │  不跑业务代码
                  │  进程守护 + 消息中转  │  稳定性最高
                  └─────┬───────┬─────┘
              fork      │       │      fork
          ┌─────────────┘       └──────────────┐
          ▼                                     ▼
   ┌─────────────┐              ┌──────────┬──────────┬──────────┐
   │    Agent    │  只有 1 个     │ Worker 1 │ Worker 2 │ Worker N │  通常 = CPU 核数
   │  后台任务/长连接 │            │       处理 HTTP 请求            │
   └─────────────┘              └──────────┴──────────┴──────────┘
```

| 进程 | 数量 | 职责 | 稳定性要求 |
|------|------|------|-----------|
| **Master** | 1 | 启动并守护 Agent / Worker，转发进程间消息。**不执行任何业务代码** | 极高（它挂了整个应用就没了） |
| **Agent** | 1 | 只需要执行一次的后台工作 | 高（挂了会被重启，但期间后台能力缺失） |
| **Worker** | N | 处理 HTTP 请求，跑业务逻辑 | 一般（挂了会被自动补上） |

Master 不跑业务代码是刻意设计：**业务代码是最容易出 bug 的部分**，把它隔离在 Worker 里，Master 才能可靠地履行守护职责。

## 2. 为什么需要 Agent

多进程模型下，有一类事情「**每个 Worker 都做一遍是错的或浪费的**」：

| 场景 | 每个 Worker 都做的后果 |
|------|----------------------|
| 订阅配置中心的长连接 | N 个进程建 N 条长连接，配置中心压力 ×N |
| 定时任务（如每天对账） | 跑 N 次，重复扣款/重复发邮件 |
| 文件监听、日志切割 | 多进程同时写同一个文件，日志错乱 |
| 本地缓存的统一刷新 | 需要一个统一的触发源，再广播给所有 Worker |

Agent 就是那个「**全局唯一的助手进程**」。典型用法是：Agent 负责监听变更，然后广播给所有 Worker。

```js
// agent.js —— 订阅配置变更，广播给所有 worker
module.exports = (agent) => {
  agent.messenger.once('egg-ready', () => {
    configCenter.subscribe('app.config', (newConfig) => {
      agent.messenger.sendToApp('config-update', newConfig);   // 广播给所有 worker
    });
  });
};
```

```js
// app.js —— 每个 worker 收到广播后刷新自己的本地缓存
module.exports = (app) => {
  app.messenger.on('config-update', (newConfig) => {
    app.localCache.set('config', newConfig);
  });
};
```

这正是[多级缓存](../../multi-level-cache.md)中「本地缓存失效广播」在 Egg 里的落地方式——只不过跨机器时广播要走 Redis Pub/Sub，进程内则可以用 messenger。

> Agent 上**不要跑重计算**。它只有一个进程，一旦阻塞，所有依赖它的后台能力（定时任务分发、配置订阅）全部停摆。重计算应该丢给 [worker_threads](../worker-threads.md) 或独立的任务服务。

## 3. 启动与退出时序

### 3.1 启动

```
1. Master 启动
2. Master fork Agent
3. Agent 初始化（加载插件、执行 agent.js 的 Boot 钩子）
4. Agent 就绪 → 通知 Master
5. Master fork N 个 Worker
6. 每个 Worker 初始化（加载插件、app.js、监听端口）
7. 全部 Worker 就绪 → Master 广播 'egg-ready' 事件
8. 应用对外提供服务
```

两个关键推论：

1. **Agent 一定先于 Worker 启动完成**。所以 Agent 在启动早期给 Worker 发消息会丢失——必须等 `egg-ready`
2. **任一 Worker 启动失败，整个应用启动失败**。启动自检（如数据库连通性）放在 `willReady` 里是合理的，能防止「起来了但不可用」的实例进入流量

### 3.2 异常退出与守护

| 谁挂了 | Master 的处理 |
|--------|--------------|
| **Worker** | 记录日志 → fork 一个新 Worker 补位。**短时间内频繁退出会触发保护**，Master 判定为无法自愈并整体退出 |
| **Agent** | 记录日志 → 重启 Agent → 通知所有 Worker（`agent-start` 事件），Worker 需要重新建立与 Agent 的约定 |
| **Master** | 无人守护，所有子进程一起退出，交给外部（K8s / systemd / egg-scripts）拉起 |

「频繁退出触发整体退出」这个设计值得展开讲：如果代码有必现的启动崩溃，无限重启只会不停消耗资源、刷爆日志，还会让上游误以为服务健在。**快速失败让外部编排系统介入**（回滚、告警）才是正确的。这和 [错误处理](../error-handling.md#6-保持进程存活的正确方式) 里「崩溃循环比单次崩溃更危险」是同一个道理。

## 4. 进程间通信：messenger

**所有通信都经过 Master 中转**，Agent 与 Worker 之间不直接通信：

```
Agent  ──►  Master  ──►  Worker
Worker ──►  Master  ──►  Agent / 其他 Worker
```

| API | 方向 | 说明 |
|-----|------|------|
| `app.messenger.broadcast(action, data)` | 发给**所有**进程（含自己、Agent） | 全局通知 |
| `app.messenger.sendToApp(action, data)` | 发给所有 Worker | Agent 广播配置变更的常用方式 |
| `app.messenger.sendToAgent(action, data)` | 发给 Agent | Worker 请求 Agent 做事 |
| `app.messenger.sendRandom(action, data)` | 随机发给一个 Worker | 让任务只被执行一次 |
| `app.messenger.sendTo(pid, action, data)` | 发给指定进程 | 精确投递 |

底层是 Node 的 IPC 通道，因此**数据会被序列化**，注意事项与 [child_process 的 IPC](../process-cluster.md#ipc-通信原理) 完全一致：不能传函数、大对象序列化开销明显、高频通信不划算。

```js
// worker 请求 agent 执行只能单例执行的操作
app.messenger.sendToAgent('rebuild-index', { table: 'orders' });

// agent 侧
agent.messenger.on('rebuild-index', async ({ table }) => {
  await agent.indexer.rebuild(table);
  agent.messenger.sendToApp('rebuild-index-done', { table });
});
```

## 5. 定时任务在多进程下的行为

```js
static get schedule() {
  return { interval: '1h', type: 'worker' };
}
```

| `type` | 行为 | 适用 |
|--------|------|------|
| `worker` | Agent 到点后**随机挑一个 Worker** 执行 | 数据清理、对账、报表——只能跑一次的任务 |
| `all` | **所有 Worker 都执行** | 刷新每个进程各自的本地缓存 |

实现机制：定时器统一由 **Agent 维护**（保证全局只有一份计时），到点后通过 messenger 通知 Worker 执行。这就是「为什么需要 Agent」的又一个具体例证。

⚠️ 重要边界：`worker` 只保证**单个实例内**执行一次。生产环境多机部署时，3 台机器就会执行 3 次。跨机器的唯一性必须靠分布式锁，见 [Redis 分布式锁](../../redis/distributed-lock.md)。

```js
async subscribe() {
  const lock = await this.app.redis.set('lock:daily-report', process.pid, 'NX', 'EX', 3600);
  if (!lock) return;                     // 没抢到锁，说明别的机器在跑
  await this.ctx.service.report.generate();
}
```

## 6. 部署与运维

```bash
# 启动：daemon 模式，指定 worker 数
egg-scripts start --daemon --workers=4 --title=my-app

# 优雅停止：发送 SIGTERM，触发 beforeClose 钩子
egg-scripts stop --title=my-app
```

`--workers` 的取值建议：

| 部署形态 | 建议 |
|----------|------|
| 物理机 / 虚拟机 | 默认（CPU 核数）即可 |
| **容器** | 显式设为 **1**，副本数交给编排系统 |

容器里设为 1 的理由和 [Node 原生 cluster 的结论](../process-cluster.md#5-进程管理方案选型)一致：编排系统已经在做多副本调度，套一层多进程会让资源限额、健康检查、优雅停机都变复杂，而且 Egg 默认按宿主机核数 fork，在容器里会 fork 出远超配额的 Worker。

> 注意即使 `--workers=1`，Master 和 Agent 依然存在，一个 Pod 里至少是 3 个进程。给容器分配内存时要按 `(Worker 数 + 2) × 单进程内存` 估算，别只算 Worker。

## 7. 高频追问速答

**Q：Egg 的多进程和 Node 原生 cluster 是什么关系？**
Egg 的进程管理由 `egg-cluster`（Egg 4 中为 `@eggjs/cluster`）实现，底层就是 Node 的 `cluster` 模块。Egg 在它之上加了 Agent 角色、messenger 通信、进程守护策略和优雅退出。

**Q：Worker 之间能共享内存吗？**
不能，每个 Worker 是独立进程、独立的 V8 堆。共享状态要么放外部存储（Redis），要么通过 messenger 广播同步。真正的共享内存只能在同进程的 [worker_threads](../worker-threads.md) 之间用 `SharedArrayBuffer` 实现。

**Q：为什么 Agent 挂了不会导致服务不可用？**
Worker 独立处理 HTTP 请求，不依赖 Agent 的存活。Agent 挂掉期间受影响的是后台能力（定时任务、配置订阅）。Master 会立即重启它，并通过 `agent-start` 事件通知 Worker 重建约定。

**Q：怎么保证滚动发布不丢请求？**
`egg-scripts stop` 发送 SIGTERM，Master 通知 Worker 停止接受新连接并等待存量请求完成，超时后强制退出；配合负载均衡摘流（健康检查先返回不健康）与 K8s 的 `preStop` 延迟。完整方案见 [优雅停机](../error-handling.md#5-优雅停机graceful-shutdown)。

**Q：本地缓存在多进程下不一致怎么办？**
单机内用 Agent 订阅变更 + `sendToApp` 广播；跨机器要走 Redis Pub/Sub 广播失效消息。注意广播存在传播延迟，设计上必须容忍**短暂**不一致，具体权衡见 [多级缓存与分布式缓存](../../multi-level-cache.md)。

## 相关文档

| 文档 | 关系 |
|------|------|
| [Egg.js 总览](README.md) | 框架整体与定时任务配置 |
| [Loader 机制与插件](loader-plugin.md) | Agent 与 Worker 各自的加载差异 |
| [多进程与 cluster](../process-cluster.md) | Node 原生多进程能力与容器部署 |
| [错误处理与进程稳定性](../error-handling.md) | 优雅停机与崩溃守护 |
| [多级缓存与分布式缓存](../../multi-level-cache.md) | 多进程下本地缓存的一致性 |
| [Redis 分布式锁](../../redis/distributed-lock.md) | 跨机器定时任务的唯一性 |

## 参考资料

- [Egg.js 官方文档 - 多进程模型和进程间通讯](https://www.eggjs.org/zh-CN/core/cluster-and-ipc)
- [Egg.js 官方文档 - 启动自定义](https://www.eggjs.org/zh-CN/basics/app-start)
- [egg-cluster 源码](https://github.com/eggjs/egg-cluster)
