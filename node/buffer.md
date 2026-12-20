# Buffer 与二进制数据处理

> Buffer 是 Node 处理二进制的基础类型。面试常考三点：**内存从哪来**（堆外 + 内存池）、**为什么 `allocUnsafe` 不安全**、**多字节字符被切断怎么办**。

## 1. Buffer 是什么

Buffer 是一块**固定长度的、V8 堆外的原始内存区域**，用于表示二进制数据。JS 早期没有二进制类型，Node 为了处理 TCP 流和文件系统而设计了它。

```js
const buf = Buffer.from('中文', 'utf8');
console.log(buf);              // <Buffer e4 b8 ad e6 96 87>
console.log(buf.length);       // 6（字节数，不是字符数！）
console.log('中文'.length);     // 2（字符数）
```

### 与 TypedArray 的关系

```
ArrayBuffer（原始内存块）
    └── TypedArray 视图（Uint8Array / Int32Array / Float64Array ...）
            └── Buffer extends Uint8Array（Node 扩展了编码转换等方法）
```

```js
const buf = Buffer.from([1, 2, 3]);
console.log(buf instanceof Uint8Array);   // true

// 与 TypedArray 互转
const u8 = new Uint8Array(buf.buffer, buf.byteOffset, buf.length);   // 共享内存，零拷贝
const copy = Uint8Array.from(buf);                                    // 拷贝
```

> ⚠️ 陷阱：`buf.buffer` 返回的是底层 `ArrayBuffer`，由于内存池的存在，它**往往比 buf 本身大得多**，直接用会读到别人的数据。必须带上 `byteOffset` 和 `length`。

## 2. 创建 Buffer 的三种方式

| API | 是否归零 | 是否用内存池 | 性能 | 安全性 |
|-----|----------|--------------|------|--------|
| `Buffer.alloc(size)` | ✅ 全部填 0 | ❌ 独立分配 | 较慢 | 安全 |
| `Buffer.allocUnsafe(size)` | ❌ 内容是内存中的**旧数据** | ✅ size < 4KB 时走池 | 最快 | **有泄露风险** |
| `Buffer.allocUnsafeSlow(size)` | ❌ | ❌ 独立分配 | 快 | 有泄露风险 |
| `Buffer.from(...)` | — | ✅ 小数据走池 | 快 | 安全（内容来自入参） |

```js
// allocUnsafe 可能读到进程内的历史数据（旧的密码、token、其他请求的报文）
const buf = Buffer.allocUnsafe(1024);
console.log(buf.toString('utf8'));   // 可能出现意料之外的内容

// 用 allocUnsafe 的正确姿势：确保完整覆盖后再使用
const buf2 = Buffer.allocUnsafe(1024);
buf2.fill(0);                        // 或者确保后续写满整个 buffer
```

> `new Buffer()` 构造函数已废弃（Node 6 起），它的行为随入参类型而变（数字 → 未初始化内存，字符串 → 编码内容），历史上造成过真实的信息泄露漏洞。新代码一律用 `alloc` / `from`。

## 3. 内存池机制

Node 预分配了一块 **8KB** 的内存池（`Buffer.poolSize`），用于加速小 Buffer 的创建：

```js
console.log(Buffer.poolSize);   // 8192
```

分配逻辑：

```
请求 size 字节
├─ size < Buffer.poolSize >>> 1（即 4KB）
│   ├─ 当前池剩余空间够 → 从池中切一段，移动偏移量（几乎零成本）
│   └─ 不够 → 重新分配一块 8KB 池，再切
└─ size >= 4KB → 直接向系统申请独立内存
```

带来的重要后果：**多个小 Buffer 可能共享同一个 `ArrayBuffer`**。

```js
const a = Buffer.allocUnsafe(10);
const b = Buffer.allocUnsafe(10);
console.log(a.buffer === b.buffer);       // 很可能是 true
console.log(a.buffer.byteLength);          // 8192
```

这就是「不要直接用 `buf.buffer`」的原因，也解释了一类内存问题：**持有一个 10 字节的小 Buffer，可能导致整块 8KB 池无法释放**。长期缓存大量小 Buffer 时，用 `Buffer.from(buf)` 复制一份到独立内存更划算。

## 4. Buffer 与 V8 堆的关系

| 内存区域 | 存放内容 | 受什么限制 |
|----------|----------|------------|
| **V8 堆（heap）** | JS 对象、字符串、闭包 | `--max-old-space-size`（默认约 4GB） |
| **堆外（external / off-heap）** | Buffer 的实际数据、`ArrayBuffer` | 系统内存 / 容器 memory limit |

```js
const usage = process.memoryUsage();
// {
//   rss: 常驻内存总量,
//   heapTotal / heapUsed: V8 堆,
//   external: 绑定到 V8 的 C++ 对象内存（含 Buffer）,
//   arrayBuffers: ArrayBuffer 和 SharedArrayBuffer 占用
// }
```

两个实践结论：

1. **大量 Buffer 导致的内存增长，在堆快照里看不见**，要看 `external` / `arrayBuffers` 和 RSS。排查方法见 [V8 内存与 GC](memory-gc.md)
2. Buffer 数据虽在堆外，但它的**回收依赖 V8 GC 回收那个 JS 包装对象**。堆压力小的时候 GC 不积极，可能出现「堆很空但 RSS 很高」的现象

## 5. 编码与转换

```js
const buf = Buffer.from('hello');

buf.toString('utf8');        // hello
buf.toString('hex');         // 68656c6c6f
buf.toString('base64');      // aGVsbG8=
buf.toString('base64url');   // URL 安全的 base64（Node 15+）
```

| 编码 | 说明 |
|------|------|
| `utf8` | 默认，变长 1~4 字节 |
| `utf16le` / `ucs2` | 每字符 2 或 4 字节 |
| `latin1` / `binary` | 单字节，0~255 与字符一一对应，不会丢字节 |
| `ascii` | 单字节，**高位会被丢弃**，二进制数据会被破坏 |
| `hex` | 每字节两个十六进制字符 |
| `base64` / `base64url` | 体积增大约 33% |

> 需要「把任意二进制无损地当字符串传」时用 `latin1`，不要用 `ascii`。

## 6. 多字节字符被截断（高频考点）

```js
const buf = Buffer.from('中文');            // <Buffer e4 b8 ad e6 96 87>

console.log(buf.subarray(0, 4).toString()); // '中\ufffd' —— 后半个字符成了乱码
```

流式读取时 chunk 边界随机，中文/emoji 被切成两半是必然会遇到的问题。用 `StringDecoder` 解决——它会把不完整的字节序列**暂存到下一次**：

```js
const { StringDecoder } = require('node:string_decoder');
const decoder = new StringDecoder('utf8');

for await (const chunk of readable) {
  process.stdout.write(decoder.write(chunk));   // 不完整的多字节字符会被缓存
}
process.stdout.write(decoder.end());            // 冲刷残留
```

更省事的做法是给可读流设置编码，内部就是用 `StringDecoder`：

```js
readable.setEncoding('utf8');    // chunk 直接是正确的 string
```

## 7. TCP 粘包与拆包

TCP 是**字节流**协议，没有消息边界。发送方的两次 `write` 可能被合并成一个包收到（粘包），一次 `write` 也可能被拆成多个包（拆包）。

三种常见解决方案：

| 方案 | 说明 | 例子 |
|------|------|------|
| **固定长度** | 每条消息定长，不足补齐 | 简单但浪费 |
| **分隔符** | 用 `\n` 或 `\r\n` 分隔 | Redis RESP、HTTP 头部 |
| **长度前缀** | 头部若干字节表示 body 长度 | 最常用，二进制协议标配 |

长度前缀协议的解析实现：

```js
/**
 * 处理 TCP 粘包：4 字节大端长度前缀 + 变长 body
 *
 * 主要流程：
 * 1. 把新到的 chunk 追加到缓冲区
 * 2. 循环解析：先确认头部够 4 字节，再确认 body 是否完整
 * 3. 完整的一帧交给业务处理，并从缓冲区裁掉
 * 4. 不完整则留在缓冲区，等待后续数据
 */
function createFrameParser(onMessage) {
  let buffer = Buffer.alloc(0);

  return function onData(chunk) {
    // 1. 追加
    buffer = Buffer.concat([buffer, chunk]);

    // 2. 可能一次收到多帧，循环处理
    while (buffer.length >= 4) {
      const bodyLength = buffer.readUInt32BE(0);

      if (buffer.length < 4 + bodyLength) break;      // 4. 半包，等下次

      // 3. 完整一帧
      const body = buffer.subarray(4, 4 + bodyLength);
      onMessage(body);
      buffer = buffer.subarray(4 + bodyLength);       // 裁掉已消费部分
    }
  };
}

socket.on('data', createFrameParser((body) => {
  console.log('收到完整消息：', body.toString());
}));
```

> 生产实现还要加**最大帧长校验**，否则伪造一个超大长度前缀就能让服务端无限缓冲，直接 OOM——这是一个真实的 DoS 攻击面，见 [Node.js 安全](security.md)。

## 8. 常用操作与性能建议

### 8.1 subarray vs slice

```js
const buf = Buffer.from('hello world');

const sub = buf.subarray(0, 5);   // 共享底层内存，零拷贝
sub[0] = 0x48;
console.log(buf.toString());      // 'Hello world' —— 原 buffer 被改了！

const copy = Buffer.from(buf.subarray(0, 5));   // 需要独立副本时显式复制
```

`buf.slice()` 是 `subarray` 的别名（**不是**数组那种拷贝语义），已被标记废弃，新代码用 `subarray`。

### 8.2 拼接

```js
// ❌ 循环中反复 concat，每次都重新分配 + 全量拷贝，O(n²)
let result = Buffer.alloc(0);
for (const chunk of chunks) result = Buffer.concat([result, chunk]);

// ✅ 先收集，最后一次性 concat；传入 totalLength 可省掉一次长度计算
const result = Buffer.concat(chunks, totalLength);
```

### 8.3 数值读写

```js
const buf = Buffer.alloc(8);
buf.writeUInt32BE(0x12345678, 0);   // 大端（网络字节序）
buf.writeUInt32LE(0x12345678, 4);   // 小端
buf.readBigUInt64BE(0);             // 64 位整数用 BigInt 版本
```

### 8.4 时序安全比较

比较 token、签名时用 `timingSafeEqual`，避免通过响应时间差异被逐字节猜解：

```js
const crypto = require('node:crypto');

// 长度不等会直接抛错，需要先判断
function safeCompare(a, b) {
  if (a.length !== b.length) return false;
  return crypto.timingSafeEqual(a, b);
}
```

## 9. 高频追问速答

**Q：Buffer 为什么不放在 V8 堆里？**
① V8 堆有大小上限，处理大文件/大流会撑爆；② 堆内对象会被 GC 移动（compaction），而 I/O 操作需要稳定的内存地址；③ 避免大块二进制数据频繁进出 GC，加剧停顿。

**Q：`Buffer.allocUnsafe` 快在哪？**
省掉了「填零」这一步（大块内存填零是有成本的），且小于 4KB 时直接从预分配池里切，不需要向系统申请内存。

**Q：Buffer 会造成内存泄漏吗？**
会，而且比普通对象更隐蔽：数据在堆外，堆快照里看不到。典型场景是把大量 Buffer 存进全局 Map 做缓存却不设上限。监控 `process.memoryUsage().external` 和 RSS 能发现。

**Q：`buf.length` 能改吗？**
不能，Buffer 长度固定。需要「扩容」只能新建一个更大的再复制。

**Q：怎么把 Buffer 传给另一个线程而不拷贝？**
用 `SharedArrayBuffer`，或者 `postMessage` 时把 `ArrayBuffer` 放进 `transferList` 转移所有权。见 [worker_threads](worker-threads.md#42-转移所有权transferlist)。

## 相关文档

| 文档 | 关系 |
|------|------|
| [Stream 流与背压](stream.md) | 流中的 chunk 就是 Buffer |
| [worker_threads 多线程](worker-threads.md) | ArrayBuffer 的转移与共享 |
| [V8 内存与 GC](memory-gc.md) | 堆内与堆外内存的区别 |
| [Node.js 安全](security.md) | allocUnsafe 信息泄露、超大帧 DoS |

## 参考资料

- [Node.js 官方文档 - Buffer](https://nodejs.org/api/buffer.html)
- [Node.js 官方文档 - String Decoder](https://nodejs.org/api/string_decoder.html)
- [MDN - TypedArray](https://developer.mozilla.org/zh-CN/docs/Web/JavaScript/Reference/Global_Objects/TypedArray)
