# 性能分析与线上问题排查

> 面试里问「你们 Node 服务出过什么问题、怎么定位的」，本质是考**方法论 + 工具链**。内存问题单独放在 [V8 内存与 GC](memory-gc.md)，这里覆盖 CPU、事件循环、I/O 与压测。

## 1. 排查框架：先分类，再下钻

服务变慢时，先用三个指标把问题归到某一类，避免一上来就乱猜：

| 观察到的现象 | 大概率原因 | 下一步 |
|--------------|-----------|--------|
| CPU 接近 100%，事件循环延迟高 | JS 在做重计算 | 抓 CPU Profile，看火焰图 |
| CPU 不高，但响应慢 | 等下游（DB / 外部 API / 磁盘） | 看下游耗时埋点、连接池饱和度 |
| 内存持续上涨，GC 频繁 | 内存泄漏或缓存失控 | 抓堆快照，见 [内存与 GC](memory-gc.md) |
| CPU 不高、下游也不慢，但延迟抖动 | 事件循环被间歇阻塞、GC 停顿、线程池打满 | 事件循环延迟直方图 + `--trace-gc` |
| 单实例正常，集群整体慢 | 负载不均、连接数上限、网络 | 看各实例分布、`ss -s` 连接统计 |

## 2. 事件循环延迟：Node 最核心的健康指标

「事件循环延迟」= 一个任务从可执行到真正被执行之间的等待时间。它比 CPU 使用率更能反映 Node 服务的真实健康度。

```js
const { monitorEventLoopDelay } = require('node:perf_hooks');

const h = monitorEventLoopDelay({ resolution: 20 });   // 采样精度 20ms
h.enable();

setInterval(() => {
  logger.info({
    min: h.min / 1e6,
    mean: h.mean / 1e6,
    p50: h.percentile(50) / 1e6,
    p99: h.percentile(99) / 1e6,
    max: h.max / 1e6,
  }, 'event loop delay (ms)');
  h.reset();
}, 10_000);
```

经验阈值（Web 服务）：

| p99 延迟 | 判断 |
|----------|------|
| < 10ms | 健康 |
| 10~50ms | 有压力，关注是否持续 |
| 50~200ms | 明显阻塞，用户能感知 |
| > 200ms | 严重，应该告警并介入 |

生产上建议把这个指标接进 Prometheus，并作为**限流与健康检查的依据**（延迟过高时 `/health` 返回不健康，让负载均衡器摘流）。

## 3. CPU Profile 与火焰图

### 3.1 采集

```bash
# 方式一：Node 内置，运行结束后生成 .cpuprofile（Node 12+）
node --cpu-prof --cpu-prof-dir=./profiles app.js

# 方式二：inspector 远程连接，适合线上按需采集
node --inspect=0.0.0.0:9229 app.js
# 打开 chrome://inspect → Profiler → Start / Stop

# 方式三：0x 一键生成火焰图（本地压测最方便）
npx 0x -- node app.js

# 方式四：clinic 套件
npx clinic doctor -- node app.js     # 先总体诊断
npx clinic flame -- node app.js      # 再看火焰图
```

线上进程可以**在不重启的情况下**开启 inspector：

```bash
kill -SIGUSR1 <pid>     # 让进程开始监听 9229（注意端口不要暴露到公网！）
```

代码内按需采集，适合埋在管理接口后面：

```js
const inspector = require('node:inspector');
const fs = require('node:fs');

const session = new inspector.Session();
session.connect();

session.post('Profiler.enable', () => {
  session.post('Profiler.start', () => {
    setTimeout(() => {
      session.post('Profiler.stop', (err, { profile }) => {
        if (!err) fs.writeFileSync('./cpu.cpuprofile', JSON.stringify(profile));
        session.disconnect();
      });
    }, 30_000);
  });
});
```

### 3.2 看火焰图

```
横轴 = 采样中出现的比例（不是时间顺序！）
纵轴 = 调用栈深度（下面是调用者，上面是被调用者）

顶部越"宽"的平顶，越是 CPU 热点
```

看图要点：

1. 找**最宽的顶层平台**，那就是自身耗时最多的函数
2. 区分颜色：0x 中浅色是 JS，深色是 Node 内部/C++；大量 C++ 宽块可能是 GC 或加解密
3. `(garbage collector)` 占比高 → 转去看内存问题
4. 看到大片 `JSON.stringify` / 正则 / `crypto` 是最常见的三类热点

### 3.3 常见 CPU 热点与对策

| 热点 | 对策 |
|------|------|
| 大对象 `JSON.stringify` / `parse` | 减少响应体、字段裁剪、改用更快的序列化（`fast-json-stringify` 预编译 schema，Fastify 的核心优化点之一） |
| 复杂正则（catastrophic backtracking） | 简化正则、限制输入长度、用 `re2` 库；见 [Node.js 安全](security.md#4-redos正则表达式拒绝服务) |
| 同步加密 / 哈希 | 用异步版本，走 libuv 线程池 |
| 日志同步写、`console.log` | 用 `pino` 等异步日志库；`console.log` 写到管道时可能是**同步阻塞**的 |
| 模板渲染、Markdown 转换 | 缓存渲染结果，或丢给 [worker_threads](worker-threads.md) |
| 深拷贝 `JSON.parse(JSON.stringify(x))` | 用 `structuredClone`（Node 17+）或只拷需要的字段 |

## 4. I/O 与下游瓶颈

### 4.1 HTTP 客户端连接复用

不复用连接时，每个外调请求都要重新 TCP 握手 + TLS 握手，是最常见的隐性开销。

```js
const http = require('node:http');
const https = require('node:https');

const agentOptions = {
  keepAlive: true,
  keepAliveMsecs: 30_000,
  maxSockets: 100,            // 每个 host 的最大并发连接
  maxFreeSockets: 20,
  timeout: 60_000,
};

const httpAgent = new http.Agent(agentOptions);
const httpsAgent = new https.Agent(agentOptions);
```

Node 18+ 内置的 `fetch` 基于 undici，默认就复用连接；需要调参时用 `undici.Agent`：

```js
const { Agent, setGlobalDispatcher } = require('undici');

setGlobalDispatcher(new Agent({
  connections: 128,                      // 每个 origin 的连接数
  keepAliveTimeout: 30_000,
  headersTimeout: 10_000,
  bodyTimeout: 30_000,
}));
```

> 一定要设超时。**没有超时的外调是雪崩的起点**：下游变慢 → 本服务的连接和内存被占满 → 自己也挂。

### 4.2 libuv 线程池饱和

文件读写、`dns.lookup`、`crypto.pbkdf2`、`zlib` 都占用默认只有 4 个线程的池（详见 [事件循环](event-loop.md#5-libuv-线程池哪些异步走线程池)）。

判断方法：CPU 不高、事件循环延迟正常，但 `fs` 或 DNS 相关的操作明显变慢。对策：

```bash
UV_THREADPOOL_SIZE=16 node app.js
```

同时把 DNS 结果缓存起来（`cacheable-lookup`），能显著减少 `dns.lookup` 对线程池的占用。

### 4.3 数据库连接池

连接池大小不是越大越好：DB 端连接数有上限，且过多连接会加剧锁竞争。经验做法是让**池大小略大于并发查询的实际需求**，并监控「等待获取连接的时间」——这个指标涨了就说明池小了或查询慢了。

## 5. 压测

```bash
# autocannon：Node 生态最常用
npx autocannon -c 100 -d 30 -p 10 http://localhost:3000/api/users
#              ↑并发   ↑时长  ↑流水线深度

# wrk：更适合高压力场景
wrk -t8 -c200 -d30s --latency http://localhost:3000/
```

压测要注意：

1. **先跑几分钟预热**，让 JIT 优化和连接池稳定，否则前几秒数据没有参考价值
2. 关注 **p99 / p999 而不是平均值**，平均值会掩盖长尾
3. 压测客户端和服务端不要在同一台机器上抢 CPU
4. 每次只改一个变量，否则无法归因

## 6. 常态化可观测性

| 层次 | 指标 |
|------|------|
| **服务（RED）** | 请求速率 Rate、错误率 Errors、耗时分布 Duration |
| **运行时** | 事件循环延迟、heapUsed / RSS / external、GC 次数与耗时、活跃句柄数 |
| **资源（USE）** | CPU、内存、文件描述符、连接数 |
| **依赖** | DB / Redis / 外部 API 的 QPS、耗时、错误率、连接池水位 |

```js
const client = require('prom-client');
client.collectDefaultMetrics();   // 自动采集事件循环延迟、GC、heap 等 Node 运行时指标

const httpDuration = new client.Histogram({
  name: 'http_request_duration_seconds',
  help: 'HTTP 请求耗时',
  labelNames: ['method', 'route', 'status'],
  buckets: [0.005, 0.01, 0.05, 0.1, 0.5, 1, 3],
});
```

活跃句柄数是个被低估的指标，能直接发现连接/定时器泄漏：

```js
process.getActiveResourcesInfo();   // Node 17+，返回让事件循环保持存活的资源类型列表
```

## 7. 具体优化手段清单

| 方向 | 手段 |
|------|------|
| **不阻塞事件循环** | 杜绝同步 API、大计算分片或丢给 worker |
| **减少序列化开销** | 裁剪响应字段、`fast-json-stringify`、避免重复 `JSON.parse` |
| **复用连接** | HTTP keep-alive、DB 连接池、Redis pipeline |
| **加缓存** | 进程内 LRU + Redis 两级，见 [多级缓存](../multi-level-cache.md) |
| **压缩与流式** | 大响应 gzip/br，超大响应用 [流](stream.md) 边生成边发 |
| **框架选型** | Fastify 的路由与序列化明显快于 Express（预编译 schema + find-my-way 路由） |
| **日志** | 用 pino 这类低开销 JSON 日志，生产环境关掉 debug 级别 |
| **启动加速** | 减少无用依赖、用 `--experimental-require-module` 后的 ESM 直载、必要时用启动快照（`--build-snapshot`） |
| **横向扩展** | 多进程 / 多副本，见 [多进程与 cluster](process-cluster.md) |

一个容易被忽略的点：**`console.log` 在输出到管道（而非 TTY）时是异步的、输出到文件时是同步的**，高频日志会成为隐蔽的阻塞源。生产环境统一用异步日志库。

## 8. 线上应急 Checklist

```
确认影响面：
 1. [ ] 是全部实例还是个别实例？是全部接口还是特定接口？
 2. [ ] 什么时候开始的？对应哪次发布 / 配置变更 / 流量变化？

快速止血：
 3. [ ] 有问题的实例先摘流，保留现场（别急着重启）
 4. [ ] 必要时回滚发布、降级非核心功能、开启限流

定位：
 5. [ ] 看监控：CPU、内存、事件循环延迟、下游耗时
 6. [ ] 摘流实例上抓 CPU Profile（30s）与堆快照
 7. [ ] 查日志中的异常聚集（错误码、超时、连接拒绝）
 8. [ ] 检查外部依赖是否同时抖动（DB 慢查询、Redis 大 key、下游超时）

复盘：
 9. [ ] 补上缺失的监控与告警
10. [ ] 加上防御：超时、限流、熔断、容量上限
11. [ ] 写入故障案例库
```

通用排查方法论见根目录 [线上故障排查思路](../troubleshooting.md)。

## 9. 高频追问速答

**Q：CPU 使用率不高，为什么请求还是很慢？**
Node 单线程的瓶颈不一定体现在 CPU 总量上。8 核机器上单进程把一个核跑满，整机 CPU 才 12.5%，但服务已经完全卡死。所以要看**事件循环延迟**和**单核使用率**，而不是整机 CPU。

**Q：怎么在不影响线上的前提下抓 profile？**
先把实例从负载均衡摘掉再抓；无法摘流时，CPU Profile 的采样开销通常在 5% 以内可以接受，但堆快照会暂停进程，务必谨慎。

**Q：Fastify 为什么比 Express 快？**
主要三点：① 基于 radix tree 的路由匹配（find-my-way）；② 用 JSON Schema 预编译序列化函数，绕开通用 `JSON.stringify`；③ 更轻的中间件/钩子模型与更少的对象分配。见 [中间件与洋葱模型](middleware.md)。

**Q：`--max-old-space-size` 调大能提升性能吗？**
只在原本频繁触发 GC 时有效。堆越大，Mark-Compact 的单次停顿越长，盲目调大反而可能让 p99 更差。

**Q：怎么发现「偶发」的卡顿？**
持续采集事件循环延迟直方图（`monitorEventLoopDelay` 的 p99/max），设置阈值告警，并在超阈值时自动 dump profile。事后从日志找不出来的问题，靠常态化采样才能抓住。

## 相关文档

| 文档 | 关系 |
|------|------|
| [V8 内存与 GC](memory-gc.md) | 内存类问题的排查 |
| [事件循环六阶段](event-loop.md) | 理解阻塞与线程池 |
| [Stream 流与背压](stream.md) | 大数据处理的正确姿势 |
| [worker_threads 多线程](worker-threads.md) | CPU 热点的卸载 |
| [多进程与 cluster](process-cluster.md) | 横向扩展与容量 |
| [线上故障排查思路](../troubleshooting.md) | 跨组件的通用方法论 |

## 参考资料

- [Node.js 官方文档 - Diagnostics](https://nodejs.org/en/learn/diagnostics/user-journey)
- [Node.js 官方文档 - perf_hooks](https://nodejs.org/api/perf_hooks.html)
- [Clinic.js 文档](https://clinicjs.org/documentation/)
- [autocannon](https://github.com/mcollina/autocannon)
