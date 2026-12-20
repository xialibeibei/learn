# NestJS：模块化与依赖注入的企业级框架

> NestJS 把 Angular 的模块化思想搬到 Node 服务端：一切能力都是 **Module + Provider + 装饰器**。面试考点集中在三处：模块边界怎么划（本文）、[IoC 容器怎么解析依赖](di-container.md)、[一次请求经过哪些切面](request-lifecycle.md)。

## 1. 一句话定位

NestJS 是一个**架构框架**，不是又一个 HTTP 中间件库。它不规定你用 Express 还是 Fastify，而是规定代码怎么组织：模块划分职责、容器管理对象生命周期、装饰器声明横切关注点。

底层默认跑 Express，可换成 Fastify：

```ts
const app = await NestFactory.create<NestFastifyApplication>(
  AppModule,
  new FastifyAdapter(),
);
```

HTTP 适配器只影响吞吐和中间件写法，**模块、DI、守卫、拦截器这些架构层完全不变**。这也是 Nest 能同时覆盖 HTTP、微服务、WebSocket、GraphQL 的原因——它们都是同一套 IoC 上的「传输层」。

## 2. 与其他框架的定位差异

| 维度 | Express / Koa | Egg.js | NestJS |
|------|---------------|--------|--------|
| 组织方式 | 自己拼目录 | **约定目录**自动加载 | **装饰器 + 模块**显式声明 |
| 对象生命周期 | 自己 `new` | ContextLoader 请求级懒加载 | IoC 容器按 scope 管理 |
| 横切关注点 | 中间件 | 中间件 + 插件 | 中间件 / Guard / Interceptor / Pipe / Filter 五层 |
| 类型体系 | 弱，靠社区补 | 靠 `egg-ts-helper` 生成 d.ts | 一等公民，装饰器即类型元数据 |
| 学习曲线 | 低 | 中（约定要记） | 高（概念多，但边界清晰） |
| 适合 | 小服务、胶水层 | 国内企业、快速交付、插件复用 | 中大型、复杂领域、需要强约束的团队 |

选型一句话：团队有 Spring / Angular 背景、业务边界复杂 → Nest；要快速出活、国内插件生态够用 → Egg。Egg 侧对比见 [Egg.js 总览](../egg/README.md#8-高频追问速答)。

## 3. 核心构件

```
AppModule
├── imports: [UserModule, OrderModule]
├── controllers: [AppController]     // 路由入口
├── providers: [AppService]          // 可被注入的对象
└── exports: []                      // 本模块对外暴露的 provider
```

### 3.1 Module

模块是**编译期的边界**，不是运行时的命名空间。`imports` 决定能看见谁的 `exports`，看不见的 provider 即使在同一个进程里也注入不到。

```ts
@Module({
  imports: [DatabaseModule],
  controllers: [UserController],
  providers: [UserService, UserRepository],
  exports: [UserService],            // 只导出 Service，Repository 对外不可见
})
export class UserModule {}
```

划模块的经验：

| 做法 | 说明 |
|------|------|
| 按业务域切，不按技术层切 | `UserModule` / `OrderModule`，而不是 `ControllerModule` / `ServiceModule` |
| 只 `exports` 稳定的门面 | 内部 Repository、策略类留在模块内 |
| 共享能力做成独立模块 | `DatabaseModule`、`CacheModule` 被多处 `imports` |
| 避免循环 `imports` | A 引 B、B 引 A 时用 `forwardRef`，更根本的是抽出第三个模块 |

### 3.2 Controller

只负责 HTTP 语义：解析入参、调用应用服务、映射状态码。业务判断不进 Controller。

```ts
@Controller('users')
export class UserController {
  constructor(private readonly users: UserService) {}

  @Get(':id')
  findOne(@Param('id', ParseIntPipe) id: number) {
    return this.users.findById(id);
  }

  @Post()
  @HttpCode(201)
  create(@Body() dto: CreateUserDto) {
    return this.users.create(dto);
  }
}
```

和 Egg 的对比：Egg 靠文件路径约定挂到 `ctx.controller.user`；Nest 靠 `@Controller` + `@Get` 显式声明，路由表在启动时由元数据扫描出来。

### 3.3 Provider

任何能被 `@Injectable()` 标记、或用自定义 token 注册进容器的对象都是 provider：Service、Repository、工厂、配置值、第三方 SDK 包装。

```ts
@Injectable()
export class UserService {
  constructor(
    private readonly repo: UserRepository,
    @Inject(WINSTON_MODULE_PROVIDER) private readonly logger: Logger,
  ) {}
}
```

生命周期（scope）是 Nest 区别于「随便 new」的关键，详见 [依赖注入与 IoC](di-container.md#3-三种-scope)。

## 4. 启动与生命周期

```ts
async function bootstrap() {
  const app = await NestFactory.create(AppModule, {
    bufferLogs: true,                // 等自定义 logger 就绪再刷启动日志
  });

  app.useGlobalPipes(new ValidationPipe({ whitelist: true, transform: true }));
  app.useGlobalFilters(new AllExceptionsFilter());
  app.enableShutdownHooks();         // 把 SIGTERM 转成 Nest 的 onModuleDestroy

  await app.listen(3000);
}
bootstrap();
```

模块自身也能挂生命周期钩子：

```ts
@Injectable()
export class DatabaseService implements OnModuleInit, OnModuleDestroy {
  async onModuleInit() {
    await this.pool.connect();       // 模块初始化完成后、开始接受请求前
  }

  async onModuleDestroy() {
    await this.pool.end();           // enableShutdownHooks 后，进程退出前会调到
  }
}
```

| 钩子 | 时机 |
|------|------|
| `onModuleInit` | 依赖注入完成，本模块的 provider 都已实例化 |
| `onApplicationBootstrap` | 所有模块都 `onModuleInit` 之后 |
| `onModuleDestroy` | 收到关闭信号，开始拆模块 |
| `beforeApplicationShutdown` | 仍可做异步清理，此时 HTTP 已停止接新请求（配合 `enableShutdownHooks`） |
| `onApplicationShutdown` | 最后一步，进程即将退出 |

优雅停机的完整姿势（摘流、关连接、超时强杀）见 [错误处理与进程稳定性](../error-handling.md#5-优雅停机graceful-shutdown)。Nest 只负责把信号转成钩子，**摘流和超时兜底还是要自己写**。

## 5. 配置与环境

```ts
// app.module.ts
@Module({
  imports: [
    ConfigModule.forRoot({
      isGlobal: true,
      envFilePath: [`.env.${process.env.NODE_ENV}`, '.env'],
      validate: (env) => {
        // 启动期校验，缺变量直接拒绝启动
        if (!env.DATABASE_URL) throw new Error('DATABASE_URL 未配置');
        return env;
      },
    }),
  ],
})
export class AppModule {}
```

```ts
@Injectable()
export class UserService {
  constructor(private readonly config: ConfigService) {}

  get ttl() {
    return this.config.get<number>('CACHE_TTL', 60);
  }
}
```

和 Egg 的 `config.default` / `config.prod` 分层不同：Nest 更常见的是 **环境变量 + `ConfigModule`**，复杂项目再用自定义 `registerAs` 把配置按命名空间切开。敏感字段同样禁止打日志，原则见 [Node.js 安全](../security.md#7-认证与密钥)。

## 6. 版本现状（截至 2026 年 8 月）

| 版本 | 状态 | 说明 |
|------|------|------|
| **11.x** | 当前稳定版（`latest`） | 生产默认 |
| **12.x** | 预览（`@next`），目标 2026 Q3 正式 | 全包转 ESM；CLI 可选 CJS/ESM；ESM 项目默认 Vitest + oxlint + Rspack；校验走向 Standard Schema |

v12 能平滑迁移的前提，正是 Node 20.19+ / 22.12+ 的 [`require(esm)`](../module-system.md#31-现状矩阵)：老项目继续 CJS `require` 新的 ESM 包，只要模块图里没有顶层 `await`。新项目没理由再从 v11 的 CJS 默认起步。

## 7. 高频追问速答

**Q：Nest 是不是必须用 TypeScript？**
官方主推 TS，装饰器元数据（`emitDecoratorMetadata`）是 DI 按类型注入的基础。也能用 JS + 显式 `@Inject()`，但会丢掉大半类型收益，实际项目几乎都是 TS。

**Q：为什么不直接用 Express？**
Express 不管对象怎么创建、模块怎么隔离、请求切面怎么分层。业务变大后这些都会变成「每个组自己的约定」。Nest 把约定写成框架规则，换人、换传输层时结构还在。

**Q：`AppModule` 里把所有 Service 都注册可以吗？**
能跑，但等于没有模块边界：任何 Controller 都能注入任何 Service，循环依赖和「谁改了谁」都会失控。模块的价值就是**限制可见性**。

**Q：Nest 比 Express 慢吗？**
默认 Express 适配器的原始吞吐接近裸 Express，慢在装饰器扫描和多层切面，通常是几个百分点。要吞吐选 Fastify 适配器，并用 schema 序列化（见 [性能分析](../performance.md#7-具体优化手段清单)）。架构收益一般远大于这点开销。

**Q：微服务、GraphQL 是另一套框架吗？**
不是。`@nestjs/microservices`、`@nestjs/graphql` 复用同一套 Module / Provider / Guard。换传输层只换 adapter 和消息模式（TCP / Redis / NATS / MQTT），业务模块不用重写。

## 相关文档

| 文档 | 关系 |
|------|------|
| [依赖注入与 IoC 容器](di-container.md) | token、scope、循环依赖、动态模块 |
| [请求生命周期与切面](request-lifecycle.md) | Guard / Interceptor / Pipe / Filter 的顺序与职责 |
| [Egg.js 总览](../egg/README.md) | 约定式路线的对照 |
| [中间件与洋葱模型](../middleware.md) | Nest 中间件仍是 Express/Koa 那一套 |
| [错误处理与进程稳定性](../error-handling.md) | 钩子之外的优雅停机 |

## 参考资料

- [NestJS 官方文档](https://docs.nestjs.com/)
- [NestJS v12 发布说明（Trilon）](https://trilon.io/blog/nestjs-12-is-coming)
- [NestJS v12.0.0 release PR](https://github.com/nestjs/nest/pull/16391)
