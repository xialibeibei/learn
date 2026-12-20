# Egg Loader 机制、插件与框架继承

> Egg「约定优于配置」的魔法全部由 Loader 实现。理解它才能回答两个高频问题：**目录里的文件是怎么变成 `ctx.service.user` 的**、**插件的配置为什么会被应用覆盖**。

## 1. 两种 Loader

`egg-core` 提供了两个基础加载器，Egg 的所有约定都是它们的组合：

| Loader | 挂载目标 | 实例化时机 | 用于 |
|--------|----------|-----------|------|
| **FileLoader** | `app` 等全局对象 | **启动时**全部加载 | `app/middleware`、`app/extend`、`app/schedule` |
| **ContextLoader** | `ctx` | **访问时**懒加载，缓存在当前 ctx 上 | `app/controller`、`app/service` |

### FileLoader：文件到对象的映射

```
app/service/user.js              →  app.service.user
app/service/admin/order.js       →  app.service.admin.order
app/service/user_manager.js      →  app.service.userManager     ← 下划线转驼峰
app/service/UserProfile.js       →  app.service.userProfile     ← 首字母小写
```

命名转换由 `caseStyle` 选项控制（默认 `camel`）。这个规则要记牢——很多「为什么我的 service 是 undefined」都是文件名不符合约定。

一个简化版实现，能看清它在做什么：

```js
/**
 * 把目录下的文件加载并挂载成对象树
 *
 * 主要流程：
 * 1. 递归遍历目录，拿到所有 .js/.ts 文件
 * 2. 把相对路径转换成属性路径（下划线转驼峰、首字母小写）
 * 3. require 文件，取出导出内容（支持 ESM 的 default）
 * 4. 按属性路径逐层创建对象并赋值
 */
function loadToApp(directory, property, target) {
  const files = walk(directory);                       // 1

  for (const file of files) {
    const properties = path
      .relative(directory, file)
      .replace(/\.(js|ts)$/, '')
      .split(path.sep)
      .map(defaultCamelize);                           // 2

    let exports = require(file);                       // 3
    exports = exports.default ?? exports;

    // 4. 类会被 new 出来（并传入 ctx/app），普通对象直接挂载
    let obj = target[property];
    const last = properties.pop();
    for (const p of properties) obj = obj[p] ??= {};
    obj[last] = exports;
  }
}
```

### ContextLoader：为什么 Service 是请求级的

`ctx.service.user` 第一次被访问时才 `new UserService(ctx)`，并把实例缓存在当前 ctx 上：

```js
// 简化原理：在原型上定义 getter，用一个请求级缓存承载实例
Object.defineProperty(app.context, 'service', {
  get() {
    if (!this[CACHE]) this[CACHE] = createLazyObject(this);   // this 就是当前 ctx
    return this[CACHE];
  },
});
```

带来的三个行为，面试常问：

1. **同一请求内多次访问是同一个实例**（有缓存）
2. **不同请求之间完全隔离**（缓存挂在 ctx 上，请求结束随 ctx 一起回收）
3. **没被访问的 Service 永远不会被实例化**（懒加载，启动快、内存省）

推论：**不要在 Service 实例上存跨请求状态**，也不要把 `ctx` 保存到应用级单例里（会导致该请求的 ctx 无法释放，形成内存泄漏，机制见 [V8 内存与 GC](../memory-gc.md)）。

## 2. 加载顺序

启动时 Loader 按固定顺序执行，顺序本身就是考点——它决定了「什么阶段能拿到什么」：

```
1. loadPlugin        读取 config/plugin.js，确定启用哪些插件、做依赖拓扑排序
2. loadConfig        合并所有加载单元的 config，产出最终 app.config
3. loadExtend        加载 app/extend/*，扩展 application/context/request/response/helper
4. loadCustomApp     执行 app.js（或 Boot 类），此时 config 已就绪
5. loadService       挂载 ctx.service（懒加载）
6. loadMiddleware    加载 app/middleware，按 config.middleware 顺序挂到 Koa 上
7. loadController    挂载 ctx.controller
8. loadRouter        执行 app/router.js，此时 controller 才可用
```

由此可以解释几个常见困惑：

| 困惑 | 原因 |
|------|------|
| 为什么 `app.js` 里能读到完整配置？ | config 在第 2 步就合并完了 |
| 为什么 router 必须最后加载？ | 它要引用 controller，而 controller 在第 7 步才挂载 |
| 为什么 extend 里能用 config？ | extend 在 config 之后 |
| 为什么中间件配置写在 config 里而不是代码里？ | middleware 加载时需要读 `config.middleware` 决定顺序 |

## 3. 加载单元（loadUnit）

Egg 加载的不只是应用自己的目录，而是**一组同构的目录**，每一个叫「加载单元」：

| 类型 | 说明 |
|------|------|
| **app** | 应用本身 |
| **framework** | Egg 本身，以及基于 Egg 定制的上层框架（可多层） |
| **plugin** | 所有启用的插件 |

每个加载单元都可以有自己的 `app/`、`config/`、`app.js`，Loader 会把它们**依次加载并合并**。这正是插件能提供 `app/extend`、能注册中间件的原因。

## 4. 配置的合并顺序

优先级从低到高：

```
插件的 config  <  框架的 config  <  应用的 config
（同一层内按依赖拓扑顺序，被依赖者在前）

每一层内部又是：config.default  <  config.{EGG_SERVER_ENV}
```

合并采用**深度合并**（对象递归合并，数组直接覆盖）。所以：

```js
// 插件默认
exports.mysql = { client: { host: '127.0.0.1', port: 3306 } };

// 应用覆盖
exports.mysql = { client: { host: 'db.prod' } };

// 最终结果：host 被覆盖，port 保留
// { client: { host: 'db.prod', port: 3306 } }
```

排查配置问题时，直接看合并结果最快：

```bash
# 启动后框架会把最终配置 dump 到 run 目录
cat run/application_config.json
cat run/agent_config.json
```

> `config.keys` 这类敏感信息也会出现在 dump 文件里，注意 `run/` 目录不要提交到仓库、不要打进镜像。

## 5. 插件机制

插件是 Egg 复用能力的基本单位。它比中间件强——能提供配置、扩展、定时任务、Agent 逻辑；但比框架弱——**不能有 `router` 和 `controller`**（那属于业务，不该被插件劫持）。

### 5.1 声明与启用

```js
// config/plugin.js
module.exports = {
  // 简写：开启一个 npm 插件
  mysql: { enable: true, package: 'egg-mysql' },

  // 本地插件：用于把公司内部能力沉淀在项目内，成熟后再抽成 npm 包
  auth: { enable: true, path: path.join(__dirname, '../lib/plugin/auth') },

  // 按环境开关
  cors: { enable: process.env.EGG_SERVER_ENV !== 'prod', package: 'egg-cors' },
};
```

### 5.2 插件自身的结构

```
egg-mysql
├── app.js               # 在 app 启动时挂载 app.mysql
├── agent.js             # Agent 进程中的逻辑（可选）
├── config/
│   └── config.default.js
├── lib/
└── package.json         # 关键：eggPlugin 字段
```

```json
{
  "name": "egg-mysql",
  "eggPlugin": {
    "name": "mysql",
    "dependencies": ["logger"],
    "optionalDependencies": ["tracer"]
  }
}
```

| 字段 | 含义 |
|------|------|
| `name` | 插件名，也是配置项的 key |
| `dependencies` | **强依赖**：被依赖插件未开启时直接启动失败 |
| `optionalDependencies` | **弱依赖**：未开启只警告，仅用于确定加载顺序 |

框架会对依赖做**拓扑排序**，保证被依赖的插件先加载；出现环形依赖时启动报错。

### 5.3 插件如何挂载能力

```js
// egg-mysql/app.js
module.exports = (app) => {
  app.addSingleton('mysql', createClient);     // 支持单实例与多实例两种配置形态
};

function createClient(config, app) {
  const client = new MySQLClient(config);
  app.beforeStart(async () => {
    await client.query('SELECT 1');            // 启动自检：连不上就别让应用起来
    app.coreLogger.info('[egg-mysql] 连接成功');
  });
  return client;
}
```

`addSingleton` 是插件开发的常用模式：应用侧写 `config.mysql = { client: {...} }` 得到 `app.mysql`，写 `config.mysql = { clients: { db1: {...}, db2: {...} } }` 则得到 `app.mysql.get('db1')`。

## 6. 框架继承

插件解决「能力复用」，框架解决「**整套规范复用**」。公司内常见做法：基于 Egg 定制 `@company/egg-framework`，内置统一的日志格式、监控埋点、鉴权、错误码规范，各业务线基于它开发。

```js
// @company/egg-framework/index.js
const path = require('path');
const egg = require('egg');

class Application extends egg.Application {
  get [Symbol.for('egg#eggPath')]() {
    return path.dirname(__dirname);      // 告诉 Loader 本框架的加载单元根目录
  }
}

class Agent extends egg.Agent {
  get [Symbol.for('egg#eggPath')]() {
    return path.dirname(__dirname);
  }
}

module.exports = Object.assign(egg, { Application, Agent });
```

```json
// 业务应用的 package.json
{
  "egg": { "framework": "@company/egg-framework" }
}
```

框架可以**多层继承**：`应用 → 部门框架 → 公司框架 → Egg`。Loader 会沿继承链收集所有 `eggPath`，形成加载单元数组，越靠近应用的优先级越高。

```
加载顺序（低 → 高）：Egg → 公司框架 → 部门框架 → 应用
配置覆盖方向：       ────────────────────────────►
```

## 7. 启动生命周期

Egg 3+ 推荐用 Boot 类（比早期在 `app.js` 里散写 `beforeStart` 更清晰）：

```js
// app.js
class AppBootHook {
  constructor(app) {
    this.app = app;
  }

  configWillLoad() {
    // 配置文件即将合并完成，这是**唯一**能修改配置的时机
    this.app.config.mysql.client.password = decrypt(this.app.config.mysql.client.password);
  }

  configDidLoad() {
    // 配置已合并、插件已加载，可以做中间件顺序调整等
  }

  async didLoad() {
    // 所有文件已加载完成，可以做异步初始化（此时还不能接受外部请求）
    this.app.cache = await buildCache(this.app);
  }

  async willReady() {
    // 插件已就绪，做启动前的最后准备（预热缓存、连接自检）
    await this.app.cache.warmUp();
  }

  async didReady() {
    // 应用已就绪，worker 开始接受请求
  }

  async serverDidReady() {
    // HTTP server 已监听端口
    this.app.server.on('timeout', (socket) => socket.destroy());
  }

  async beforeClose() {
    // 优雅退出前的清理，顺序与启动相反
    await this.app.cache.close();
  }
}

module.exports = AppBootHook;
```

**`beforeClose` 是优雅停机的挂载点**，配合 `egg-scripts stop` 使用。原则见 [错误处理与进程稳定性](../error-handling.md#5-优雅停机graceful-shutdown)。

> 启动阶段的异步初始化一定要放进 `didLoad` / `willReady` 并 `await`，不要写成即发即忘的 async 调用——否则应用会在依赖没准备好的情况下开始接收流量。

## 8. 高频追问速答

**Q：`app.service.user` 和 `ctx.service.user` 有什么区别？**
`ctx.service.user` 是请求级实例，持有当前 ctx。`app.service` 在 Egg 中并不作为常规用法暴露业务 Service——需要在非请求场景（如定时任务）使用时，应通过 `app.createAnonymousContext()` 创建一个匿名 ctx 再取 service。

**Q：插件和中间件怎么选？**
只作用于请求链路、需要按顺序执行的逻辑用中间件；需要提供配置、扩展对象、注册定时任务、在 Agent 上跑逻辑的能力用插件。

**Q：插件里能定义路由吗？**
不能。这是刻意的约束：路由是业务的一部分，如果插件能偷偷注册路由，应用的行为就不可预期了。需要提供接口的场景应该做成框架，或由应用显式引入。

**Q：怎么调试「文件没被加载」的问题？**
① 确认文件名是否符合 caseStyle 约定；② 看启动日志 `logs/{app}/egg-agent.log` 与 `egg-web.log`；③ 打印 `app.loader.loadUnits` 确认加载单元；④ 看 `run/application_config.json` 确认配置是否如预期合并。

**Q：Egg 的 Loader 会带来性能问题吗？**
启动时的目录扫描与 require 有一次性成本（大型应用启动会慢几百毫秒到数秒），运行时因为 Service 是懒加载的，几乎没有额外开销。启动慢的项目可以从减少插件、精简依赖入手。

## 相关文档

| 文档 | 关系 |
|------|------|
| [Egg.js 总览](README.md) | 约定式目录与分层 |
| [Master / Agent / Worker 多进程模型](multi-process.md) | Loader 在 Agent 与 Worker 中的差异 |
| [CommonJS 与 ESM](../module-system.md) | require 缓存与模块解析规则 |
| [中间件与洋葱模型](../middleware.md) | 中间件的执行机制 |

## 参考资料

- [Egg.js 官方文档 - 框架扩展与加载器](https://www.eggjs.org/zh-CN/advanced/loader)
- [Egg.js 官方文档 - 插件](https://www.eggjs.org/zh-CN/basics/plugin)
- [Egg.js 官方文档 - 框架开发](https://www.eggjs.org/zh-CN/advanced/framework)
- [egg-core 源码](https://github.com/eggjs/egg-core)
