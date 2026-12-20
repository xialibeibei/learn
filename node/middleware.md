# 中间件机制：Express、Koa 洋葱模型与 Fastify 钩子

> 「手写 koa-compose」是 Node 面试的经典题，考的是对**函数组合**和**异步控制流**的理解。

## 1. 中间件解决什么问题

Web 框架要处理的横切关注点（日志、鉴权、限流、错误捕获、响应耗时）无法塞进业务逻辑。中间件把它们抽成**可插拔的处理链**：请求依次流过每个环节，每个环节决定是否继续往下走。

## 2. Express：线性模型

```js
app.use((req, res, next) => {
  console.log('中间件 1 开始');
  next();                       // 交给下一个
  console.log('中间件 1 结束');  // 立即执行，不会等下游异步完成
});
```

### 2.1 极简实现

```js
class App {
  constructor() {
    this.middlewares = [];
  }

  use(fn) {
    this.middlewares.push(fn);
    return this;
  }

  /**
   * 处理一次请求
   *
   * 主要流程：
   * 1. 用索引游标记录执行到第几个中间件
   * 2. next 被调用时取出下一个并执行
   * 3. 中间件不调 next 就中断了整条链
   * 4. 同步异常交给错误处理中间件（四个参数的那种）
   */
  handle(req, res) {
    let index = 0;

    const next = (err) => {
      // 2. 取下一个中间件
      const fn = this.middlewares[index++];
      if (!fn) return res.end('Not Found');

      // 4. 错误模式：跳过普通中间件，只找 (err, req, res, next) 签名的
      if (err) {
        if (fn.length !== 4) return next(err);
        return fn(err, req, res, next);
      }
      if (fn.length === 4) return next();

      try {
        fn(req, res, next);
      } catch (e) {
        next(e);
      }
    };

    next();
  }
}
```

### 2.2 Express 的两个痛点

**痛点一：`next()` 之后的代码不等待下游**

```js
app.use((req, res, next) => {
  const start = Date.now();
  next();
  // ❌ 下游若是异步的，这里拿到的耗时几乎为 0
  console.log(`耗时 ${Date.now() - start}ms`);
});
```

要正确统计耗时，只能监听响应事件：

```js
app.use((req, res, next) => {
  const start = Date.now();
  res.on('finish', () => console.log(`耗时 ${Date.now() - start}ms`));
  next();
});
```

**痛点二：async 中间件的异常不会被自动捕获**

```js
// Express 4：这个错误会变成未处理的 rejection，请求永远挂起
app.get('/user', async (req, res) => {
  const user = await db.findUser();   // 抛错时没人接
  res.json(user);
});

// 解决：包一层
const wrap = (fn) => (req, res, next) => Promise.resolve(fn(req, res, next)).catch(next);
app.get('/user', wrap(async (req, res) => { ... }));
```

> Express 5 已经支持自动捕获 async 中间件的 rejection，是升级的主要理由之一。仍在用 Express 4 的项目必须自己包 wrapper。

## 3. Koa：洋葱模型

```js
app.use(async (ctx, next) => {
  console.log('1 开始');
  await next();            // 等待下游全部完成
  console.log('1 结束');
});

app.use(async (ctx, next) => {
  console.log('2 开始');
  await next();
  console.log('2 结束');
});

// 输出：1 开始 → 2 开始 → 2 结束 → 1 结束
```

```
        ┌──────────── 中间件 1 ────────────┐
        │   ┌──────── 中间件 2 ────────┐   │
请求 ──►│──►│──►┌── 中间件 3 ──┐ ──────│──►│──► 
        │   │   │   业务处理    │       │   │
响应 ◄──│◄──│◄──└─────────────┘ ◄──────│◄──│◄──
        │   └──────────────────────────┘   │
        └──────────────────────────────────┘
```

洋葱模型的价值：**同一个中间件里能同时写「请求前」和「响应后」的逻辑**，天然适合计时、事务、日志、错误兜底。

```js
// 耗时统计在 Koa 里是准确的
app.use(async (ctx, next) => {
  const start = Date.now();
  await next();                       // 真正等待整条下游链
  ctx.set('X-Response-Time', `${Date.now() - start}ms`);
});
```

### 3.1 手写 koa-compose

这是整个 Koa 的核心，只有二十行：

```js
/**
 * 把中间件数组组合成一个函数
 *
 * 主要流程：
 * 1. 返回的函数接收 context 和可选的最外层 next
 * 2. dispatch(i) 负责执行第 i 个中间件
 * 3. 把 dispatch(i+1) 作为 next 传给它，形成递归嵌套
 * 4. 用 index 游标防止同一个中间件里多次调用 next
 * @param {Function[]} middleware
 * @returns {Function} (context, next) => Promise
 */
function compose(middleware) {
  if (!Array.isArray(middleware)) throw new TypeError('中间件必须是数组');
  for (const fn of middleware) {
    if (typeof fn !== 'function') throw new TypeError('中间件必须是函数');
  }

  return function (context, next) {
    let index = -1;                              // 4. 记录已调度到的位置

    function dispatch(i) {
      // 4. next() 被调用两次时，i 不会大于 index，说明重复调用
      if (i <= index) return Promise.reject(new Error('next() called multiple times'));
      index = i;

      let fn = middleware[i];
      if (i === middleware.length) fn = next;    // 链尾，交给外部 next（可为空）
      if (!fn) return Promise.resolve();

      try {
        // 3. 关键：把 dispatch(i+1) 作为 next 传入，实现嵌套
        return Promise.resolve(fn(context, dispatch.bind(null, i + 1)));
      } catch (err) {
        return Promise.reject(err);              // 同步异常也转成 rejected Promise
      }
    }

    return dispatch(0);                          // 2. 从第一个开始
  };
}
```

三个设计要点值得在面试里主动讲：

1. **返回 Promise**：所有中间件的返回值都被 `Promise.resolve` 包装，所以 `await next()` 能等到整条下游链完成，异常也能沿链向上传播到最外层
2. **`index` 游标**：防止一个中间件里调两次 `next()` 导致下游被执行两遍
3. **`dispatch.bind(null, i + 1)`**：把「下一步」做成闭包传下去，是洋葱结构成立的根本

验证：

```js
const fn = compose([
  async (ctx, next) => { ctx.body = 'a'; await next(); ctx.body += 'e'; },
  async (ctx, next) => { ctx.body += 'b'; await next(); ctx.body += 'd'; },
  async (ctx) => { ctx.body += 'c'; },
]);

const ctx = {};
await fn(ctx);
console.log(ctx.body);   // abcde
```

### 3.2 Koa 的错误处理

洋葱模型让「一个 try/catch 兜住全链路」成为可能：

```js
// 必须放在最外层（第一个 use）
app.use(async (ctx, next) => {
  try {
    await next();
  } catch (err) {
    ctx.status = err.status || 500;
    ctx.body = { code: err.code ?? 'INTERNAL_ERROR', message: err.expose ? err.message : '服务异常' };
    ctx.app.emit('error', err, ctx);      // 交给统一日志
  }
});

app.on('error', (err, ctx) => {
  logger.error({ err, url: ctx?.url }, '未捕获的请求异常');
});
```

### 3.3 Koa 的 context

Koa 把 `req` / `res` 封装成一个 `ctx`，并通过**委托（delegate）**把常用属性代理上去：

```js
ctx.request.url === ctx.url;      // getter 代理
ctx.response.body = data;         // 等价于 ctx.body = data
ctx.req;                          // 原生 Node 的 IncomingMessage，需要时随时可用
```

每个请求创建一个独立的 `ctx`（以 `app.context` 为原型），所以往 `ctx` 上挂请求级数据是安全的；往 `app.context` 上挂则是全局共享。

## 4. Express / Koa / Fastify 对比

| 维度 | Express | Koa | Fastify |
|------|---------|-----|---------|
| 中间件模型 | 线性 + `next()` 回调 | 洋葱 + `await next()` | 生命周期钩子（onRequest / preHandler / onSend ...） |
| 异步支持 | 4.x 需手动包装，5.x 已内置 | 原生 Promise | 原生 Promise |
| 内置功能 | 路由、静态文件等较全 | **极简内核**，功能全靠中间件 | 路由、校验、序列化、日志内置 |
| 错误处理 | 特殊的 4 参数中间件 | 最外层 try/catch | `setErrorHandler` |
| 性能 | 基准 | 与 Express 接近 | 明显更快（radix 路由 + schema 序列化） |
| 适用 | 老项目、生态最广 | 需要精细控制流程 | 新项目、性能敏感 |

Fastify 的钩子模型和洋葱不同，它是**按阶段划分**的：

```js
fastify.addHook('onRequest', async (req, reply) => { /* 最早，还没解析 body */ });
fastify.addHook('preHandler', async (req, reply) => { /* 鉴权常放这里 */ });
fastify.addHook('onSend', async (req, reply, payload) => payload);   // 可改写响应体
fastify.addHook('onResponse', async (req, reply) => { /* 打点 */ });
```

这种设计的好处是**每个阶段能做什么很明确**，也便于框架在各阶段做优化；代价是不如洋葱模型灵活。

## 5. 常用中间件实现

### 5.1 请求 ID 与全链路追踪

```js
const { AsyncLocalStorage } = require('node:async_hooks');
const als = new AsyncLocalStorage();

app.use(async (ctx, next) => {
  const traceId = ctx.get('x-trace-id') || crypto.randomUUID();
  ctx.set('x-trace-id', traceId);
  await als.run(new Map([['traceId', traceId]]), next);   // 深层代码无需传参即可取到
});
```

原理见 [async/await 的 AsyncLocalStorage 一节](async-await.md#6-asynclocalstorage跨异步调用的上下文透传)。

### 5.2 超时熔断

```js
app.use(async (ctx, next) => {
  const timeout = new Promise((_, reject) =>
    setTimeout(() => reject(Object.assign(new Error('请求超时'), { status: 504 })), 3000)
  );
  await Promise.race([next(), timeout]);
});
```

> 注意这只是**提前给客户端响应**，下游逻辑仍在继续执行。真正取消需要把 `AbortSignal` 一路透传到 I/O 调用。

### 5.3 响应缓存

```js
app.use(async (ctx, next) => {
  if (ctx.method !== 'GET') return next();

  const key = `resp:${ctx.url}`;
  const cached = await redis.get(key);
  if (cached) {
    ctx.set('X-Cache', 'HIT');
    ctx.body = JSON.parse(cached);
    return;                                    // 不调 next，直接短路返回
  }

  await next();
  if (ctx.status === 200) {
    await redis.set(key, JSON.stringify(ctx.body), 'EX', 60);
  }
});
```

缓存的一致性、穿透与雪崩问题见根目录 [多级缓存与分布式缓存](../multi-level-cache.md)。

## 6. 高频追问速答

**Q：洋葱模型是怎么实现的？**
`compose` 把中间件数组组合成层层嵌套的 Promise 调用：第 i 个中间件拿到的 `next` 就是「执行第 i+1 个」的函数。`await next()` 会等到内层全部 resolve，因此形成「先进后出」的返回路径。

**Q：中间件里不调 `next()` 会怎样？**
链条中断，后续中间件都不执行。这是短路的正常用法（如缓存命中、鉴权失败直接返回）。但如果既不调 `next()` 也不设置响应，请求会一直挂起直到超时。

**Q：调用两次 `next()` 会怎样？**
Koa 会抛 `next() called multiple times`——就是 `compose` 里 `index` 游标的作用。Express 则可能导致下游被执行两次、响应头重复设置（`ERR_HTTP_HEADERS_SENT`）。

**Q：Koa 为什么比 Express「更适合异步」？**
Express 的 `next()` 是回调式的，调用后立刻返回，无法表达「等下游完成」；Koa 的 `next()` 返回 Promise，配合 `async/await` 就能自然地在下游完成后继续执行，错误也能顺着 Promise 链冒泡。

**Q：中间件顺序有什么讲究？**
错误处理放最外层（第一个），其次是请求 ID / 日志，然后是解析 body、CORS、限流、鉴权，最后是路由与业务。顺序错了会导致「错误捕获不到」「日志缺字段」这类问题。

## 相关文档

| 文档 | 关系 |
|------|------|
| [错误处理与进程稳定性](error-handling.md) | 中间件兜不住的错误怎么办 |
| [async/await 与并发控制](async-await.md) | AsyncLocalStorage 与 Promise 组合 |
| [性能分析与线上排查](performance.md) | 框架选型与序列化优化 |
| [Node.js 安全](security.md) | 鉴权、CORS、限流中间件的正确写法 |

## 参考资料

- [koa-compose 源码](https://github.com/koajs/compose/blob/master/index.js)
- [Koa 官方文档](https://koajs.com/)
- [Express 5 迁移指南](https://expressjs.com/en/guide/migrating-5.html)
- [Fastify Hooks 文档](https://fastify.dev/docs/latest/Reference/Hooks/)
