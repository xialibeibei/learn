# NestJS 请求生命周期：中间件、守卫、拦截器、管道与过滤器

> 承接 [NestJS 总览](README.md) 与 [IoC 容器](di-container.md)。一次 HTTP 请求在 Nest 里会穿过五类切面，**顺序和职责不能混**——这是 Nest 面试里仅次于 DI 的高频题。

## 1. 完整顺序

```
请求进入
  │
  ▼
中间件 Middleware          ① 最早，还在 Express/Fastify 层，拿不到 Nest 的 DI 执行上下文（部分场景例外）
  │
  ▼
守卫 Guard                 ② 鉴权 / 权限，决定「能不能进这个路由」
  │
  ▼
拦截器 Interceptor（进入）  ③ 请求侧：计时、改写入参、绑定 CLS
  │
  ▼
管道 Pipe                  ④ 校验与转换参数，失败直接 400
  │
  ▼
路由处理器 Controller      ⑤ 业务入口
  │
  ▼
拦截器 Interceptor（返回）  ③' 响应侧：包装 data、映射字段、缓存
  │
  ▼
异常过滤器 Exception Filter ⑥ 只在抛错时进入，把异常变成 HTTP 响应
  │
  ▼
响应离开
```

记忆口诀：**中间件看连接，守卫看资格，管道看参数，拦截器看进出，过滤器看翻车**。

和 Koa 洋葱模型的对照：Nest 的拦截器是洋葱（`await next()` 前后都能写），中间件也是洋葱（底层仍是 Express/Koa）；守卫、管道、过滤器是**单向关卡**，通过或失败，没有「回来再执行一段」。

## 2. 中间件（Middleware）

最接近 Express / Koa 的那一层，适合日志打点、CORS、请求体解析之后的轻量处理。

```ts
@Injectable()
export class TraceMiddleware implements NestMiddleware {
  use(req: Request, res: Response, next: NextFunction) {
    req.headers['x-trace-id'] ??= randomUUID();
    next();
  }
}

export class UserModule implements NestModule {
  configure(consumer: MiddlewareConsumer) {
    consumer.apply(TraceMiddleware).forRoutes('users');
  }
}
```

| 能做 | 不要做 |
|------|--------|
| 读原生 `req`/`res`、改头、记 traceId | 复杂鉴权（此时路由元数据还不完整，应放 Guard） |
| 挂到部分路由 | 参数校验（应放 Pipe） |
| 复用现有 Express 中间件（`helmet`、`compression`） | 捕获 Controller 里的异常（到不了返回路径的统一处理，应放 Filter / Interceptor） |

全局中间件用 `app.use()`，和 Express 完全一样。原理见 [中间件与洋葱模型](../middleware.md)。

## 3. 守卫（Guard）

回答一个问题：**这个请求有没有资格执行这个 handler？** 返回 `true` / `false`，或抛 `UnauthorizedException` / `ForbiddenException`。

```ts
@Injectable()
export class RolesGuard implements CanActivate {
  constructor(private readonly reflector: Reflector) {}

  canActivate(context: ExecutionContext): boolean {
    const roles = this.reflector.get<string[]>('roles', context.getHandler());
    if (!roles?.length) return true;

    const req = context.switchToHttp().getRequest();
    return roles.includes(req.user?.role);
  }
}

export const Roles = (...roles: string[]) => SetMetadata('roles', roles);

@Roles('admin')
@UseGuards(AuthGuard('jwt'), RolesGuard)
@Delete(':id')
remove(@Param('id') id: string) {
  return this.users.remove(id);
}
```

`ExecutionContext` 比 Express 的 `req` 多一层：同一套 Guard 可以在 HTTP、RPC、WS 上复用，用 `switchToHttp()` / `switchToRpc()` 取对应参数。

鉴权失败应抛异常而不是 `return false` 后静默 403——前者能进全局 Filter，日志和错误码才统一。

## 4. 管道（Pipe）

负责**转换 + 校验**，在 handler 参数绑定时执行。

```ts
@Get(':id')
findOne(@Param('id', ParseIntPipe) id: number) {
  return this.users.findById(id);     // id 已经是 number，非法输入到不了这里
}

@Post()
create(@Body() dto: CreateUserDto) {
  return this.users.create(dto);
}

// 全局
app.useGlobalPipes(new ValidationPipe({
  whitelist: true,          // 剥掉 DTO 上没声明的字段，防批量赋值 / 原型污染夹带
  forbidNonWhitelisted: true,
  transform: true,          // 按 DTO 类型做隐式转换
}));
```

```ts
export class CreateUserDto {
  @IsEmail()
  email: string;

  @MinLength(8)
  password: string;
}
```

`whitelist: true` 和 [原型链污染](../security.md#1-原型链污染prototype-pollution) 直接相关：请求体里的 `__proto__` 不会进 DTO。v12 起校验会走向 Standard Schema，DTO 不必绑死 `class-validator`，但「只收白名单字段」这条原则不变。

自定义 Pipe 实现 `PipeTransform`，`transform` 里抛 `BadRequestException` 即可。

## 5. 拦截器（Interceptor）

唯一能同时包住「进去」和「出来」的切面，对应 Koa 中间件里 `await next()` 的前后两段。

```ts
@Injectable()
export class TransformInterceptor implements NestInterceptor {
  intercept(context: ExecutionContext, next: CallHandler): Observable<unknown> {
    const started = Date.now();

    return next.handle().pipe(
      map((data) => ({ code: 0, data })),
      tap(() => {
        const ms = Date.now() - started;
        // 打点；注意不要在这里吃掉错误，错误走 Filter
      }),
    );
  }
}
```

常见用途：

| 用途 | 做法 |
|------|------|
| 统一响应包装 | `map` 成 `{ code, data }` |
| 耗时统计 | 进入时打点，`tap` / `finalize` 里出点 |
| 缓存 | 命中则 `of(cached)` 短路，不调 `next.handle()` |
| 超时 | `timeout(3000)`，超时变 `RequestTimeoutException` |
| 请求级上下文 | 配合 `AsyncLocalStorage`，见 [async/await](../async-await.md#6-asynclocalstorage跨异步调用的上下文透传) |

拦截器返回的是 **RxJS Observable**。即使 Controller 写 `async` / 返回 Promise，Nest 也会转成 Observable。不需要把业务改成响应式，但要知道 `map` / `catchError` 发生在这条流上。

**不要用拦截器替代 Filter 做异常到 HTTP 的映射**——能做，但会和全局 Filter 抢职责，错误码容易分叉。

## 6. 异常过滤器（Exception Filter）

只在抛错时进入。把内部异常翻译成对外响应，并决定打不打堆栈。

```ts
@Catch()
export class AllExceptionsFilter implements ExceptionFilter {
  constructor(private readonly logger: Logger) {}

  catch(exception: unknown, host: ArgumentsHost) {
    const ctx = host.switchToHttp();
    const res = ctx.getResponse<Response>();
    const req = ctx.getRequest<Request>();

    const isHttp = exception instanceof HttpException;
    const status = isHttp ? exception.getStatus() : 500;
    const message = isHttp ? exception.message : '服务异常';

    this.logger.error({ err: exception, url: req.url }, 'request failed');

    res.status(status).json({
      code: isHttp ? exception.getStatus() : 'INTERNAL_ERROR',
      message,                       // 非 HttpException 不把内部信息暴露出去
    });
  }
}
```

| 原则 | 说明 |
|------|------|
| 业务错误用 `HttpException` 子类 | `NotFoundException`、`ConflictException`，带上能对外说的 message |
| 编程错误不要包装成 200 | 让它进 Filter，记日志，返回 500 |
| `cause` 保留原错误 | `throw new InternalServerErrorException('下单失败', { cause: err })` |
| 和进程级兜底分工 | Filter 管请求内；逃出请求的才进 `uncaughtException`，见 [错误处理](../error-handling.md) |

`@Catch(HttpException)` 只捕一类；`@Catch()` 捕全部。通常一个全局 Filter 就够，特殊资源再挂局部 Filter。

## 7. 作用范围与执行顺序细节

同一类切面可以挂在三个级别，**由窄到宽都会跑**，顺序是：

```
全局 → 控制器级 → 方法级          （守卫、管道、拦截器、过滤器都是这个方向）
```

守卫比较特殊：全局守卫先跑，所以「先登录、再看角色」应把 `AuthGuard` 放全局或控制器，`RolesGuard` 放方法。

`ExecutionContext` vs `ArgumentsHost`：Filter 拿到的是 `ArgumentsHost`（已经出错，不必再指向 handler 元数据）；Guard / Interceptor 拿到 `ExecutionContext`（可 `getHandler()` / `getClass()` 读自定义 metadata）。

## 8. 和 Egg / Koa 怎么对应

| Nest | Egg / Koa | 差异 |
|------|-----------|------|
| Middleware | `app/middleware` | 几乎同构 |
| Guard | 鉴权中间件 | Nest 能读路由 metadata（`@Roles`），中间件做不到这么干净 |
| Pipe | `ctx.validate` | Nest 绑在参数上，粒度更细 |
| Interceptor | 洋葱中间件的前后两段 | Nest 用 Observable，Egg 用 `await next()` |
| Exception Filter | 最外层 try/catch 中间件 | 职责相同 |

## 9. 高频追问速答

**Q：鉴权放中间件还是 Guard？**
Guard。它能拿到 handler 上的 metadata（角色、是否公开），失败路径统一走 Filter。中间件看不到「这个方法标了 `@Public()`」。

**Q：拦截器和中间件都是洋葱，为什么还要两个？**
中间件在适配器层，和路由匹配、DI 实例化的时序更早，适合和 Express 生态对接。拦截器在 Nest 上下文里，能注入任意 provider、能包住 handler 的返回值。计时、统一包装、缓存短路用拦截器。

**Q：Pipe 和 ValidationPipe 必须用 class-validator 吗？**
现在（v11）官方默认是。v12 走向 Standard Schema，Zod / Valibot 等都能接。无论哪套，**白名单字段 + 启动期 schema** 这一条不要丢。

**Q：Controller 里 `try/catch` 还需要吗？**
局部恢复（某个依赖失败就降级）可以。统一的状态码和日志不要在每个方法里写，丢给 Filter。空 `catch` 是反模式，见 [错误处理](../error-handling.md#7-常见错误处理反模式)。

**Q：REQUEST scope 的 provider 在这条链的哪里被创建？**
中间件执行时请求对象已存在，但 Nest 的请求级 DI 上下文通常在进入 Guard 前后建立。不要在纯 Express 中间件里 `ModuleRef.resolve` 一个 REQUEST provider 还指望它和后面的 handler 是同一个实例——应放到 Guard / Interceptor 里取。

## 相关文档

| 文档 | 关系 |
|------|------|
| [NestJS 总览](README.md) | 模块与启动 |
| [依赖注入与 IoC](di-container.md) | 切面本身也是可注入的 provider |
| [中间件与洋葱模型](../middleware.md) | 中间件 / 拦截器的洋葱实现 |
| [Egg.js 总览](../egg/README.md) | 约定式中间件与 `ctx.validate` |
| [Node.js 安全](../security.md) | 鉴权、DTO 白名单、错误信息不外泄 |
| [错误处理与进程稳定性](../error-handling.md) | 请求级 Filter vs 进程级兜底 |

## 参考资料

- [NestJS 官方文档 - Request lifecycle](https://docs.nestjs.com/faq/request-lifecycle)
- [NestJS 官方文档 - Guards](https://docs.nestjs.com/guards)
- [NestJS 官方文档 - Interceptors](https://docs.nestjs.com/interceptors)
- [NestJS 官方文档 - Pipes](https://docs.nestjs.com/pipes)
- [NestJS 官方文档 - Exception filters](https://docs.nestjs.com/exception-filters)
