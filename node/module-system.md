# 模块系统：CommonJS 原理与 ESM 互操作

> 这块的考点已经从「`module.exports` 和 `exports` 有什么区别」升级到「`require(esm)` 之后 CJS/ESM 怎么共存」。两代知识都要会。

## 1. CommonJS 加载原理

### 1.1 模块包装函数

每个 CJS 模块在执行前，都会被 Node 包进一层函数：

```js
(function (exports, require, module, __filename, __dirname) {
  // 你写的模块代码
});
```

这解释了很多现象：

| 现象 | 原因 |
|------|------|
| 模块内的 `var` 不会污染全局 | 代码在函数作用域里 |
| 能直接用 `require` / `module` / `__dirname` | 它们是**函数参数**，不是全局变量 |
| 模块顶层的 `this === module.exports` | 函数以 `module.exports` 为 this 调用 |
| ESM 中没有 `__dirname` | ESM 不走这个包装 |

```js
console.log(this === module.exports); // CJS 中：true
```

### 1.2 require 的执行流程

调用 [`require(id)`](#12-require-的执行流程) 时，Node 依次做五件事：

1. **路径解析**：`Module._resolveFilename` 把 `id` 解析成绝对路径
2. **查缓存**：命中 `Module._cache[filename]` 则直接返回其 `exports`
3. **创建模块对象**：`new Module(filename)`，并**先放入缓存**（这一步顺序是循环依赖能工作的关键）
4. **加载与编译**：按扩展名分发给 `Module._extensions` 中的处理器
5. **返回 `module.exports`**

简化实现：

```js
function require(id) {
  const filename = Module._resolveFilename(id);       // 1. 解析路径

  const cached = Module._cache[filename];
  if (cached) return cached.exports;                  // 2. 命中缓存

  const module = new Module(filename);
  Module._cache[filename] = module;                   // 3. 先缓存，后执行（防循环依赖死锁）

  let threw = true;
  try {
    module.load(filename);                            // 4. 编译执行
    threw = false;
  } finally {
    if (threw) delete Module._cache[filename];        // 执行失败要清掉缓存
  }

  return module.exports;                              // 5. 返回导出对象
}
```

不同扩展名的处理方式：

| 扩展名 | 处理方式 |
|--------|----------|
| `.js` | 读文件 → 包装成函数 → `vm.runInThisContext` 编译 → 执行 |
| `.json` | 读文件 → `JSON.parse` |
| `.node` | `process.dlopen` 加载 C++ 编译的二进制插件 |

### 1.3 路径解析规则

```
require('X')
├─ X 是核心模块（fs、path...）→ 直接返回内置模块
├─ X 以 './' '../' '/' 开头 → 按文件路径解析
│   ├─ 精确匹配文件 X
│   ├─ 依次尝试 X.js、X.json、X.node
│   └─ 当作目录：读 X/package.json 的 main 字段 → X/index.js → X/index.json
└─ 其他（裸模块名）→ 从当前目录的 node_modules 开始，逐级向上查找到根目录
```

`module.paths` 能直接看到查找顺序：

```js
console.log(module.paths);
// [ '/app/src/node_modules', '/app/node_modules', '/node_modules' ]
```

> Node 12+ 起，`node:` 前缀（`require('node:fs')`）可以明确表示加载内置模块，避免被同名的 npm 包劫持，推荐在新代码中一律使用。

### 1.4 module.exports 与 exports

`exports` 只是 `module.exports` 的一个**引用别名**，`require` 最终返回的永远是 `module.exports`。

```js
// ✅ 有效：修改的是同一个对象
exports.foo = 1;
module.exports.bar = 2;

// ❌ 无效：切断了 exports 与 module.exports 的引用关系
exports = { foo: 1 };

// ✅ 有效：直接替换导出对象
module.exports = { foo: 1 };
```

一个隐蔽的坑：

```js
// a.js
module.exports = { name: 'a' };
exports.age = 18;                // 挂到了旧对象上，调用方拿不到 age
```

### 1.5 require 缓存

缓存的 key 是**解析后的绝对路径**，所以同一个模块被多次 `require` 只执行一次，天然是单例。

```js
// counter.js
let count = 0;
module.exports = { inc: () => ++count };

// a.js 和 b.js 中 require 的是同一个实例，共享 count
```

清除缓存（一般只用于热更新和测试）：

```js
delete require.cache[require.resolve('./config')];
const freshConfig = require('./config');
```

> 注意坑：删缓存只影响**之后**的 `require`。已经持有旧对象引用的模块不会更新，容易出现「新旧两份实例并存」，导致 `instanceof` 判断失败、单例状态错乱。生产环境慎用。

### 1.6 循环依赖

```js
// a.js
console.log('a 开始');
exports.done = false;
const b = require('./b');
console.log('在 a 中，b.done =', b.done);
exports.done = true;
console.log('a 结束');

// b.js
console.log('b 开始');
exports.done = false;
const a = require('./a');
console.log('在 b 中，a.done =', a.done);
exports.done = true;
console.log('b 结束');

// main.js
const a = require('./a');
const b = require('./b');
console.log('在 main 中，a.done =', a.done, ', b.done =', b.done);
```

输出：

```
a 开始
b 开始
在 b 中，a.done = false      ← 拿到的是 a 执行到一半时的 exports 快照
b 结束
在 a 中，b.done = true
a 结束
在 main 中，a.done = true , b.done = true
```

**关键机制**：`a.js` 执行到 `require('./b')` 时，自己还没执行完，但它的 module 对象**已经在缓存中**了。`b.js` 反向 require `a` 时拿到的是这个「半成品」exports。所以 CJS 的循环依赖**不会死锁，但会拿到不完整的导出**。

规避与缓解：

| 做法 | 说明 |
|------|------|
| 重构消除环 | 抽出公共依赖到第三个模块，这是根本解法 |
| 延迟 require | 把 `require` 移到函数内部，用到时才加载 |
| 只导出函数不导出值 | 函数在调用时才解引用，避开加载期的快照问题 |
| `madge --circular src/` | 在 CI 中检测循环依赖 |

## 2. ESM（ES Modules）

### 2.1 启用方式

| 方式 | 说明 |
|------|------|
| 文件后缀 `.mjs` | 强制按 ESM 解析 |
| `package.json` 中 `"type": "module"` | 该包下所有 `.js` 都按 ESM 解析，此时 CJS 文件要用 `.cjs` |
| `--input-type=module` | 用于 `node --eval` 等场景 |

### 2.2 与 CJS 的根本差异

| 维度 | CommonJS | ESM |
|------|----------|-----|
| 语法 | `require` / `module.exports` | `import` / `export` |
| 加载时机 | **运行时**动态加载，可放在 if 里 | **编译期**静态分析，import 必须在顶层 |
| 导出类型 | **值拷贝**（导出时的快照） | **动态绑定**（live binding，引用同一个绑定） |
| 加载方式 | 同步 | 异步 |
| 顶层 await | 不支持 | 支持 |
| Tree Shaking | 难（结构运行时才确定） | 易（静态结构可分析） |
| `this` 顶层值 | `module.exports` | `undefined` |
| 循环依赖 | 拿到半成品对象 | 靠 hoisting + TDZ，可能抛 `ReferenceError` |

**值拷贝 vs 动态绑定**的差异，是最常考的点：

```js
// counter.cjs
let count = 0;
setInterval(() => count++, 1000);
module.exports = { count };            // 导出的是当时的值 0，永远不变

// counter.mjs
export let count = 0;
setInterval(() => count++, 1000);
// 导入方读到的 count 会随时间变化（但导入方不能给它赋值，是只读绑定）
```

### 2.3 ESM 中缺失的变量与替代

| CJS | ESM 替代 |
|-----|----------|
| `__filename` | `import.meta.filename`（Node 20.11+/21.2+），旧版 `fileURLToPath(import.meta.url)` |
| `__dirname` | `import.meta.dirname`（Node 20.11+/21.2+），旧版 `path.dirname(fileURLToPath(import.meta.url))` |
| `require` | `import` / `await import()`，或 `createRequire(import.meta.url)` |
| `require.resolve` | `import.meta.resolve(specifier)` |
| `module.exports` | `export` / `export default` |

```js
import { createRequire } from 'node:module';
const require = createRequire(import.meta.url);
const legacy = require('./legacy-cjs-only-package');   // 在 ESM 里救急加载 CJS
```

### 2.4 ESM 的三个加载阶段

```
1. 构造（Construction）：解析所有 import，递归下载/读取模块，构建模块图
2. 实例化（Instantiation）：为所有导出分配内存空间，建立 import ↔ export 的引用连接（此时值都是 undefined）
3. 求值（Evaluation）：自下而上执行模块代码，填入真实的值
```

「实例化在求值之前完成」正是 live binding 能成立的原因，也解释了为什么 ESM 的循环依赖会抛 TDZ 错误：

```js
// a.mjs
import { b } from './b.mjs';
export const a = 'a';
console.log(b);

// b.mjs
import { a } from './a.mjs';
export const b = 'b';
console.log(a);      // ReferenceError: Cannot access 'a' before initialization
```

## 3. CJS 与 ESM 互操作（Node 22.12+ 的新局面）

### 3.1 现状矩阵

| 场景 | 结果 |
|------|------|
| ESM 中 `import` CJS | ✅ 一直支持。CJS 的 `module.exports` 变成 default 导出；Node 会尝试静态分析出具名导出（cjs-module-lexer），但复杂动态导出可能分析不出来 |
| ESM 中 `await import()` CJS | ✅ 支持 |
| CJS 中 `await import()` ESM | ✅ 一直支持，但把调用方变成了异步 |
| **CJS 中 `require()` ESM** | ✅ **Node 20.19+ / 22.12+ 默认可用**（此前抛 `ERR_REQUIRE_ESM`），前提是目标模块图中**没有顶层 await** |

`require(esm)` 是近年生态里最重要的变化：包作者终于可以只发布 ESM，而不完全抛弃 CJS 用户。

```js
// Node 20.19+ / 22.12+
const mod = require('./esm-module.mjs');
// 返回 ES module namespace 对象；若 ESM 中显式定义了 "module.exports" 则返回它

console.log(process.features.require_module);  // true 表示当前实例支持
```

限制与排查：

```bash
# 目标模块图里有顶层 await 时会抛 ERR_REQUIRE_ASYNC_MODULE
# 用这个 flag 打印出到底是哪个模块用了顶层 await
node --experimental-print-required-tla app.js

# 需要退回旧行为时
node --no-experimental-require-module app.js
```

> 因为这个限制作用于**整个模块图**，给一个库加顶层 await 就等于对它的 CJS 使用者造成 breaking change。发布库时要慎用顶层 await。

### 3.2 双包（dual package）发布

用 `exports` 字段的条件导出，让 `require` 和 `import` 各拿各的产物：

```json
{
  "name": "my-lib",
  "type": "module",
  "main": "./dist/index.cjs",
  "exports": {
    ".": {
      "types": "./dist/index.d.ts",
      "module-sync": "./dist/index.js",
      "import": "./dist/index.js",
      "require": "./dist/index.cjs",
      "default": "./dist/index.js"
    },
    "./utils": "./dist/utils.js",
    "./package.json": "./package.json"
  }
}
```

几个要点：

1. `exports` 一旦声明，就**封闭了包的其他路径**——没列出来的文件外部无法 import，这是特性不是 bug（避免用户依赖内部实现）
2. 条件**从上到下匹配**，`types` 必须放第一位，`default` 必须放最后
3. `"module-sync"` 是配合 `require(esm)` 的新条件：支持 `require(esm)` 的 Node 会用它，让 CJS 和 ESM 加载到**同一份 ESM 产物**，从根本上避免双包问题
4. 记得导出 `./package.json`，很多工具会去读它

**双包危险（dual package hazard）**：同一个包的 CJS 和 ESM 两份产物被同时加载，形成两个独立实例，导致单例状态不共享、`instanceof` 判断失败。`module-sync` 条件正是为解决它而生。

### 3.3 TypeScript 与打包器的影响

- `tsconfig.json` 中 `"module": "nodenext"` 是当前写 Node 库最正确的选择，它会严格按 Node 的 CJS/ESM 规则做类型检查
- `esModuleInterop` 会在编译产物里注入 `__importDefault` 辅助函数，理解它有助于看懂 `import fs from 'fs'` 为何能工作
- Node 22.6+ 提供 `--experimental-strip-types`，Node 23.6+ 起默认可直接运行 `.ts`（仅擦除类型，不做转换，因此不支持 enum、namespace 等需要代码生成的语法）

## 4. 高频追问速答

**Q：为什么 CJS 是同步加载，ESM 是异步？**
CJS 诞生于服务端，模块都在本地磁盘，同步读代价可接受；ESM 要同时服务浏览器，网络加载必须异步。这也决定了 ESM 必须静态分析——浏览器要能提前发起并行请求。

**Q：ESM 的 tree shaking 为什么可行？**
`import` / `export` 是静态语句，打包器在不执行代码的前提下就能构建依赖图、判断哪些导出没被引用。CJS 的 `require` 可以出现在任意位置、参数还能是变量，静态分析无能为力。

**Q：`import()` 动态导入和 `require` 的区别？**
`import()` 返回 Promise，任何模块类型都能用，且支持按需/懒加载；`require` 同步返回，只在 CJS 中可用。在 CJS 里想加载带顶层 await 的 ESM，只能用 `await import()`。

**Q：怎么判断当前文件是 CJS 还是 ESM？**
看后缀（`.cjs` / `.mjs`）；`.js` 则看最近的 `package.json` 中的 `"type"` 字段，缺省为 `commonjs`。Node 20.10+ 还有 `--experimental-detect-module`（Node 22 起默认开启语法探测），能在无 `type` 声明时按语法自动判定。

**Q：`require` 一个不存在的模块会怎样？**
抛 `MODULE_NOT_FOUND`。可选依赖的正确写法是 try/catch 包住 `require`，不要用 `fs.existsSync` 去猜路径。

## 相关文档

| 文档 | 关系 |
|------|------|
| [async/await 与并发控制](async-await.md) | 顶层 await 与模块初始化 |
| [事件循环六阶段](event-loop.md) | 模块加载是同步阻塞事件循环的 |
| [Node.js 安全](security.md) | 依赖投毒、`node:` 前缀防劫持 |

## 参考资料

- [Node.js 官方文档 - Modules: CommonJS](https://nodejs.org/api/modules.html)
- [Node.js 官方文档 - Modules: ECMAScript modules](https://nodejs.org/api/esm.html)
- [Node.js 官方文档 - Packages: exports 字段](https://nodejs.org/api/packages.html#exports)
- [Node.js 22.12.0 发布说明 - require(esm) 默认启用](https://nodejs.org/en/blog/release/v22.12.0)
