# 网络：HTTP 服务、连接复用与常见网络错误

> 这块的面试题偏实战：**超时怎么配**、**502 是怎么来的**、**为什么要 keep-alive**。理论部分（TCP 粘包）见 [Buffer](buffer.md#7-tcp-粘包与拆包)。

## 1. http 模块的本质

```js
const http = require('node:http');

const server = http.createServer((req, res) => {
  // req 是 Readable 流（IncomingMessage）
  // res 是 Writable 流（ServerResponse）
  res.writeHead(200, { 'Content-Type': 'application/json' });
  res.end(JSON.stringify({ ok: true }));
});

server.listen(3000);
```

理解「**req/res 就是流**」能解释很多行为：

```js
// 读取请求体 = 消费一个可读流
const chunks = [];
for await (const chunk of req) chunks.push(chunk);
const body = Buffer.concat(chunks).toString();

// 不消费请求体会怎样？连接不会被释放，keep-alive 下会拖住 socket
// 所以拒绝请求时也应该 req.resume() 排空，或直接 destroy 连接
```

**响应头一旦发出就不能改**：

```js
res.writeHead(200);
res.setHeader('X-Foo', 'bar');   // ERR_HTTP_HEADERS_SENT
```

这也是「一个请求响应两次」时报 `Cannot set headers after they are sent` 的原因——通常是中间件既 `next()` 又自己返回了响应。

## 2. Keep-Alive 与连接复用

### 2.1 为什么重要

每次新建 HTTPS 连接要经历：TCP 三次握手（1 RTT）+ TLS 握手（1~2 RTT）。同机房内可能只有几毫秒，跨区域就是几十毫秒。高频调用下这部分开销可能超过业务处理本身。

```js
// 服务端：Node 内置 HTTP server 默认开启 keep-alive
server.keepAliveTimeout = 65_000;      // 空闲连接保持时长

// 客户端：必须显式开启 Agent 的 keepAlive
const agent = new http.Agent({
  keepAlive: true,
  keepAliveMsecs: 30_000,
  maxSockets: 100,          // 每个 host 最大并发连接数
  maxFreeSockets: 20,       // 空闲连接池上限
  scheduling: 'lifo',       // 后进先出，让空闲连接更快被复用（也更快被超时淘汰）
});
```

> Node 18+ 内置的 `fetch`（基于 undici）默认就复用连接，是新代码的首选。

### 2.2 keepAliveTimeout 与 502 的经典竞态

**现象**：服务本身没报错，但网关（Nginx / ALB）偶发返回 502。

**原因**：服务端的 `keepAliveTimeout` 小于等于上游的空闲超时时，会出现这样的时序——上游刚把请求发上连接，服务端同时因超时关闭了它，请求于是落空。

**解决**：让服务端的空闲超时**大于**上游的空闲超时。

```js
server.keepAliveTimeout = 65_000;   // 比 Nginx 默认 keepalive_timeout 75s 的场景要相应调整
server.headersTimeout = 66_000;     // 必须大于 keepAliveTimeout，否则会提前掐断
```

AWS ALB 默认空闲超时 60 秒，所以 Node 侧常见配置就是 65 秒——这个数字的来历值得记住，面试里能讲清楚会显得很有实战感。

## 3. 超时配置矩阵

Node HTTP 服务端有多个层次的超时，容易配混：

| 配置 | 作用 | Node 18+ 默认 |
|------|------|---------------|
| `server.headersTimeout` | 从连接建立到收完请求头的时限 | 60 秒 |
| `server.requestTimeout` | 收完整个请求（含 body）的时限 | 300 秒 |
| `server.keepAliveTimeout` | 响应完成后空闲连接的保持时间 | 5 秒 |
| `server.timeout` | socket 无活动的超时（Node 13 起默认 0，即不启用） | 0 |
| 业务超时 | 应用层自己实现，如中间件里的 `Promise.race` | 无 |

客户端侧（undici / fetch）：

```js
const { Agent, setGlobalDispatcher } = require('undici');

setGlobalDispatcher(new Agent({
  connectTimeout: 3_000,     // 建连超时
  headersTimeout: 10_000,    // 等待响应头
  bodyTimeout: 30_000,       // 两次数据到达之间的最大间隔
  keepAliveTimeout: 30_000,
}));

// 单次请求超时
const res = await fetch(url, { signal: AbortSignal.timeout(5_000) });
```

**没有超时的外调是雪崩的起点**：下游变慢 → 本服务的连接与内存被占满 → 自己也不可用 → 继续向上游传染。

## 4. HTTP/2 与 HTTP/3

```js
const http2 = require('node:http2');

const server = http2.createSecureServer({ key, cert });
server.on('stream', (stream, headers) => {
  stream.respond({ ':status': 200, 'content-type': 'text/plain' });
  stream.end('hello h2');
});
```

| 版本 | 关键特性 | Node 支持 |
|------|----------|-----------|
| HTTP/1.1 | 文本协议、队头阻塞、靠多连接并发 | `http` / `https` |
| HTTP/2 | 二进制分帧、多路复用、头部压缩（HPACK）、服务端推送（已被主流浏览器废弃） | `http2`（稳定） |
| HTTP/3 | 基于 QUIC（UDP），解决 TCP 层队头阻塞，连接迁移 | 尚不稳定，生产上一般由网关终结 |

实践上，Node 服务通常在网关后面跑 HTTP/1.1，由网关对外提供 h2/h3。真正让 Node 直接对外时才需要考虑 `http2`（注意浏览器只接受基于 TLS 的 h2）。

## 5. 反向代理下的常见问题

### 获取真实客户端 IP

```js
// Express：信任代理后，req.ip 会解析 X-Forwarded-For
app.set('trust proxy', 1);        // 数字表示信任几层代理，不要设成 true

// Koa
app.proxy = true;
```

> **不要无条件信任 `X-Forwarded-For`**：它可以被客户端伪造。只有在确认请求必经自己的网关（且网关会覆写该头）时才可采信，否则基于 IP 的限流和风控都会被绕过。

### 请求体大小与超时要两侧一致

网关限制 1MB 而应用允许 10MB，用户就会拿到网关返回的 413 而看不到应用的友好提示；反过来则是应用先报错。两侧的 `client_max_body_size` / `limit` 与超时时间应该对齐并留出余量。

## 6. 常见网络错误速查

| 错误 | 含义 | 常见原因 |
|------|------|----------|
| `EADDRINUSE` | 端口被占用 | 上个进程没退干净；或多进程未用 cluster / `reusePort` |
| `ECONNREFUSED` | 连接被拒 | 目标端口没有服务在监听；容器网络不通 |
| `ECONNRESET` | 连接被对端重置 | 对端崩溃/主动 destroy；keep-alive 竞态；被中间设备切断 |
| `socket hang up` | 连接在收到响应前被关闭 | 上游超时、上游进程重启、`keepAliveTimeout` 竞态 |
| `ETIMEDOUT` | 连接/读写超时 | 网络不通、安全组拦截、下游过载 |
| `EMFILE` | 文件描述符耗尽 | socket / 文件句柄泄漏（忘了关流）；`ulimit -n` 太小 |
| `EPIPE` | 向已关闭的连接写数据 | 客户端提前断开，服务端仍在写响应 |
| `ERR_HTTP_HEADERS_SENT` | 重复响应 | 中间件既 `next()` 又发送了响应 |

排查 `EMFILE` 的思路：先 `lsof -p <pid> | wc -l` 看句柄数，再用 `process.getActiveResourcesInfo()`（Node 17+）看是什么类型的资源在累积，最后定位到没被 `destroy` 的流或 socket。这类问题的根因常常是 [用了 `pipe` 而没用 `pipeline`](stream.md#5-pipe-的致命缺陷与-pipeline)。

## 7. 文件上传与下载

```js
// 下载：流式转发，内存占用恒定
app.get('/download', async (req, res) => {
  const stat = await fs.promises.stat(filePath);
  res.writeHead(200, {
    'Content-Length': stat.size,
    'Content-Disposition': `attachment; filename="${encodeURIComponent(name)}"`,
  });
  await pipeline(fs.createReadStream(filePath), res);
});
```

要点：

1. 下载与上传都要**用流**，不要 `readFile` 到内存
2. 上传要限制大小、类型与数量；文件名不可直接用于路径拼接（见 [路径穿越](security.md#3-路径穿越path-traversal)）
3. 大文件优先让客户端直传对象存储（预签名 URL），服务端只发凭证，别做流量中转
4. 断点续传靠 `Range` 请求头 + `206 Partial Content`

## 8. 高频追问速答

**Q：为什么响应慢的接口会拖垮整个服务？**
两个层面：① 若慢在同步计算，事件循环被阻塞，所有请求都卡住；② 若慢在等下游，虽然不阻塞事件循环，但连接数、内存、连接池会被占满，最终仍会拒绝服务。所以慢接口必须有超时和隔离（限流、连接池分组）。

**Q：`res.end()` 和 `res.destroy()` 有什么区别？**
`end()` 是正常结束响应，会完成 HTTP 语义（发送剩余数据、可复用连接）；`destroy()` 直接销毁 socket，客户端会看到连接中断。拒绝恶意请求时用 `destroy` 更省资源。

**Q：怎么知道客户端断开了？**
监听 `req.on('close')` 或 `res.on('close')`。检测到断开后应该主动中止下游调用（`AbortController`），避免为已经走掉的用户白干活。

**Q：Node 适合做长连接网关吗？**
适合。事件驱动模型下，单进程维持数万连接的内存开销远低于线程模型。要注意的是内存（每连接的缓冲区）、文件描述符上限，以及多实例下的消息路由。详见根目录 [WebSocket 长连接网关的扩缩容](../websocket-scaling.md)。

**Q：`http.request` 和 `fetch` 该用哪个？**
新代码用 `fetch`（Node 18+ 内置，基于 undici，默认连接复用、API 与浏览器一致）。需要更精细控制（自定义 Agent、拿到底层 socket、流式上传细节）时用 `undici` 的 API 或原生 `http.request`。

## 相关文档

| 文档 | 关系 |
|------|------|
| [Stream 流与背压](stream.md) | req/res 都是流 |
| [Buffer 与二进制处理](buffer.md) | TCP 粘包与拆包 |
| [性能分析与线上排查](performance.md) | 连接复用与超时对性能的影响 |
| [错误处理与进程稳定性](error-handling.md) | 优雅停机与连接排空 |
| [Node.js 安全](security.md) | 慢速攻击、请求体限制、真实 IP |
| [WebSocket 长连接网关的扩缩容](../websocket-scaling.md) | 长连接场景的完整设计 |

## 参考资料

- [Node.js 官方文档 - HTTP](https://nodejs.org/api/http.html)
- [Node.js 官方文档 - HTTP/2](https://nodejs.org/api/http2.html)
- [undici 文档](https://undici.nodejs.org/)
