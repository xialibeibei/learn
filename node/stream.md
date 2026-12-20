# Stream 流与背压（Backpressure）

> 流是 Node 最能体现「I/O 密集型语言」气质的模块，也是面试区分度最高的一块——大部分候选人只会 `pipe`，答不上**背压**是怎么回事。

## 1. 为什么需要流

```js
// 读 2GB 的文件
// ❌ 一次性读进内存：直接 OOM，且要等整个文件读完才能开始处理
const data = fs.readFileSync('huge.log');

// ✅ 流式：内存占用恒定（默认 64KB 缓冲），边读边处理
fs.createReadStream('huge.log').pipe(process.stdout);
```

两个收益：

| 收益 | 说明 |
|------|------|
| **空间效率** | 内存占用与文件大小无关，只与缓冲区大小有关 |
| **时间效率** | 拿到第一块数据就能开始处理，不必等全部就绪（首字节时间大幅降低） |

单个 `Buffer` 还有硬上限（`buffer.constants.MAX_LENGTH`，64 位平台上通常为数 GB），超过就根本读不进来。

## 2. 四种流类型

| 类型 | 基类 | 说明 | 例子 |
|------|------|------|------|
| **Readable** | `stream.Readable` | 数据来源 | `fs.createReadStream`、HTTP 的 `req` |
| **Writable** | `stream.Writable` | 数据去向 | `fs.createWriteStream`、HTTP 的 `res` |
| **Duplex** | `stream.Duplex` | 可读又可写，两端独立 | `net.Socket` |
| **Transform** | `stream.Transform` | 特殊的 Duplex，输出由输入转换而来 | `zlib.createGzip`、`crypto.createCipheriv` |

## 3. 可读流的两种模式

| 模式 | 触发方式 | 数据流动 |
|------|----------|----------|
| **paused（暂停）** | 默认状态 | 需要显式调用 `read()` 拉取 |
| **flowing（流动）** | 绑定 `data` 事件、调用 `pipe()` 或 `resume()` | 数据自动持续推送 |

```js
// flowing 模式：数据主动推过来
readable.on('data', (chunk) => process(chunk));

// paused 模式：自己控制拉取节奏
readable.on('readable', () => {
  let chunk;
  while ((chunk = readable.read()) !== null) {
    process(chunk);
  }
});
```

**常见坑**：一旦绑定了 `data` 事件，流就开始流动。如果此时消费逻辑是异步的，数据会源源不断堆进内存：

```js
// ❌ data 事件回调是同步执行的，await 不会让流暂停，内存会被打爆
readable.on('data', async (chunk) => {
  await saveToDb(chunk);
});

// ✅ 方式一：手动暂停/恢复
readable.on('data', async (chunk) => {
  readable.pause();
  await saveToDb(chunk);
  readable.resume();
});

// ✅ 方式二（推荐）：用 for await，天然串行且自动处理背压
for await (const chunk of readable) {
  await saveToDb(chunk);
}
```

## 4. 背压（Backpressure）

### 4.1 什么是背压

生产者（读）比消费者（写）快时，多出来的数据会堆在 Writable 的内部缓冲区里。如果不加控制，内存会持续增长直到 OOM。

**背压就是下游反向告诉上游「我处理不过来了，先别发」的机制。**

```
读快 ────────►  [内部缓冲区]  ────────►  写慢
100MB/s          highWaterMark            10MB/s
                  超了就返回 false
                        │
                        └── 上游 pause，等 'drain' 事件再 resume
```

### 4.2 手动处理背压

`writable.write()` 的**返回值**是核心信号：

```js
function writeData(writable, chunk, callback) {
  const canContinue = writable.write(chunk);

  if (!canContinue) {
    // 缓冲区已超过 highWaterMark，等排空后再继续
    writable.once('drain', callback);
  } else {
    process.nextTick(callback);
  }
}
```

| 返回值 | 含义 | 应该做什么 |
|--------|------|-----------|
| `true` | 缓冲区未满 | 可以继续写 |
| `false` | 缓冲区已超过 `highWaterMark` | **停止写入**，等待 `drain` 事件 |

> `write()` 返回 `false` 并不代表数据丢了——数据还是会被缓冲。它只是一个「请减速」的建议。**忽略它，代码依然能跑，但会在大数据量下 OOM**，这是线上很典型的隐患。

`highWaterMark` 默认值：

| 流类型 | 默认 highWaterMark |
|--------|--------------------|
| Readable / Writable（Buffer 模式） | 64 KB（Node 22 起，此前为 16 KB） |
| 对象模式（`objectMode: true`） | 16 个对象 |

### 4.3 pipe 自动处理背压

```js
readable.pipe(writable);
```

`pipe` 内部就是上面那套逻辑：监听 `write()` 返回值，`false` 时 `pause()` 上游，`drain` 时 `resume()`。**这是必须用 pipe 而不是手写 `on('data')` + `write()` 的核心原因。**

## 5. pipe 的致命缺陷与 pipeline

### 5.1 pipe 不会自动清理

```js
// ❌ 如果 writable 出错，readable 不会被销毁，文件描述符泄漏
readable.pipe(writable);
```

`pipe` 只在正常结束时处理 `end`，遇到错误时**不会销毁另一端**。长期运行的服务里，这会累积成 fd 泄漏（表现为 `EMFILE: too many open files`）。

### 5.2 用 pipeline 替代

```js
const { pipeline } = require('node:stream/promises');

try {
  await pipeline(
    fs.createReadStream('input.txt'),
    zlib.createGzip(),
    fs.createWriteStream('output.txt.gz')
  );
  console.log('压缩完成');
} catch (err) {
  console.error('管道失败：', err);   // 任一环节出错都能在这里捕获，且所有流都已被销毁
}
```

| 对比 | `pipe` | `pipeline` |
|------|--------|------------|
| 背压 | ✅ 自动 | ✅ 自动 |
| 错误传播 | ❌ 需要给每个流单独绑 `error` | ✅ 统一捕获 |
| 资源清理 | ❌ 出错时会泄漏 | ✅ 自动 `destroy` 全部流 |
| Promise 支持 | ❌ | ✅ `stream/promises` |
| 中断支持 | ❌ | ✅ 支持 `AbortSignal` |

**结论：生产代码一律用 `pipeline`。**

```js
// 支持取消
const ac = new AbortController();
setTimeout(() => ac.abort(), 5000);

await pipeline(src, transform, dest, { signal: ac.signal });
```

## 6. 自定义流

### 6.1 Readable

```js
const { Readable } = require('node:stream');

class CounterStream extends Readable {
  constructor(max, options) {
    super(options);
    this.max = max;
    this.index = 0;
  }

  // 消费者需要数据时被调用；push(null) 表示流结束
  _read() {
    if (this.index >= this.max) return this.push(null);
    this.push(String(this.index++) + '\n');
  }
}

new CounterStream(5).pipe(process.stdout);
```

更简单的写法是用 `Readable.from` 把可迭代对象转成流：

```js
async function* generate() {
  for (let i = 0; i < 5; i++) {
    yield `${i}\n`;
    await sleep(100);
  }
}

Readable.from(generate()).pipe(process.stdout);
```

### 6.2 Writable

```js
const { Writable } = require('node:stream');

class BatchWriter extends Writable {
  constructor(options) {
    super({ ...options, objectMode: true });
    this.batch = [];
  }

  // 每写入一条被调用一次；必须调 callback，否则流会卡住
  _write(chunk, encoding, callback) {
    this.batch.push(chunk);
    if (this.batch.length < 100) return callback();

    // 攒够 100 条批量落库，回调延后到写入完成，天然形成背压
    const rows = this.batch;
    this.batch = [];
    db.insertMany(rows).then(() => callback(), callback);
  }

  // 流结束时冲刷剩余数据
  _final(callback) {
    if (this.batch.length === 0) return callback();
    db.insertMany(this.batch).then(() => callback(), callback);
  }
}
```

> `_write` 中**不调 `callback` 是最常见的流卡死原因**。callback 就是「我处理完了，可以给我下一块」的信号。

### 6.3 Transform

```js
const { Transform } = require('node:stream');

// 把 JSON Lines 转成对象流
const parseJsonLines = new Transform({
  readableObjectMode: true,
  transform(chunk, encoding, callback) {
    this.buffer = (this.buffer || '') + chunk.toString();
    const lines = this.buffer.split('\n');
    this.buffer = lines.pop();          // 最后一段可能不完整，留到下次

    for (const line of lines) {
      if (!line.trim()) continue;
      try {
        this.push(JSON.parse(line));
      } catch (err) {
        return callback(err);
      }
    }
    callback();
  },
  flush(callback) {
    if (this.buffer?.trim()) this.push(JSON.parse(this.buffer));
    callback();
  },
});
```

这里体现了流处理的一个通用要点：**chunk 边界与业务边界不一致**。网络/文件分块是按字节切的，不会照顾你的行、JSON 对象或协议帧，必须自己做缓冲和拼接。二进制协议的同类问题见 [Buffer 与粘包处理](buffer.md#7-tcp-粘包与拆包)。

## 7. 实战片段

### 7.1 大文件逐行处理

```js
const readline = require('node:readline');

const rl = readline.createInterface({
  input: fs.createReadStream('access.log'),
  crlfDelay: Infinity,     // 正确处理 \r\n
});

let count = 0;
for await (const line of rl) {
  if (line.includes('ERROR')) count++;
}
```

### 7.2 HTTP 流式下载与转发

```js
// 边下载边落盘，不占用大内存
const res = await fetch(url);
await pipeline(res.body, fs.createWriteStream('file.zip'));

// 代理转发：不要 await res.text() 再返回
app.get('/proxy', async (req, reply) => {
  const upstream = await fetch(target);
  return reply.send(upstream.body);
});
```

### 7.3 边压缩边响应

```js
http.createServer((req, res) => {
  res.writeHead(200, { 'Content-Encoding': 'gzip', 'Content-Type': 'application/json' });

  pipeline(
    Readable.from(generateLargeJson()),
    zlib.createGzip(),
    res,
    (err) => { if (err) console.error('响应失败', err); }
  );
}).listen(3000);
```

### 7.4 Web Streams 互转

Node 18+ 内置 Web Streams（`fetch` 的 `body` 就是 `ReadableStream`），两套 API 可互转：

```js
const { Readable } = require('node:stream');

const nodeStream = Readable.fromWeb(webReadableStream);
const webStream = Readable.toWeb(nodeReadableStream);
```

## 8. 常见坑清单

| 坑 | 后果 | 正确做法 |
|----|------|----------|
| 用 `pipe` 不处理 error | fd 泄漏、进程崩溃 | 用 `pipeline` |
| 忽略 `write()` 返回值 | 内存暴涨 OOM | 处理背压或用 `pipeline` |
| `data` 回调里做异步操作 | 数据堆积 | 用 `for await...of` |
| `_write` 里忘了调 `callback` | 流永久卡住 | 所有分支都要调 |
| 假设 chunk 边界等于业务边界 | 中文乱码、JSON 解析失败 | 自行缓冲拼接 / `StringDecoder` |
| 同一个可读流 pipe 给多个目标 | 数据按最慢的走，或部分丢失 | 用 `PassThrough` 复制，或改造成 tee |
| 流结束后继续 `write` | `ERR_STREAM_WRITE_AFTER_END` | 检查 `writable.writableEnded` |

## 9. 高频追问速答

**Q：`highWaterMark` 调大一点是不是更快？**
调大能减少切换次数，吞吐略升，但内存占用线性上升，且**削弱背压的灵敏度**。默认值对绝大多数场景已经够用，调整前先压测。

**Q：`pipe` 的返回值是什么？**
返回**目标流**，这样才能链式：`a.pipe(b).pipe(c)`。也正因为返回的是目标流，`a.pipe(b)` 之后拿不到 a 的错误——又一个该用 `pipeline` 的理由。

**Q：`stream.finished` 有什么用？**
判断流是否真正结束（正常结束、出错或提前关闭都会回调），比自己监听 `end` / `close` / `error` 三个事件可靠。`pipeline` 内部就用了它。

**Q：对象模式（objectMode）是什么？**
默认流只能传 `Buffer` / `string`。开启 `objectMode` 后可以传任意 JS 对象，`highWaterMark` 的单位从字节变成个数。做数据 ETL 管道时常用。

**Q：Node 流和 Web Streams 什么关系？**
两套独立 API：Node Streams 是历史实现，功能更全；Web Streams 是标准 API，跨运行时（浏览器、Deno、Workers）通用。Node 18+ 两者都支持并可互转，写跨端库时优先 Web Streams。

## 相关文档

| 文档 | 关系 |
|------|------|
| [Buffer 与二进制处理](buffer.md) | 流里的数据块是什么 |
| [事件循环六阶段](event-loop.md) | 流式处理为什么不阻塞事件循环 |
| [async/await 与并发控制](async-await.md) | `for await...of` 与异步迭代器 |
| [性能分析与线上排查](performance.md) | 内存暴涨时如何确认是不是背压问题 |

## 参考资料

- [Node.js 官方文档 - Stream](https://nodejs.org/api/stream.html)
- [Node.js 官方文档 - Backpressuring in Streams](https://nodejs.org/en/learn/modules/backpressuring-in-streams)
- [Node.js 官方文档 - stream/promises](https://nodejs.org/api/stream.html#streams-promises-api)
