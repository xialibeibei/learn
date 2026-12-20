# Egg.js：约定优于配置的企业级框架

> Egg 是阿里开源的 Node 框架，**基于 Koa 2**，定位是「为企业级框架和应用而生」。面试考点集中在三处：约定式目录如何被加载（[Loader 机制](loader-plugin.md)）、插件与框架继承怎么做多层复用（同上）、以及 [Master/Agent/Worker 多进程模型](multi-process.md)。

## 1. Egg 与 Koa 的关系

Egg **继承自 Koa**，洋葱模型、`ctx`、中间件机制全部沿用（原理见 [中间件与洋葱模型](../middleware.md)）。Egg 在 Koa 之上补了三样东西：

| Egg 补充的能力 | 解决的问题 |
|----------------|-----------|
| **Loader 加载机制** | Koa 什么都没有，每个项目都要自己组织目录、手动 require；Egg 用约定把目录自动变成 `app.controller.xxx` 这样的对象 |
| **插件 + 框架继承** | Koa 的中间件只能解决请求链路上的复用，无法复用「一整套配置 + 定时任务 + 扩展方法」；Egg 的插件和框架继承支持团队级、公司级的沉淀 |
| **多进程模型** | Koa 只是个 HTTP 框架，进程管理要自己写；Egg 内置 Master/Agent/Worker 与进程守护 |

一句话总结定位差异：**Koa 是「造框架的框架」，Egg 是「基于 Koa 造出来的、面向团队的框架」**。

## 2. 约定优于配置

Egg 的核心哲学：**按约定的路径放文件，框架自动加载并挂载到对应位置**，不需要任何注册代码。

```
egg-project
├── app
│   ├── router.ts              # 路由定义（唯一入口，统一收口）
│   ├── controller/            # → ctx.controller.*   处理请求参数与响应
│   │   └── user.ts
│   ├── service/               # → ctx.service.*      业务逻辑
│   │   └── user.ts
│   ├── middleware/            # → 通过 config.middleware 启用
│   │   └── auth.ts
│   ├── schedule/              # 定时任务，框架自动注册
│   │   └── clean.ts
│   ├── extend/                # 扩展内置对象
│   │   ├── application.ts     # → app.xxx
│   │   ├── context.ts         # → ctx.xxx
│   │   ├── request.ts         # → ctx.request.xxx
│   │   ├── response.ts        # → ctx.response.xxx
│   │   └── helper.ts          # → ctx.helper.xxx
│   └── public/                # 静态资源
├── config
│   ├── plugin.ts              # 声明启用哪些插件
│   ├── config.default.ts      # 所有环境的默认配置
│   ├── config.prod.ts         # 生产环境覆盖
│   └── config.local.ts        # 本地开发覆盖
├── app.ts                     # 应用启动自定义（生命周期钩子）
├── agent.ts                   # Agent 进程启动自定义
└── test/
```

约定带来的收益和代价：

| 收益 | 代价 |
|------|------|
| 新人接手不用问「这个文件该放哪」 | 目录结构不能随意组织 |
| 无需写注册/引入代码 | 「魔法」较多，出问题时需要理解 Loader 才能排查 |
| 跨项目结构一致，工具链可复用 | 与 IDE 的类型推导需要额外工具（`egg-ts-helper` 生成 d.ts） |

## 3. 分层与内置对象

### 3.1 Controller / Service 分层

```ts
// app/controller/user.ts
import { Controller } from 'egg';

export default class UserController extends Controller {
  /**
   * 获取用户详情
   *
   * Controller 的职责边界：
   * 1. 校验并转换请求参数
   * 2. 调用 Service 完成业务
   * 3. 组装响应结构，不写业务逻辑
   */
  async show() {
    const { ctx } = this;

    // 1. 参数校验（egg-validate 插件提供）
    ctx.validate({ id: 'id' }, ctx.params);

    // 2. 调用业务层
    const user = await ctx.service.user.findById(ctx.params.id);

    // 3. 组装响应
    ctx.body = { code: 0, data: user };
  }
}
```

```ts
// app/service/user.ts
import { Service } from 'egg';

export default class UserService extends Service {
  async findById(id: string) {
    const user = await this.app.mysql.get('users', { id });
    if (!user) this.ctx.throw(404, '用户不存在');
    return user;
  }
}
```

分层原则：**Controller 不写业务，Service 不碰 HTTP**。Service 里出现 `ctx.body = ...` 或 Controller 里出现 SQL，都是 code review 该打回的信号。

### 3.2 内置对象

| 对象 | 生命周期 | 说明 |
|------|----------|------|
| `app` | 全局单例 | 应用级，挂数据库连接池、全局配置等 |
| `ctx` | **每个请求一个** | 请求上下文，继承自 Koa 的 Context |
| `ctx.service` | 请求级懒加载 | 访问时才实例化，且每个请求独立实例 |
| `ctx.logger` | 请求级 | 日志自动带上请求 ID、URL、耗时 |
| `ctx.helper` | 请求级 | 工具函数集合 |
| `config` | 全局 | 合并后的最终配置 |

**Service 为什么是请求级而不是单例？** 因为它要持有 `ctx`（拿到当前请求的用户身份、traceId、事务连接）。Egg 用 `ContextLoader` 实现了懒加载 + 请求级缓存：第一次 `ctx.service.user` 访问时实例化并缓存到该 ctx 上，同一请求内多次访问是同一个实例。这也意味着——**不要在 Service 实例上存跨请求的状态**。

### 3.3 扩展内置对象

```ts
// app/extend/context.ts
export default {
  get isVip(this: Context) {
    return this.state.user?.level >= 3;
  },
  success(this: Context, data: unknown) {
    this.body = { code: 0, data };
  },
};

// 使用
ctx.success(user);
if (ctx.isVip) { /* ... */ }
```

扩展的本质是把这些属性挂到对应类的 `prototype` 上，因此**所有请求共享定义、但 `this` 指向各自的实例**。

## 4. 配置管理

配置按环境分文件，框架启动时**合并**（后者覆盖前者）：

```
config.default.ts  →  config.{env}.ts
```

```ts
// config/config.default.ts
export default (appInfo: EggAppInfo) => {
  const config = {} as PowerPartial<EggAppConfig>;

  config.keys = appInfo.name + '_secret';    // cookie 加密密钥，生产环境应从环境变量读
  config.middleware = ['auth'];              // 数组顺序即中间件执行顺序

  config.mysql = {
    client: {
      host: process.env.MYSQL_HOST,
      password: process.env.MYSQL_PASSWORD,  // 敏感信息走环境变量，不入库
    },
  };

  return config;
};
```

环境由 `EGG_SERVER_ENV` 决定（`local` / `unittest` / `prod` 等），**不要用 `NODE_ENV` 判断 Egg 的运行环境**，两者含义不同：`NODE_ENV` 影响的是依赖库的行为，`EGG_SERVER_ENV` 才是 Egg 的环境标识。

配置的合并优先级（从低到高）：**插件 < 框架 < 应用**，具体机制见 [Loader 与插件](loader-plugin.md#4-配置的合并顺序)。

## 5. 中间件

```ts
// app/middleware/auth.ts
export default (options: { ignore?: string[] }, app: Application) => {
  // 返回标准的 Koa 中间件
  return async function auth(ctx: Context, next: () => Promise<void>) {
    if (options.ignore?.includes(ctx.path)) return next();

    const token = ctx.get('authorization');
    if (!token) ctx.throw(401, '未登录');
    ctx.state.user = await app.verifyToken(token);

    await next();
  };
};
```

三种启用方式，作用范围不同：

```ts
// 1. 全局：config.middleware 数组，顺序即执行顺序
config.middleware = ['auth'];
config.auth = { ignore: ['/login'] };     // 与中间件同名的配置会作为 options 传入

// 2. 路由级：只对特定路由生效
router.get('/admin', app.middleware.auth({ strict: true }), controller.admin.index);

// 3. 框架/插件级：在框架的 app.js 中通过 app.config.coreMiddleware 挂载
```

## 6. 定时任务

```ts
// app/schedule/clean.ts
import { Subscription } from 'egg';

export default class CleanTask extends Subscription {
  static get schedule() {
    return {
      interval: '1h',
      type: 'worker',        // 关键：worker = 随机一个 worker 执行；all = 每个 worker 都执行
      immediate: false,      // 启动时是否立即执行一次
      disable: false,
    };
  }

  async subscribe() {
    await this.ctx.service.cleaner.removeExpired();
  }
}
```

**`type` 选错是常见事故**：清理数据、对账这类任务用 `all` 会在 N 个 worker 上重复执行 N 次。需要「全集群只跑一次」时，`worker` 也只保证单实例内唯一——多机部署仍要靠分布式锁，见 [Redis 分布式锁](../../redis/distributed-lock.md)。

## 7. Egg 4 的变化

| 版本 | 时间 | 主要变化 |
|------|------|----------|
| 4.0.0 | 2025-01 | 源码全面 TypeScript 重构、支持 ESM、**移除 generator function 支持**、最低 Node 18.19 |
| 4.1.0 | 2025-08 | 迁移到 pnpm monorepo（`@eggjs/*` 包结构），最低 **Node 22.18** |

升级要点：老项目里残留的 `function*` + `yield` 写法必须先改成 `async/await`；插件包名从 `egg-xxx` 逐步转向 `@eggjs/xxx`。

## 8. 高频追问速答

**Q：Egg 和 Koa 是什么关系？**
Egg 基于 Koa 2 实现，`ctx`、中间件洋葱模型完全一致。Egg 增加的是 Loader 约定加载、插件与框架继承、多进程模型这三层「工程化」能力。

**Q：Egg 和 NestJS 怎么选？**
Egg 靠**目录约定**组织代码，学习成本低、上手快，插件生态偏国内；NestJS 靠**依赖注入 + 装饰器**组织代码，类型体系更强、更适合大型复杂业务与 TypeScript 深度使用者，社区更国际化。团队已有 TS 与 Spring/Angular 背景的选 Nest，追求快速交付与既有插件复用的选 Egg。对比详见 [NestJS 专题](../nestjs/README.md#2-与其他框架的定位差异)。

**Q：为什么 Service 是请求级的？**
它需要持有当前请求的 `ctx`（用户身份、traceId、事务）。框架用 ContextLoader 做懒加载并缓存在 ctx 上，同一请求内是同一实例，不同请求互相隔离。

**Q：Egg 的错误怎么统一处理？**
最外层加一个 try/catch 中间件捕获（洋葱模型的天然优势），配合 `ctx.throw(status, message)` 抛出带状态码的错误；框架级的兜底还有 `app.on('error')`。原则与 [错误处理与进程稳定性](../error-handling.md) 一致。

**Q：怎么做单元测试？**
`egg-mock` + `egg-bin`：`app = mm.app()` 创建测试应用，`app.httpRequest()` 发请求断言，`app.mockService()` / `app.mockHttpclient()` 打桩。测试跑在 `unittest` 环境，配置读 `config.unittest.ts`。

## 相关文档

| 文档 | 关系 |
|------|------|
| [Loader 机制、插件与框架继承](loader-plugin.md) | 约定式目录到底是怎么被加载的 |
| [Master / Agent / Worker 多进程模型](multi-process.md) | Egg 的进程架构与稳定性设计 |
| [NestJS 专题](../nestjs/README.md) | 另一条技术路线的对比 |
| [中间件与洋葱模型](../middleware.md) | Koa compose 的实现原理 |
| [多进程与 cluster](../process-cluster.md) | Node 原生的多进程能力 |

## 参考资料

- [Egg.js 官方文档](https://www.eggjs.org/zh-CN/intro)
- [Egg.js CHANGELOG](https://github.com/eggjs/egg/blob/next/CHANGELOG.md)
- [Koa 官方文档](https://koajs.com/)
