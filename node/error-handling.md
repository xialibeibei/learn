# 错误处理与进程稳定性

> 面试里这题的标准陷阱是：「用 `uncaughtException` 兜住所有错误，服务就不会挂了」——这是**错的**，说出口基本就凉了。正确答案是「捕获、记录、优雅退出、由外部拉起」。

## 1. 两类错误，两种态度

| 类型 | 定义 | 例子 | 处理方式 |
|------|------|------|----------|
| **操作型错误（Operational）** | 正确程序在运行中遇到的预期外情况 | 请求超时、连接被拒、文件不存在、参数校验失败、内存不足 | **处理它**：重试、降级、返回错误码给调用方 |
| **编程型错误（Programmer）** | 代码 bug | `undefined is not a function`、类型错误、忘了 await | **不要处理**：记录日志后让进程退出，重启到干净状态 |

这个区分决定了整体策略：**操作型错误在业务层消化，编程型错误让进程死掉重来**。试图 catch 住所有编程错误继续运行，会让进程处在不可预期的脏状态（连接半开、锁没释放、内存泄漏），后续错误更难排查。

## 2. 四种错误传递机制

```js
// 1. 同步：throw / try-catch
try {
  JSON.parse(badJson);
} catch (err) { /* ... */ }

// 2. 回调：error-first callback（Node 的经典约定）
fs.readFile(path, (err, data) => {
  if (err) return callback(err);
});

// 3. Promise：reject / catch
somePromise.catch((err) => { /* ... */ });

// 4. EventEmitter：'error' 事件
stream.on('error', (err) => { /* ... */ });
```

### EventEmitter 的 error 事件很特殊

`EventEmitter` 触发 `error` 事件时，**如果没有任何监听器，会直接 throw**，进而变成 `uncaughtException` 让进程崩溃。

```js
const emitter = new EventEmitter();
emitter.emit('error', new Error('boom'));   // 未监听 → 直接抛出，进程挂掉
```

所以**每个流、每个 socket、每个 EventEmitter 都必须绑定 `error` 监听**。这也是 [`pipeline` 优于 `pipe`](stream.md#5-pipe-的致命缺陷与-pipeline) 的原因之一。

## 3. 自定义错误类

```js
class AppError extends Error {
  /**
   * @param {string} message 错误信息
   * @param {object} options code 业务错误码、status HTTP 状态码、expose 是否可暴露给客户端、cause 原始错误
   */
  constructor(message, { code = 'INTERNAL_ERROR', status = 500, expose = false, cause } = {}) {
    super(message, { cause });                  // cause 需要 Node 16.9+
    this.name = this.constructor.name;
    this.code = code;
    this.status = status;
    this.expose = expose;
    Error.captureStackTrace(this, this.constructor);   // 栈里不出现构造函数本身
  }
}

class ValidationError extends AppError {
  constructor(message, fields) {
    super(message, { code: 'VALIDATION_FAILED', status: 400, expose: true });
    this.fields = fields;
  }
}
```

三个实践要点：

1. **只把 `expose: true` 的错误信息返回给客户端**，内部错误统一返回泛化文案，避免泄露堆栈、SQL、内网地址
2. **用 `cause` 保留原始错误**，不要 `throw new Error(err.message)` 把栈丢掉
3. **日志里打完整错误对象**（`logger.error({ err })`），而不是 `err.message` 字符串

## 4. 全局兜底：uncaughtException 与 unhandledRejection

```js
process.on('uncaughtException', (err, origin) => {
  logger.fatal({ err, origin }, '未捕获的异常，即将退出');
  gracefulShutdown(1);          // 记录 → 优雅退出，不要继续运行
});

process.on('unhandledRejection', (reason, promise) => {
  logger.error({ reason }, '未处理的 Promise rejection');
  // Node 15+ 默认行为已是抛出并终止；这里显式记录后交给上面的处理器
  throw reason;
});
```

### 版本行为变化（容易被问）

| Node 版本 | `unhandledRejection` 默认行为 |
|-----------|------------------------------|
| ≤ 14 | 打印警告，进程继续运行 |
| **≥ 15** | **默认 `--unhandled-rejections=throw`**：抛出为 uncaught exception，进程以非 0 退出 |

可以用命令行改回旧行为，但**不建议**：静默吞掉 rejection 会掩盖真实 bug。

```bash
node --unhandled-rejections=warn app.js     # 不推荐
```

### 为什么 uncaughtException 之后必须退出

Node 官方文档写得很直白：此时进程处于**未定义状态**。异常发生时，调用栈被中断，可能留下：

- 数据库事务没有提交也没有回滚
- 文件描述符 / socket 没有关闭
- 全局状态改了一半
- 锁没有释放

继续跑下去只会产生更诡异、更难排查的问题。正确姿势是「记日志 → 快速优雅退出 → 由 PM2 / K8s / systemd 拉起新进程」。

## 5. 优雅停机（Graceful Shutdown）

完整实现，可以直接抄进项目：

```js
const SHUTDOWN_TIMEOUT = 15_000;
let shuttingDown = false;

/**
 * 优雅停机
 *
 * 主要流程：
 * 1. 打上停机标记，让健康检查立刻返回不健康，等负载均衡摘流
 * 2. 停止接受新连接，并主动断开空闲的 keep-alive 连接
 * 3. 等待存量请求处理完
 * 4. 关闭数据库、Redis、消息队列等外部资源
 * 5. 超时未完成则强制退出，避免卡死
 */
async function gracefulShutdown(code = 0) {
  if (shuttingDown) return;
  shuttingDown = true;
  logger.info('开始优雅停机');

  // 5. 兜底强杀：unref 避免这个定时器自己把进程留活
  const forceExit = setTimeout(() => {
    logger.fatal('优雅停机超时，强制退出');
    process.exit(1);
  }, SHUTDOWN_TIMEOUT);
  forceExit.unref();

  try {
    // 1 + 2 + 3
    await new Promise((resolve, reject) => {
      server.close((err) => (err ? reject(err) : resolve()));
      server.closeIdleConnections?.();      // Node 18.2+，不等空闲长连接自然过期
    });
    logger.info('HTTP 服务已停止接受新请求');

    // 4. 按依赖倒序关闭
    await Promise.allSettled([
      mq.close(),
      redis.quit(),
      db.end(),
    ]);
    logger.info('外部资源已释放');
  } catch (err) {
    logger.error({ err }, '停机过程出错');
    code = 1;
  } finally {
    clearTimeout(forceExit);
    process.exit(code);
  }
}

for (const sig of ['SIGTERM', 'SIGINT']) {
  process.once(sig, () => {
    logger.info(`收到 ${sig}`);
    gracefulShutdown(0);
  });
}
```

配套的健康检查：

```js
app.get('/health', (req, res) => {
  // 停机中直接返回 503，让 K8s / 负载均衡把本实例摘掉
  if (shuttingDown) return res.status(503).json({ status: 'shutting_down' });
  res.json({ status: 'ok' });
});
```

**K8s 场景下的关键细节**：Pod 被删除时，「从 Service 端点摘除」和「发送 SIGTERM」是**并行**发生的，摘流有传播延迟。如果收到 SIGTERM 立刻关闭监听，这段时间内新转发过来的请求会被拒（表现为偶发 502）。正确做法是加一个 `preStop` 睡眠或在代码里先延迟几秒：

```yaml
lifecycle:
  preStop:
    exec:
      command: ["sh", "-c", "sleep 5"]
terminationGracePeriodSeconds: 30    # 要大于应用的 SHUTDOWN_TIMEOUT
```

## 6. 保持进程存活的正确方式

| 层次 | 手段 |
|------|------|
| **进程内** | 业务错误 try/catch 消化；全局兜底只做「记录 + 退出」 |
| **进程管理** | PM2 `--max-restarts`、systemd `Restart=always`、K8s `restartPolicy` |
| **多实例** | cluster 主进程监听 `exit` 补 worker（见 [多进程](process-cluster.md)）；容器多副本 |
| **防雪崩** | 重启要有退避（避免崩溃-重启循环打爆下游）；配合限流熔断 |

崩溃循环（CrashLoopBackOff）比单次崩溃更危险：不断重启的实例会反复建连、加载缓存，把下游打垮。PM2 的 `exp_backoff_restart_delay` 和 K8s 的指数退避都是为此设计的。

## 7. 常见错误处理反模式

| 反模式 | 问题 |
|--------|------|
| `catch (e) {}` 空捕获 | 错误被吞，问题永远查不到 |
| `catch (e) { console.log(e) }` 后继续执行 | 状态可能已损坏，后续行为不可预期 |
| `uncaughtException` 里不退出 | 进程带病运行，产生更难排查的次生故障 |
| `throw` 字符串而非 Error | 没有堆栈信息 |
| 在 `catch` 里 `throw new Error(err.message)` | 丢失原始堆栈，改用 `{ cause: err }` |
| 把内部错误信息直接返回给客户端 | 泄露实现细节，见 [Node.js 安全](security.md) |
| async 函数里 `try` 包住没 `await` 的 Promise | 捕获不到，见 [async/await](async-await.md#21-trycatch-能捕获什么) |
| 用 `process.exit()` 直接退出 | 缓冲中的日志和响应会丢失，应先优雅关闭 |

关于最后一条：`process.exit()` 会**立即终止**，stdout 若是管道（容器中很常见）可能有未刷出的日志。想让进程「自然退出」，用 `process.exitCode = 1` 加上停止所有活跃句柄。

## 8. 高频追问速答

**Q：`uncaughtException` 之后一定要退出吗？**
是。可以在退出前做有限的清理（刷日志、关连接），但不能当作常规错误处理手段继续服务。唯一可接受的例外是明确知道错误无害且影响面可控——现实中很难成立。

**Q：`domain` 模块能用吗？**
已废弃（Deprecated），不要在新代码里用。它的定位被 `AsyncLocalStorage` + 结构化错误处理取代了。

**Q：怎么知道哪些 Promise 没被 catch？**
监听 `unhandledRejection` 并打印 `reason.stack`；开发环境可以配合 `--trace-warnings` 获取更详细的栈。更根本的做法是 ESLint 的 `no-floating-promises`（TypeScript ESLint 提供），在编译期就拦住。

**Q：请求级错误和进程级错误怎么分工？**
请求级：框架的错误中间件捕获、转成合适的 HTTP 状态码返回，不影响其他请求。进程级：只兜底那些逃出请求上下文的错误（定时器回调、事件回调里的异常），处理完就退出。

**Q：重启会丢正在处理的请求吗？**
优雅停机 + 负载均衡摘流 + 上游重试三者配合可以做到基本无损。要注意重试必须有幂等保障，否则会重复扣款、重复下单——这属于分布式一致性范畴，见根目录 [分布式数据一致性](../distributed-consistency.md)。

## 相关文档

| 文档 | 关系 |
|------|------|
| [多进程与 cluster](process-cluster.md) | 进程崩溃后的拉起与滚动重启 |
| [中间件与洋葱模型](middleware.md) | 请求级错误的统一捕获 |
| [async/await 与并发控制](async-await.md) | 异步错误捕获的边界 |
| [性能分析与线上排查](performance.md) | 崩溃前的现场保留 |
| [线上故障排查思路](../troubleshooting.md) | 通用排查方法论 |

## 参考资料

- [Node.js 官方文档 - Errors](https://nodejs.org/api/errors.html)
- [Node.js 官方文档 - process 事件](https://nodejs.org/api/process.html#event-uncaughtexception)
- [Joyent - Error Handling in Node.js](https://web.archive.org/web/20220417044839/https://www.joyent.com/node-js/production/design/errors)
