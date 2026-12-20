# Redis Stream 消息队列

## 1. 适用场景

| 场景 | 说明 |
|------|------|
| 异步解耦 | 下单后发短信、积分、库存同步等后置任务 |
| 削峰填谷 | 峰值写入 Stream，消费者按自身能力拉取 |
| 多消费者协作 | 同一消费组内负载均衡，一条消息只被组内一个消费者处理 |
| 多订阅方独立消费 | 多个消费组各自维护进度，互不影响 |
| 可回溯处理 | 按消息 ID 重放、补消费 |

> Redis Stream（5.0+）是 Redis 原生的**可持久、可消费组、可 ACK** 的日志型结构。生产异步链路优先用 Stream，不要用裸 Pub/Sub。

## 2. 和其他方案对比

| 方案 | 持久化 | 消费组 | ACK / 重试 | 适合 |
|------|--------|--------|------------|------|
| List（`LPUSH`/`BRPOP`） | 有（依赖 RDB/AOF） | 无 | 弱（取出即丢失风险） | 极简单队列、可丢 |
| List（`LMOVE`/`BLMOVE` 备份队列） | 有 | 无 | 中（可人工重投） | 单消费者可靠队列 |
| Pub/Sub | **无** | 无 | 无 | 在线广播、状态通知 |
| **Stream** | 有 | 有 | 有（PEL + ACK） | 多数 Redis 内异步任务 |
| Kafka / RocketMQ | 强 | 强 | 强 | 超大吞吐、长期存、复杂路由 |

选型建议：

1. 已有 Redis、吞吐中等、要可靠异步 → **Stream**
2. 只是「在线的人听一下」→ Pub/Sub
3. 日千万级+、要长期存盘与多机房 → 上专业 MQ

### 2.1 List 也能做「不丢」队列

常见说法「List 的 `BRPOP` 取出即消失，消费者崩溃就丢消息」只说对了一半——那是**朴素用法**的缺陷。Redis 提供了可靠队列模式：用 `LMOVE` / `BLMOVE`（Redis 6.2 起；旧版对应 `RPOPLPUSH` / `BRPOPLPUSH`）把消息**原子地**从待处理队列移到「处理中」队列：

```bash
# 原子取出并备份：从 q:task 右端弹出，压入 q:task:processing 左端
BLMOVE q:task q:task:processing RIGHT LEFT 5

# 业务处理成功后，从备份队列删除
LREM q:task:processing 1 "<message>"

# 巡检：把 q:task:processing 中滞留过久的消息重新投回 q:task
```

这样即使消费者在处理中崩溃，消息仍留在 `q:task:processing`，可由巡检重投。

但即便如此，List 相比 Stream 仍缺三样东西：

| 缺失 | 影响 |
|------|------|
| **消费组** | 无法「一条消息只被组内一个消费者处理」+「多个组独立消费」；多组订阅要自己复制多份队列 |
| **内建 PEL 与 idle 时间** | 没有 `XPENDING` 那样的「谁持有、多久没处理」视图，超时重投要自己实现并自己记时间戳 |
| **消息不可回溯** | 消费完即删除，无法按 ID 重放；Stream 是日志结构，历史消息可重读 |

所以结论仍是：**多消费者协作、需要重试可观测性时用 Stream；只有单消费者且逻辑极简时，`BLMOVE` 版 List 够用且更省内存。**

## 3. 核心概念

```mermaid
flowchart LR
    P[生产者 XADD] --> S[Stream 消息日志]
    S --> G1[消费组 g1]
    S --> G2[消费组 g2]
    G1 --> C1[consumer-1]
    G1 --> C2[consumer-2]
    C1 --> PEL[Pending Entries List]
    C2 --> PEL
    PEL -->|XACK| Done[消费完成]
```

| 概念 | 说明 |
|------|------|
| Stream | 追加写的消息日志，类似轻量 Kafka topic 分区 |
| Message ID | 形如 `1526919030474-0`（毫秒时间戳-序列号）；可用 `*` 让服务器生成 |
| Consumer Group | 消费组；组内负载均衡，组间独立进度 |
| last_delivered_id | 组内「已发放到消费者」的最大 ID |
| PEL | Pending Entries List，已读未 ACK 的消息清单 |
| ACK | 确认处理完成，从 PEL 移除 |

## 4. 生产者：`XADD`

### 4.1 写入：[xadd](#41-写入xadd)

调用链：[xadd](#41-写入xadd) → `XADD` → 返回 message ID

```bash
# 自动生成 ID
XADD orders:stream * order_id 1001 event paid amount 99

# 指定 ID（一般不用，除非迁移/重放）
XADD orders:stream 1710000000000-0 order_id 1001 event paid

# 限制长度，近似裁剪（~ 表示允许高效近似）
XADD orders:stream MAXLEN ~ 10000 * order_id 1001 event paid
```

| 参数 | 说明 |
|------|------|
| `*` | 由 Redis 生成 ID，保证同毫秒内递增 |
| field-value | 消息体是一组 kv，不是单一 blob（也可只放一个 `payload` 字段） |
| `MAXLEN ~ N` | 控制 Stream 长度，防止变成大 Key（见 [大 Key](bigkey.md)） |

伪代码：

```go
func Publish(rdb *redis.Client, stream string, values map[string]interface{}) (string, error) {
    return rdb.XAdd(ctx, &redis.XAddArgs{
        Stream: stream,
        MaxLen: 10000,
        Approx: true, // MAXLEN ~
        Values: values,
    }).Result()
}
```

## 5. 消费组初始化：`XGROUP CREATE`

### 5.1 创建组：[createGroup](#51-创建组creategroup)

调用链：[createGroup](#51-创建组creategroup) → `XGROUP CREATE` → 从 `$` 或 `0` 开始

```bash
# 从尾部开始，只消费创建组之后的新消息（常见）
XGROUP CREATE orders:stream cg:order $ MKSTREAM

# 从头部开始，消费历史全部消息
XGROUP CREATE orders:stream cg:order 0 MKSTREAM
```

| 参数 | 含义 |
|------|------|
| `$` | 当前最后一条之后，相当于「只吃新消息」 |
| `0` | 从第一条开始 |
| `MKSTREAM` | Stream 不存在时自动创建 |

组已存在会报 `BUSYGROUP`，业务侧可忽略或判断后跳过。

## 6. 消费者：`XREADGROUP`

### 6.1 拉取新消息：[readGroup](#61-拉取新消息readgroup)

调用链：[readGroup](#61-拉取新消息readgroup) → `XREADGROUP GROUP ... >` → 处理业务 → [ack](#71-确认ack)

```bash
# > 表示只取从未投递给本组的新消息
XREADGROUP GROUP cg:order consumer-1 COUNT 10 BLOCK 5000 STREAMS orders:stream >
```

| 参数 | 含义 |
|------|------|
| `GROUP` | 消费组名 + 消费者名 |
| `COUNT` | 单次最多条数 |
| `BLOCK` | 阻塞毫秒；无消息则等待 |
| `>` | 只读新消息 |
| `0` 或具体 ID | 读自己 PEL 里未 ACK 的（用于重启恢复） |

**投递语义：至少一次（at-least-once）。** 处理完必须 ACK；若不 ACK，消息留在 PEL，可被认领重试。

### 6.2 重启后先捞 PEL

进程重启后，应先处理自己未 ACK 的消息，再拉新消息：

```bash
# 读取自己的 pending
XREADGROUP GROUP cg:order consumer-1 COUNT 10 STREAMS orders:stream 0
# 再拉新消息
XREADGROUP GROUP cg:order consumer-1 COUNT 10 BLOCK 5000 STREAMS orders:stream >
```

## 7. 确认与积压

### 7.1 确认：[ack](#71-确认ack)

调用链：业务成功 → [ack](#71-确认ack) → `XACK` → 离开 PEL

```bash
XACK orders:stream cg:order 1710000000000-0
```

只在**业务成功**后 ACK。若先 ACK 再处理，崩溃会丢消息。

### 7.2 查看积压：`XPENDING` / `XINFO`

```bash
# 组内 pending 概览
XPENDING orders:stream cg:order

# 详细 pending（可看 idle 时长）
XPENDING orders:stream cg:order - + 20

# Stream / 组信息
XINFO STREAM orders:stream
XINFO GROUPS orders:stream
XINFO CONSUMERS orders:stream cg:order
```

关注指标：

| 指标 | 来源 | 含义 | 版本 |
|------|------|------|------|
| `pending` | `XPENDING` / `XINFO GROUPS` | 未 ACK 数量 | 5.0+ |
| `idle` | `XPENDING ... - + N` | pending 消息闲置多久未处理（毫秒） | 5.0+ |
| `lag` | `XINFO GROUPS` | 组还差多少条没投递（落后最新消息的条数） | **7.0+** |
| `entries-read` | `XINFO GROUPS` | 该组已读取的条目数 | **7.0+** |

> `lag` 与 `entries-read` 是 **Redis 7.0** 新增字段，6.x 的 `XINFO GROUPS` 里**没有**，监控脚本直接取会拿到空值。
>
> 6.x 下只能估算：用 `XINFO STREAM` 的 `last-generated-id` 与 `XINFO GROUPS` 的 `last-delivered-id` 相减（按毫秒时间戳部分算时间差），或退而监控 `pending` 数量与 `idle` 时长。
>
> 另外 `lag` 在 Stream 被 `XTRIM`/`XDEL` 裁剪过之后可能变成 `nil`（Redis 无法精确计算），需要脚本容错。

## 8. 死信与转让：`XCLAIM` / `XAUTOCLAIM`

消费者宕机后，消息会一直停在其 PEL。其他消费者可认领：

### 8.1 认领超时消息：[claim](#81-认领超时消息claim)

调用链：巡检 → `XPENDING` 找 idle 过长 → [claim](#81-认领超时消息claim) → 重新处理 → [ack](#71-确认ack)

```bash
# 把 idle >= 60000ms 的消息转给 consumer-2
XCLAIM orders:stream cg:order consumer-2 60000 1710000000000-0

# Redis 6.2+ 推荐自动认领
XAUTOCLAIM orders:stream cg:order consumer-2 60000 0-0 COUNT 10
```

工程建议：

1. 单独跑 claim 循环，或在消费循环中间歇执行 `XAUTOCLAIM`
2. 认领后业务必须**幂等**（至少一次会重复投递）
3. 同一消息认领多次仍失败 → 写入死信 Stream / DB，并 `XACK` 原消息，避免永久堵塞

死信示例：

```bash
XADD orders:stream:dlq MAXLEN ~ 1000 * origin_id 1710000000000-0 reason retry_exceeded payload {...}
XACK orders:stream cg:order 1710000000000-0
```

## 9. 裁剪与长度控制：`XTRIM`

```bash
# 近似保留最近 10000 条（高效）
XTRIM orders:stream MAXLEN ~ 10000

# 精确保留（更慢）
XTRIM orders:stream MAXLEN 10000

# 按最小 ID 裁剪（Redis 6.2+）
XTRIM orders:stream MINID ~ 1710000000000-0
```

也可在 [xadd](#41-写入xadd) 时带 `MAXLEN ~`，边写边裁。

> Stream 过长 = 大 Key：内存涨、主从同步变重、RDB/AOF 体积上升。命令层面要区分快慢：`XINFO STREAM`、`XLEN`、`XADD` 都是 O(1) 不受长度影响；真正会变慢的是**全量遍历类**操作——`XRANGE key - +`（O(N)）、`XINFO STREAM FULL`（会遍历所有 PEL 条目）、以及精确裁剪 `XTRIM MAXLEN`（不带 `~`）。异步队列务必设上限或按时间裁剪。

## 10. 完整消费流程

```mermaid
sequenceDiagram
    participant P as 生产者
    participant S as Stream
    participant C as 消费者
    participant B as 业务

    P->>S: XADD MAXLEN ~ N
    C->>S: XGROUP CREATE（一次性）
    loop 消费循环
        C->>S: XREADGROUP ... 0（捞自己 PEL）
        C->>S: XREADGROUP ... >（拉新消息）
        C->>B: 幂等处理
        alt 成功
            C->>S: XACK
        else 可重试失败
            C->>C: 不 ACK，等待 XAUTOCLAIM
        else 不可恢复
            C->>S: XADD 死信
            C->>S: XACK 原消息
        end
        C->>S: 间歇 XAUTOCLAIM
    end
```

## 11. 幂等与可靠性

| 点 | 建议 |
|----|------|
| 投递语义 | Stream 消费组 = **至少一次**，必做幂等 |
| 幂等键 | 用业务单号 / message ID 做去重（可用 Redis `SET NX EX`，见限流/锁同类手法） |
| ACK 时机 | 业务成功后再 ACK |
| 持久化 | 关键队列打开 AOF（`appendfsync everysec` 或更严），见 [持久化](persistence.md) |
| 主从切换 | 可能丢少量未同步数据；极端强可靠仍应上专业 MQ 或 DB 事务发件箱 |
| 事务发件箱 | 业务写 DB 与「投递意图」同事务，再异步 `XADD`，避免「DB 成功但消息没发」 |

## 12. 常见坑

### 12.1 用 Pub/Sub 当任务队列

订阅者不在线就丢消息；无 ACK、无积压可见性。任务队列用 Stream。

### 12.2 创建组用错起始 ID

用 `$` 会跳过历史；需要补数据时应 `XGROUP CREATE ... 0` 或 `XGROUP SETID`。

### 12.3 只 `XREAD` 不用消费组

`XREAD` 适合简易广播/单消费者；多实例会**重复消费同一条**。多实例协作必须用消费组。

### 12.4 不 ACK 也不 Claim

PEL 无限增长，消费者假死，lag 飙升。必须有超时认领 + 死信策略。

### 12.5 无 `MAXLEN` / `XTRIM`

Stream 变大 Key，拖垮内存与运维。

### 12.6 消费者名乱飘

每次随机 consumer 名会导致大量僵尸消费者条目。应用内使用稳定名称（如 `hostname-podip`）。定期 `XGROUP DELCONSUMER` 清理闲置消费者。

## 13. 工程落地清单

| 项 | 建议 |
|----|------|
| key 命名 | `{biz}:stream`，死信 `{biz}:stream:dlq` |
| 消息体 | 字段保持精简；大 payload 放对象存储，Stream 只放引用 |
| 批量 | `COUNT` 适中（如 10~50），平衡吞吐与失败重试粒度 |
| 阻塞 | `BLOCK` 建议 2~10s，便于进程优雅退出 |
| 监控 | lag、pending、claimed 次数、死信速率、Stream 长度 |
| 并发 | 同组多 consumer 水平扩展；注意业务幂等与分区键（需要顺序时，同订单固定到单消费者或单 Stream） |
| 顺序 | 单 Stream 全局有序；要分区有序可按 `hash(order_id) % N` 写多个 Stream |
| 和限流 | 消费者侧可按处理能力做 [限流](rate-limit.md)，避免打爆下游 |

## 14. 最小可用模板（Go）

```go
func EnsureGroup(rdb *redis.Client, stream, group string) error {
    err := rdb.XGroupCreateMkStream(ctx, stream, group, "$").Err()
    if err != nil && !strings.Contains(err.Error(), "BUSYGROUP") {
        return err
    }
    return nil
}

func Consume(rdb *redis.Client, stream, group, consumer string, handler func(id string, values map[string]interface{}) error) error {
    // 1) 先处理自己的 PEL
    if err := readAndHandle(rdb, stream, group, consumer, "0", handler); err != nil {
        return err
    }
    // 2) 再阻塞拉新消息
    for {
        streams, err := rdb.XReadGroup(ctx, &redis.XReadGroupArgs{
            Group:    group,
            Consumer: consumer,
            Streams:  []string{stream, ">"},
            Count:    10,
            Block:    5 * time.Second,
        }).Result()
        if err == redis.Nil {
            continue
        }
        if err != nil {
            return err
        }
        for _, s := range streams {
            for _, msg := range s.Messages {
                if err := handler(msg.ID, msg.Values); err != nil {
                    // 不 ACK，等待后续 XAUTOCLAIM；不可恢复则写死信后再 ACK
                    continue
                }
                _ = rdb.XAck(ctx, stream, group, msg.ID).Err()
            }
        }
    }
}
```

对应命令链路：

[createGroup](#51-创建组creategroup) → [readGroup](#61-拉取新消息readgroup) → 业务幂等处理 → [ack](#71-确认ack)；后台间歇 [claim](#81-认领超时消息claim)

## 相关文档

| 文档 | 关系 |
|------|------|
| [ZSET 排行榜与延迟队列](zset-rank-delay.md) | 延迟到点后投递到 Stream，是常见组合 |
| [大 Key](bigkey.md) | Stream 不裁剪就会变成大 Key |
| [过期删除与内存淘汰](expire-eviction.md) | Stream 无法按元素过期，只能靠 `XTRIM` |
| [持久化](persistence.md) | 关键队列对 AOF 策略的要求 |
| [慢查询与监控](slowlog-monitor.md) | `pending` / `idle` / `lag` 的监控与告警 |
| [数据类型底层实现](datatype.md) | Stream 的 rax + listpack 结构 |
