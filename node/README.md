# Node.js 面试知识点

Node.js 是基于 **V8 引擎**和 **libuv** 构建的 JavaScript 运行时。它的核心特征是**单线程执行 JS + 事件驱动 + 非阻塞 I/O**——这一句话几乎能牵出所有面试题：为什么单线程还能扛高并发、CPU 密集怎么办、事件循环怎么转、阻塞了怎么排查。

## 版本现状（截至 2026 年 8 月）

| 版本 | 状态 | 说明 |
|------|------|------|
| **24.x**（Krypton） | Active LTS | 生产首选，2026-10-20 转入维护期 |
| **26.x** | Current | 2026-10-28 进入 LTS；是**最后一个**遵循奇偶版本号规则的版本线 |
| **22.x**（Jod） | Maintenance LTS | 仅安全修复，2027-04-30 EOL |
| 20.x 及更早 | EOL | 已停止安全更新，仍在用的项目应尽快升级 |

从 **Node 27 起发布模型变更**：每年 4 月发布一个主版本，10 月全部转为 LTS，不再有奇偶数之分。

面试时如果聊到版本，几个值得记住的分水岭：

| 版本 | 变化 | 影响 |
|------|------|------|
| 11 | 每执行一个宏任务就清空微任务 | 与浏览器行为对齐，很多老八股过时 |
| 12 | V8 的 `await` 优化（3 tick → 1 tick） | 执行顺序题的答案变了 |
| 15 | `unhandledRejection` 默认抛出并终止进程 | 必须显式处理 rejection |
| 18 | 内置 `fetch`、Web Streams、测试运行器 | 少装一堆依赖 |
| 20.19 / 22.12 | `require(esm)` 默认启用 | CJS 终于能同步 require ESM |

## 文档目录

### 一、运行时核心

| 文档 | 内容 |
|------|------|
| [事件循环：六个阶段与 libuv](event-loop.md) | 六阶段调度、poll 阻塞逻辑、`setTimeout` vs `setImmediate`、libuv 线程池 |
| [事件循环：微任务与执行顺序](event-loop-microtask.md) | nextTick 与微任务优先级、`await` 的调度位置、输出顺序推演题 |
| [模块系统：CommonJS 与 ESM](module-system.md) | require 五步流程、循环依赖、live binding、`require(esm)`、双包发布 |

### 二、异步编程

| 文档 | 内容 |
|------|------|
| [JS 异步编程模型总览](async-model.md) | 回调 → 事件 → Promise → async/await 演进、一次 vs 多次、选型 |
| [回调模型](callback.md) | error-first 约定、Zalgo、控制反转、与 Promise 桥接 |
| [事件驱动模型](event-driven.md) | `emit` 同步、error 事件、监听器泄漏、`events.once` |
| [Promise 原理与手写](promise.md) | A+ 规范实现、`all`/`race`/`any`/`allSettled`、超时与取消 |
| [async/await 原理与并发控制](async-await.md) | Generator + co 还原、错误处理、并发限制、重试、AsyncLocalStorage |

### 三、并发模型

| 文档 | 内容 |
|------|------|
| [多进程：child_process 与 cluster](process-cluster.md) | 四种子进程 API、cluster 负载均衡原理、`reusePort`、零停机重启 |
| [worker_threads 多线程](worker-threads.md) | 与进程的取舍、结构化克隆/转移/共享内存、线程池实现 |

### 四、数据处理

| 文档 | 内容 |
|------|------|
| [Stream 流与背压](stream.md) | 四种流、背压机制、`pipeline` 为何优于 `pipe`、自定义流 |
| [Buffer 与二进制处理](buffer.md) | 内存池、`allocUnsafe` 风险、编码截断、TCP 粘包解析 |

### 五、性能与稳定性

| 文档 | 内容 |
|------|------|
| [V8 内存结构与 GC](memory-gc.md) | 分代回收、增量/并发标记、内存泄漏六大来源、三快照对比法 |
| [性能分析与线上排查](performance.md) | 事件循环延迟监控、CPU Profile 与火焰图、连接复用、应急 Checklist |
| [错误处理与进程稳定性](error-handling.md) | 两类错误、`uncaughtException` 的正确姿势、优雅停机完整实现 |

### 六、Web 服务

| 文档 | 内容 |
|------|------|
| [中间件机制与洋葱模型](middleware.md) | 手写 koa-compose、Express/Koa/Fastify 对比、常用中间件实现 |
| [网络：HTTP 与连接复用](net-http.md) | keep-alive 与 502 竞态、超时配置矩阵、常见网络错误速查 |
| [Node.js 安全](security.md) | 原型链污染、命令注入、ReDoS、依赖供应链、安全 Checklist |

### 七、企业级框架

| 文档 | 内容 |
|------|------|
| [Egg.js 总览](egg/README.md) | 约定优于配置、Controller/Service 分层、配置与中间件、Egg 4 变化 |
| [Egg Loader、插件与框架继承](egg/loader-plugin.md) | FileLoader / ContextLoader、配置合并顺序、插件拓扑、Boot 生命周期 |
| [Egg 多进程模型](egg/multi-process.md) | Master / Agent / Worker、messenger、定时任务 `type`、容器下 workers=1 |
| [NestJS 总览](nestjs/README.md) | 模块化架构、与 Egg/Express 对比、启动钩子、v11 / v12 现状 |
| [NestJS 依赖注入与 IoC](nestjs/di-container.md) | token、三种 scope、循环依赖、动态模块 `forRoot` |
| [NestJS 请求生命周期](nestjs/request-lifecycle.md) | Middleware → Guard → Interceptor → Pipe → Filter 的职责与顺序 |

### 八、JavaScript 语言基础

| 文档 | 内容 |
|------|------|
| [闭包](closure.md) | 作用域链、工作原理、应用场景、使用不当引发的泄漏 |
| [内存泄漏](memory_leak.md) | JS 通用视角的泄漏成因与规避（Node 侧的排查手段见 [V8 内存与 GC](memory-gc.md)） |
| [var、let、const](var_let_const.md) | 变量提升、暂时性死区、块级作用域对比 |

### 九、编码题

| 文档 | 内容 |
|------|------|
| [手写题合集](coding-questions.md) | EventEmitter、LRU、promisify、深拷贝、防抖节流、任务队列 |

## 高频考点速查

按被问到的频率排序，括号内是最容易被追问的点：

| 排序 | 考点 | 一句话答案 | 文档 |
|------|------|-----------|------|
| 1 | 事件循环有几个阶段 | timers / pending / idle-prepare / poll / check / close，每阶段一个 FIFO 队列 | [event-loop](event-loop.md) |
| 2 | nextTick 和 Promise 谁先 | nextTick 队列整体优先于微任务队列 | [microtask](event-loop-microtask.md) |
| 3 | Node 是单线程的吗 | JS 执行是单线程，进程是多线程（libuv 线程池 + GC 线程） | [event-loop](event-loop.md#8-高频追问速答) |
| 4 | CPU 密集怎么办 | worker_threads / 多进程 / 分片让出，绝不能同步硬算 | [worker-threads](worker-threads.md) |
| 5 | 内存泄漏怎么排查 | 先看趋势区分堆内堆外，再三快照对比看 Retained Size | [memory-gc](memory-gc.md#4-内存泄漏排查流程) |
| 6 | JS 有哪几种异步模型 | 回调 / 事件 / Promise / async-await；一次结果用 Promise，多次推送用事件或流 | [async-model](async-model.md) |
| 7 | 手写 Promise | 状态机 + then 返回新 Promise + resolvePromise 展开 thenable | [promise](promise.md) |
| 8 | 洋葱模型怎么实现 | compose 用递归 dispatch 把 next 层层传下去 | [middleware](middleware.md#31-手写-koa-compose) |
| 9 | 背压是什么 | `write()` 返回 false 时停写、等 `drain`；`pipeline` 自动处理 | [stream](stream.md#4-背压backpressure) |
| 10 | cluster 怎么共用端口 | 主进程 bind，按策略分发连接句柄或共享监听 fd | [process-cluster](process-cluster.md) |
| 11 | uncaughtException 后能继续跑吗 | 不能，进程状态已不可预期，应记录后优雅退出 | [error-handling](error-handling.md) |
| 12 | CJS 和 ESM 的区别 | 运行时值拷贝 vs 编译期动态绑定；同步 vs 异步 | [module-system](module-system.md) |
| 13 | 原型链污染 | `__proto__` 经递归合并污染 `Object.prototype`，影响所有对象 | [security](security.md#1-原型链污染prototype-pollution) |
| 14 | Egg 为什么要有 Agent | 配置订阅、定时任务这类事只能做一次，不能每个 Worker 都跑 | [egg/multi-process](egg/multi-process.md) |
| 15 | Nest 请求切面顺序 | 中间件 → 守卫 → 拦截器进入 → 管道 → Controller → 拦截器返回 → 过滤器 | [nestjs/lifecycle](nestjs/request-lifecycle.md) |
| 16 | Nest 单例能否注入 REQUEST | 不能，会钉死第一个请求的上下文；依赖链上有 REQUEST 会整链提升 | [nestjs/di](nestjs/di-container.md#3-三种-scope) |

## 答题脉络建议

被问到一个大问题时，按「**是什么 → 为什么这么设计 → 有什么坑 → 线上怎么处理**」四层展开，比背诵定义更有说服力。以「事件循环」为例：

1. **是什么**：六个阶段的轮转，每阶段一个回调队列
2. **为什么**：把 I/O 等待时间复用起来，用一个线程扛住高并发连接
3. **坑**：同步计算会阻塞全部请求；`nextTick` 递归会饿死循环；线程池只有 4 个线程
4. **线上**：用 `monitorEventLoopDelay` 采集 p99 延迟并告警，超阈值自动抓 CPU Profile

## 与本仓库其他文档的关联

| 主题 | 文档 |
|------|------|
| 缓存设计（本地 + 分布式、一致性） | [多级缓存与分布式缓存](../multi-level-cache.md)、[Redis 专题](../redis/README.md) |
| 长连接网关（连接、消息、会话） | [WebSocket 长连接网关的扩缩容](../websocket-scaling.md) |
| 分布式一致性与幂等 | [分布式数据一致性](../distributed-consistency.md) |
| 通用故障排查方法论 | [线上故障排查思路](../troubleshooting.md) |

## 参考资料

- [Node.js 官方文档](https://nodejs.org/docs/latest/api/)
- [Node.js Release 计划](https://github.com/nodejs/Release)
- [V8 Blog](https://v8.dev/blog)
- [libuv 设计概览](https://docs.libuv.org/en/v1.x/design.html)
