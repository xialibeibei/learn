# NestJS 依赖注入与 IoC 容器

> 承接 [NestJS 总览](README.md)。这篇讲容器**怎么找到依赖、实例活多久、循环依赖怎么破、动态模块为什么存在**——这是 Nest 面试里最容易把人问穿的一块。

## 1. IoC 在解决什么

没有容器时，对象图要自己拼：

```ts
const repo = new UserRepository(new MysqlPool(config));
const service = new UserService(repo, new Logger());
const controller = new UserController(service);
```

调用方必须知道依赖的**具体类型和构造顺序**。换实现、写单测、处理「每个请求一个实例」都会把这棵树拆了重接。

IoC（控制反转）把「谁创建谁」交给容器：类只声明**需要什么**，容器按 token 查找、按 scope 决定新建还是复用。

```ts
@Injectable()
export class UserService {
  constructor(private readonly repo: UserRepository) {}
}
```

启动时 Nest 扫描 `@Injectable` / `@Inject` 元数据，建成依赖图，再按拓扑顺序实例化。调用链：`NestFactory.create` → 加载模块 → 收集 provider → 解析依赖图 → 实例化单例 → 调用 `onModuleInit`。

## 2. Token：容器里的身份证

容器不按「类名字符串」查找，按 **injection token** 查找。token 可以是：

| Token 类型 | 写法 | 适用 |
|------------|------|------|
| 类本身 | `constructor(private repo: UserRepository)` | 最常见，靠 `emitDecoratorMetadata` 反射出类型 |
| 字符串 / Symbol | `@Inject('CACHE') cache: Cache` | 接口、第三方对象、多个同类型实现 |
| 自定义 token 常量 | `@Inject(DATABASE_URL) url: string` | 配置值、避免魔法字符串 |

```ts
export const CACHE = Symbol('CACHE');

@Module({
  providers: [
    UserService,                                      // 简写：token = 类本身
    { provide: CACHE, useClass: RedisCache },         // 接口 → 实现
    { provide: 'API_PREFIX', useValue: '/v1' },       // 常量
    {
      provide: 'ASYNC_CONN',
      useFactory: async (config: ConfigService) => {
        const conn = await connect(config.get('DATABASE_URL'));
        return conn;
      },
      inject: [ConfigService],
    },
  ],
})
export class AppModule {}
```

四种注册方式：

| 方式 | 含义 |
|------|------|
| `useClass` | 每次按 scope 实例化该类 |
| `useValue` | 直接放入已有对象，不再 `new` |
| `useFactory` | 工厂函数，可 `async`，可声明 `inject` |
| `useExisting` | 别名，指向另一个已注册 token |

> TypeScript 编译后类型会被擦除。`constructor(private repo: UserRepository)` 能工作，是因为 `emitDecoratorMetadata: true` 把设计时类型写进了 `Reflect` 元数据。接口（`interface`）没有运行时实体，**不能当 token**，必须用字符串 / Symbol + `@Inject()`。

## 3. 三种 Scope

```ts
@Injectable({ scope: Scope.DEFAULT })      // 默认：单例
export class UserService {}
```

| Scope | 实例数量 | 典型用途 |
|-------|----------|----------|
| **DEFAULT（单例）** | 整个应用一个 | 无请求状态的 Service、连接池、配置 |
| **REQUEST** | 每个请求一个 | 需要挂当前用户、traceId、事务连接 |
| **TRANSIENT** | 每次注入都 new | 带内部可变状态、不能共享的工具对象 |

关键规则：**单例不能直接注入 REQUEST 作用域的 provider**。否则单例在启动时就被创建，会永久抓住**第一个请求**的 ctx，后续请求全部串台，并且那个请求的对象无法回收——这是真实的内存泄漏。

```ts
// ❌ UserService 是单例，RequestContext 是 REQUEST
@Injectable()
export class UserService {
  constructor(private readonly ctx: RequestContext) {}
}

// ✅ 反过来：REQUEST 的对象可以注入单例
@Injectable({ scope: Scope.REQUEST })
export class RequestContext {
  constructor(private readonly users: UserService) {}
}

// ✅ 或者单例里注入 REQUEST 时用 ModuleRef.resolve，并在请求内取
```

Nest 的传播规则：依赖链上**出现一个 REQUEST，整条链都会提升为 REQUEST**（否则单例无法安全持有它）。滥用 REQUEST 会让每次请求都重新构建一棵对象树，QPS 高时分配压力明显。能放单例的不要降级。

和 Egg 的对照：Egg 的 `ctx.service` 默认就是请求级懒加载；Nest 默认单例，请求级要显式声明。两边踩的坑相反——Egg 容易在 Service 上存跨请求状态，Nest 容易把请求态注入单例。

## 4. 循环依赖

```ts
// a.service.ts
@Injectable()
export class AService {
  constructor(private readonly b: BService) {}
}

// b.service.ts
@Injectable()
export class BService {
  constructor(private readonly a: AService) {}
}
```

启动会报 `Nest cannot create the module instance` 一类循环错误。三种解法，优先级从高到低：

| 解法 | 做法 | 评价 |
|------|------|------|
| **抽出第三模块** | A、B 都依赖的能力放到 C | 根本解，模块边界更清晰 |
| `forwardRef` | `@Inject(forwardRef(() => BService))` | 框架官方补丁，两边都要包 |
| `ModuleRef` 延迟解析 | 在方法里 `this.moduleRef.get(BService)` | 丢失构造期完整性，仅救急 |

```ts
@Injectable()
export class AService {
  constructor(
    @Inject(forwardRef(() => BService))
    private readonly b: BService,
  ) {}
}
```

模块之间的循环 `imports` 同样用 `forwardRef(() => OtherModule)`。能重构就别留 `forwardRef`——它说明两个类互相知道太多。

## 5. 动态模块：`forRoot` / `forFeature`

静态 `@Module({ providers: [...] })` 写不死「调用方传入配置」的场景。动态模块让模块**在被 import 时再决定**导出什么。

```ts
@Module({})
export class CacheModule {
  static forRoot(options: CacheOptions): DynamicModule {
    return {
      module: CacheModule,
      global: true,
      providers: [
        { provide: CACHE_OPTIONS, useValue: options },
        CacheService,
      ],
      exports: [CacheService],
    };
  }

  static forRootAsync(options: { useFactory: (...args: unknown[]) => Promise<CacheOptions> | CacheOptions; inject?: any[] }): DynamicModule {
    return {
      module: CacheModule,
      global: true,
      providers: [
        { provide: CACHE_OPTIONS, useFactory: options.useFactory, inject: options.inject ?? [] },
        CacheService,
      ],
      exports: [CacheService],
    };
  }
}

// 应用侧
CacheModule.forRootAsync({
  inject: [ConfigService],
  useFactory: (config: ConfigService) => ({
    ttl: config.get('CACHE_TTL'),
    redisUrl: config.get('REDIS_URL'),
  }),
});
```

| 约定 | 含义 |
|------|------|
| `forRoot` / `forRootAsync` | 应用级初始化一次，通常 `global: true` |
| `forFeature` | 业务模块按需注册「本域用到的一部分」（如 `TypeOrmModule.forFeature([User])`） |

`forRootAsync` 的存在是因为配置本身往往来自另一个 provider（`ConfigService`），必须等容器先解析它。这和 Egg 插件的 `addSingleton` + `config.xxx` 是同一类问题，只是 Nest 用模块 API 表达，Egg 用约定配置文件表达。

## 6. 自定义 provider 与测试替身

单测时不必启动整个 HTTP 栈，替换 token 即可：

```ts
const module = await Test.createTestingModule({
  providers: [
    UserService,
    { provide: UserRepository, useValue: { findById: jest.fn().mockResolvedValue({ id: 1 }) } },
  ],
}).compile();

const service = module.get(UserService);
```

这是 DI 的直接收益：`UserService` 不关心 Repository 怎么来，测试塞一个假对象就行。Egg 对应的是 `app.mockService()`，思路相同、API 不同。

## 7. 常见坑

| 坑 | 现象 | 处理 |
|----|------|------|
| 忘了把类放进 `providers` | `Nest can't resolve dependencies` | 模块的 `providers` 数组漏了 |
| 用了别的模块的 Service 但没 `imports` | 同上 | 对方模块必须 `exports`，本模块必须 `imports` |
| 接口当 token | 运行时 token 变成 `Object` | 改用 `@Inject(TOKEN)` |
| 单例注入 REQUEST | 用户串台 / 内存不掉 | 调整 scope 或反向注入 |
| `useFactory` 里漏 `inject` | factory 参数是 `undefined` | `inject` 数组与参数顺序对齐 |
| 在模块文件顶层 `new Xxx()` | 绕过容器，单测和 scope 全部失效 | 一律交给 provider |

## 8. 高频追问速答

**Q：Nest 的 DI 和 Spring 有什么不同？**
思想相同（token + 作用域 + 模块边界）。实现上 Nest 跑在 JS 上，类型靠 `Reflect.metadata`，没有 Spring 那种字段注入的字节码增强；模块是显式 `imports`/`exports`，不是包扫描（也可以用自动扫描，但官方更推荐显式）。

**Q：为什么默认是单例？**
Web 服务里绝大多数对象无请求状态，单例避免每次请求的分配和初始化。连接池、客户端、配置尤其必须单例。REQUEST 是例外，不是默认。

**Q：`ModuleRef.get` 和构造函数注入哪个好？**
构造函数注入是默认、可测试、依赖图在启动期就能验证。`ModuleRef` 用于运行时才知道 token、或打破循环依赖。能构造注入就不要 `get`。

**Q：动态模块和插件有什么对应关系？**
Egg 插件 ≈ Nest 动态模块：都能带配置、注册一堆 provider、被应用启用。差别是 Egg 靠 `config/plugin.js` + 目录约定，Nest 靠 `imports: [XxxModule.forRoot(opts)]` 显式调用。

**Q：启动时报循环依赖，但代码里没互相 constructor 注入？**
查模块 `imports` 是否成环，以及 `forwardRef` 是否只写了一边。也有可能是 `index.ts` 桶文件交叉 re-export 导致的模块求值环，把具体类改成从源文件 import。

## 相关文档

| 文档 | 关系 |
|------|------|
| [NestJS 总览](README.md) | 模块、Controller、Provider 的职责 |
| [请求生命周期与切面](request-lifecycle.md) | REQUEST scope 的对象活在哪一次请求里 |
| [Egg Loader 与插件](../egg/loader-plugin.md) | 约定加载 vs 显式 DI |
| [错误处理与进程稳定性](../error-handling.md) | 启动失败应直接拒绝，不要带病运行 |
| [V8 内存与 GC](../memory-gc.md) | 单例误持请求对象造成的泄漏 |

## 参考资料

- [NestJS 官方文档 - Providers](https://docs.nestjs.com/providers)
- [NestJS 官方文档 - Custom providers](https://docs.nestjs.com/fundamentals/custom-providers)
- [NestJS 官方文档 - Injection scopes](https://docs.nestjs.com/fundamentals/injection-scopes)
- [NestJS 官方文档 - Dynamic modules](https://docs.nestjs.com/fundamentals/dynamic-modules)
