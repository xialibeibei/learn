# Redis 数据类型与底层实现

> 实现原理部分原摘抄自：[Redis的五种数据类型底层实现原理是什么](https://zhuanlan.zhihu.com/p/344918922)，已按 **Redis 7.x** 实现校正：ziplist→listpack、list 的 listpack/quicklist 双档编码、Set 的 listpack（7.2+）、dict 结构扁平化等。逐条对照见 [第 8 节勘误摘要](#8-原理勘误摘要相对旧文)。
>
> 编码相关结论以 [OBJECT ENCODING 官方文档](https://redis.io/docs/latest/commands/object-encoding/) 为准，实际实例请用 `OBJECT ENCODING <key>` 自行验证。

---

## 1. 常见数据类型与使用场景

Redis 所有 **key 都是字符串**；value 最常用的是五种基础类型。此外还有 Bitmap、HyperLogLog、GEO、Stream 等扩展能力（多建立在 String / ZSET / 独立结构之上）。

### 1.1 总览

| 类型 | 特点 | 典型场景 | 常用命令 | 本仓库相关文档 |
|------|------|----------|----------|----------------|
| **String** | 二进制安全字符串；也可当整数计数 | 缓存、Session、分布式锁、计数器 | `SET`/`GET`/`INCR`/`SETNX` | [分布式锁](distributed-lock.md)、[限流](rate-limit.md) |
| **Hash** | field-value 映射，适合对象 | 用户资料、购物车、配置项 | `HSET`/`HGET`/`HMGET`/`HINCRBY` | — |
| **List** | 有序可重复，两端进出 | 简易队列、最新动态、时间线 | `LPUSH`/`RPUSH`/`LPOP`/`LRANGE` | 对比 [Stream](stream-mq.md) |
| **Set** | 无序去重 | 标签、共同好友、抽奖去重 | `SADD`/`SISMEMBER`/`SINTER` | — |
| **ZSET** | 去重 + score 排序 | 排行榜、延迟队列、滑动窗口限流 | `ZADD`/`ZRANGE`/`ZREVRANGE`/`ZRANGEBYSCORE` | [排行榜与延迟队列](zset-rank-delay.md)、[限流](rate-limit.md) |
| Bitmap | 位图（基于 String） | 签到、在线状态 | `SETBIT`/`GETBIT`/`BITCOUNT` | — |
| HyperLogLog | 基数近似统计 | UV | `PFADD`/`PFCOUNT` | — |
| GEO | 地理位置（基于 ZSET） | 附近的人、门店距离 | `GEOADD`/`GEORADIUS`/`GEOSEARCH` | — |
| Stream | 消息日志 | 可靠异步队列、消费组 | `XADD`/`XREADGROUP`/`XACK` | [Stream 消息队列](stream-mq.md) |

### 1.2 String：场景与示例

| 场景 | 思路 |
|------|------|
| 对象缓存 | JSON / 序列化后整存；注意大 Value，见 [大 Key](bigkey.md) |
| 计数器 | `INCR` / `DECR`，限流固定窗口也用它 |
| 分布式锁 | `SET key token NX EX seconds` |
| Session / Token | `SET` + TTL |

```bash
# 缓存
SET cache:user:1001 '{"id":1001,"name":"tom"}' EX 3600
GET cache:user:1001

# 计数 / 点赞
INCR post:2002:likes

# 分布式锁（简化）
SET lock:order:1001 uuid-xxx NX EX 30
```

### 1.3 Hash：场景与示例

| 场景 | 思路 |
|------|------|
| 用户资料 | 按字段读写，改一个 field 不必重写整个 JSON |
| 购物车 | field=skuId，value=数量 |
| 令牌桶 / 漏桶状态 | `tokens`/`water` + `last_ms`，见 [限流](rate-limit.md) |

```bash
HSET user:1001 name tom age 18 city sz
HGET user:1001 name
HMGET user:1001 name city
HINCRBY cart:1001 sku:88 1
```

> 字段极多时 `HGETALL` 易慢查，优先 `HMGET` 需要的 field，见 [慢查询](slowlog-monitor.md)。

### 1.4 List：场景与示例

| 场景 | 思路 |
|------|------|
| 最新 N 条动态 | `LPUSH` + `LTRIM` 保顶 |
| 简易队列 | `LPUSH` + `BRPOP`（取出即消失，消费者崩溃可能丢消息） |
| 时间线 | 按插入顺序存 ID 列表 |

```bash
# 按时间顺序逐条 LPUSH，最新的一条最后推入，才会位于表头
LPUSH feed:1001 post:7
LPUSH feed:1001 post:8
LPUSH feed:1001 post:9
LRANGE feed:1001 0 9          # post:9, post:8, post:7 —— 最新在前

LTRIM feed:1001 0 99          # 只保留最新 100 条

# 简易阻塞队列（生产异步更推荐 Stream）
LPUSH q:email '{"to":"a@b.com"}'
BRPOP q:email 5
```

> 注意 `LPUSH key a b c` 是把 a、b、c **依次**左推，结果表头顺序为 `c, b, a`。所以写成 `LPUSH feed:1001 post:9 post:8 post:7` 时，表头反而是最旧的 `post:7`，与「最新在前」相反。要一次推多条，参数需按「从旧到新」排列。

### 1.5 Set：场景与示例

| 场景 | 思路 |
|------|------|
| 标签 / 兴趣 | 去重集合 |
| 共同好友 | `SINTER` |
| 抽奖用户池 | `SADD` + `SPOP` / `SRANDMEMBER` |
| 点赞人集合 | 判断是否已赞用 `SISMEMBER` |

```bash
SADD user:1001:following 2001 2002 2003
SADD user:2001:following 2002 3001
SINTER user:1001:following user:2001:following   # 共同关注 → 2002

SADD lottery:act1 u1 u2 u3
SPOP lottery:act1 1
```

### 1.6 ZSET：场景与示例

| 场景 | 思路 |
|------|------|
| 排行榜 | score=分数，member=用户 |
| 延迟队列 | score=执行时间戳 |
| 滑动窗口限流 | score=请求时间，member=请求 ID |

```bash
# 排行榜
ZADD rank:game:s1 9850 user:1001 9900 user:1002
ZREVRANGE rank:game:s1 0 9 WITHSCORES
ZREVRANK rank:game:s1 user:1001

# 延迟任务：30 分钟后处理
ZADD delay:order 1710001800 order:1001
# 扫描到期任务；1710001800 处应替换为当前时间戳，由客户端计算后传入
ZRANGEBYSCORE delay:order 0 1710001800 LIMIT 0 10
```

更多见 [ZSET 排行榜与延迟队列](zset-rank-delay.md)。

### 1.7 选型速查

```mermaid
flowchart TD
    A[要存什么] --> B{要排序?}
    B -->|是，按分数/时间| C[ZSET]
    B -->|否| D{要去重集合运算?}
    D -->|是| E[Set]
    D -->|否| F{对象多字段局部更新?}
    F -->|是| G[Hash]
    F -->|否| H{队列/时间线?}
    H -->|可靠消费组| I[Stream]
    H -->|简单列表| J[List]
    H -->|单值/计数/锁| K[String]
```

---

## 2. 底层实现总览（redisObject）

Redis 中每个 value 都由 **redisObject** 描述，三个关键属性：

| 属性 | 含义 |
|------|------|
| `type` | 逻辑类型：string / list / set / zset / hash / stream … |
| `encoding` | 物理编码：同一 type 随数据规模切换不同编码 |
| `ptr` | 指向实际数据结构 |

查看编码：

```bash
OBJECT ENCODING mykey
```

### 2.1 Redis 7.x 常见 encoding（已校正）

| type | encoding | 说明 |
|------|----------|------|
| STRING | `int` | 可用 64 位有符号整数表示时 |
| STRING | `embstr` | 短字符串（长度 ≤ 44 字节），SDS 与 redisObject 同块分配 |
| STRING | `raw` | 更长的 SDS 字符串 |
| LIST | `listpack` | **小 list**（未超 `list-max-listpack-size`）：单块紧凑内存，省掉 quicklist 的节点头开销 |
| LIST | `quicklist` | **大 list**：双向链表 + 每个节点一块 listpack |
| LIST | `ziplist` / `linkedlist` | **历史编码**，现代版本新建 list 不再使用 |
| HASH | `listpack` | 小 hash（Redis 7.0+；旧版对应 ziplist） |
| HASH | `hashtable` | 大 hash，字典实现 |
| SET | `intset` | 元素全为整数且数量较小 |
| SET | `listpack` | Redis 7.2+ 小集合（可含非整数） |
| SET | `hashtable` | 较大集合；字典的 value 为 NULL |
| ZSET | `listpack` | 小有序集合（Redis 7.0+；旧版 ziplist） |
| ZSET | `skiplist` | 大有序集合：**跳跃表 + 字典** 同时使用 |

> 旧文章常写「list = ziplist / linkedlist」。演进路线是：Redis 3.2 起 list 统一为 **quicklist**（节点内是 ziplist）；Redis 7.0 起 hash/zset 及 quicklist 节点内部用 **listpack** 替代 ziplist（解决 ziplist 连锁更新问题）；同时**小 list 直接用一块 listpack**，不再套 quicklist 外壳，超过 `list-max-listpack-size` 才转成 quicklist（缩回一半阈值时会转回来，避免临界值反复抖动）。所以在 Redis 7.x 上 `OBJECT ENCODING` 对小 list 返回的是 `listpack` 而不是 `quicklist`，读老书时注意版本。

实测对照（Redis 7.x）：

```bash
RPUSH small a b c
OBJECT ENCODING small        # "listpack"

CONFIG GET list-max-listpack-size   # 默认 -2，表示每块最大 8KB
# 元素数或体积超限后
OBJECT ENCODING big          # "quicklist"
```

阈值由配置控制（名称因版本可能是 `*-ziplist-*` 或 `*-listpack-*`），例如：

```bash
CONFIG GET hash-max-listpack-entries
CONFIG GET hash-max-listpack-value
CONFIG GET zset-max-listpack-entries
CONFIG GET list-max-listpack-size
```

---

## 3. String 与 SDS

字符串对象 encoding：`int` / `embstr` / `raw`。

非整数内容底层是 **SDS（Simple Dynamic String）**，而不是裸 `char*`。

### 3.1 现代 SDS 头（示意）

Redis 按长度选用不同头（`sdshdr5/8/16/32/64`），示意如下（与早期单一 `sdshdr` 不同）：

```c
// 概念示意：不同长度档位头大小不同，buf 仍是连续字节
struct sdshdr16 {
    uint16_t len;   // 已用长度
    uint16_t alloc; // 分配容量（不含头与末尾 '\0'）
    unsigned char flags;
    char buf[];
};
```

早期教材常见写法：

```c
struct sdshdr {
    int len;
    int free;
    char buf[];
};
```

核心思想一致：**显式记录长度 + 预留空间**。

### 3.2 SDS 相对 C 字符串的优势

| 点 | 说明 |
|----|------|
| 长度 O(1) | 有 `len`，不必扫描到 `\0` |
| 防溢出 | 修改前检查并扩容 |
| 空间预分配 | 扩容时多留空间，减少反复 alloc |
| 惰性释放 | 缩短后多余空间可留作后用 |
| 二进制安全 | 靠 `len` 界定，中间可含 `\0` |

限制：单个 String **不超过 512 MB**。

---

## 4. Hash（字典）

小 hash → `listpack`（紧凑连续内存）；过大 → `hashtable`（字典）。

### 4.1 字典结构（hashtable 编码）

与 Java `HashMap` 类似：数组 + 链表解决冲突（Redis 字典无红黑树树化，冲突链为链表）。

**Redis ≤ 6.x 的结构**（教材与多数文章讲的版本）：

```c
typedef struct dict {
    dictType *type;
    void *privdata;
    dictht ht[2];           // 两张表，用于渐进式 rehash
    long rehashidx;         // -1 表示未在 rehash
    /* ... */
} dict;

typedef struct dictht {
    dictEntry **table;
    unsigned long size;
    unsigned long sizemask; // 通常 size-1
    unsigned long used;
} dictht;

typedef struct dictEntry {
    void *key;
    union {
        void *val;
        uint64_t u64;
        int64_t s64;
        double d;
    } v;
    struct dictEntry *next;
} dictEntry;
```

结构示意：

```text
dict
├─ ht[0] ── dictht ── table[] ── dictEntry → dictEntry → ...
├─ ht[1] ── dictht（rehash 时使用）
└─ rehashidx
```

**Redis 7.0 起的变化**：`dictht` 这层封装被移除，字段直接扁平化到 `dict` 里，并用「指数」代替 `size`/`sizemask` 以省内存：

```c
// 概念示意（7.0+）
struct dict {
    dictType *type;
    dictEntry **ht_table[2];      // 原 dictht.table 直接上提
    unsigned long ht_used[2];     // 原 dictht.used
    long rehashidx;
    signed char ht_size_exp[2];   // 用 2 的指数表示容量，size = 1 << exp
    /* ... */
};
```

> `privdata` 也已移除（改由 `dictType` 携带元数据）。**渐进式 rehash 的机制没变**——仍是两张表并存 + `rehashidx` 逐槽搬迁，所以下面 4.2 的结论对新旧版本都成立。看源码时注意别拿 6.x 的结构去对 7.x 的代码。

### 4.2 渐进式 rehash

| 点 | 说明 |
|----|------|
| 做法 | 扩容/缩容时把节点从 `ht[0]` 逐步搬到 `ht[1]`，分摊到日常访问与定时任务 |
| 优点 | 避免一次性 rehash 造成长时间阻塞 |
| 代价 | rehash 期间两表并存，内存短暂更高；查询可能要查两张表 |

常用命令：`HSET`、`HGET`、`HMGET`、`HINCRBY` 等。生产慎用无界 `HGETALL`。

---

## 5. List（listpack / quicklist）

### 5.1 当前实现（正确说法）

Redis 7.x 的 list 有**两档编码**，随规模自动切换：

```text
小 list  → listpack：一块连续内存装下全部元素
大 list  → quicklist：双向链表（节点） + 每个节点内一块 listpack
```

| 编码 | 何时使用 | 为什么 |
|------|----------|--------|
| `listpack` | 元素少、总字节小（未超 `list-max-listpack-size`，默认每块 8KB） | 小 list 套一层 quicklist 要多付 quicklist + quicklistNode 的结构体开销（约 80 字节含内存碎片），直接用单块 listpack 更省 |
| `quicklist` | 超过上述阈值 | 单块 listpack 太大时，中间插入需整块搬移；拆成多节点链表后，两端操作维持 O(1) 量级，中间节点还可 LZF 压缩 |

| 点 | 说明 |
|----|------|
| 为何不用纯 linkedlist | 每个元素一个节点，指针与内存碎片开销大 |
| 为何不用单块 listpack 到底 | 超大 list 中间插入/删除要整块 memmove，代价随长度线性增长 |
| quicklist | 折中：两端 O(1) 量级进出，节点内紧凑省内存；中间节点可压缩 |

切换是**双向**的：quicklist 缩到只剩一个节点、且长度或体积降到阈值一半以下时会转回 listpack（留一半余量是为了避免在临界点反复转换）。

历史：更早版本曾出现 ziplist / linkedlist 编码；**现在既不要按「ziplist 或 linkedlist 二选一」理解 list，也不要认为 list 永远是 quicklist**。

### 5.2 与旧 linkedlist 结构的关系

教材里的 `list` / `listNode` 双端链表，可理解为 quicklist **节点层**的链表形态；真正元素多在节点内的 listpack 中。小 list 更是连节点层都没有，只有一块 listpack。

常用命令：`LPUSH`、`RPUSH`、`LPOP`、`RPOP`、`LRANGE`、`LTRIM`。

可靠任务队列请优先 [Stream](stream-mq.md)，而不是 List。

---

## 6. Set

| encoding | 条件（概念） |
|----------|----------------|
| `intset` | 元素都是整数，且数量较小 |
| `listpack` | Redis 7.2+，小集合（可非纯整数） |
| `hashtable` | 集合变大；字典 key=成员，value=NULL |

```c
typedef struct intset {
    uint32_t encoding;   // int16/int32/int64 等
    uint32_t length;
    int8_t contents[];   // 有序存放，便于二分查找
} intset;
```

`length` 使元素个数查询为 O(1)。升级：插入更大整数时，intset 会整体升级编码并扩容。

常用命令：`SADD`、`SREM`、`SISMEMBER`、`SINTER`、`SUNION`、`SDIFF`。

---

## 7. ZSET（有序集合）

| encoding | 说明 |
|----------|------|
| `listpack` | 元素少、member 短时，紧凑存储 member 与 score |
| `skiplist` | 元素多时：内部同时持有 **dict**（member→score，O(1) 查分）+ **skiplist**（按 score 有序，范围查询） |

常用命令：`ZADD`、`ZRANGE`/`ZREVRANGE`、`ZRANK`/`ZREVRANK`、`ZRANGEBYSCORE`、`ZINCRBY`。

### 7.1 跳跃表示意

```text
L4   -INF ────────────────────────────────────────────────── 87
L3   -INF ────────────────────── 24 ──────────────────────── 87
L2   -INF ───────── 6 ────────── 24 ────────── 48 ────────── 87
L1   -INF ─── 1 ─── 6 ─── 11 ─── 24 ─── 37 ─── 48 ─── 60 ─── 87
```

插入保持有序时，多层索引可跳过大量节点，查找期望 **O(log N)**，优于普通链表的 O(N)。

例如查找插入点 38 的大致路径：L4 触达 87 → 下到 L3 落在 24~87 → L2 看到 48 → L1 在 37~48 间定位。

---

## 8. 原理勘误摘要（相对旧文）

| 旧说法 | 正确 / 现状（Redis 7.x） |
|--------|-------------------------|
| List = ziplist 或 linkedlist | 小 list = **listpack**（单块），大 list = **quicklist**（节点内 listpack） |
| List 永远是 quicklist | 只有超过 `list-max-listpack-size` 才是 quicklist；小 list 的 `OBJECT ENCODING` 返回 `listpack` |
| Hash/ZSET 小对象用 ziplist | Redis 7.0+ 用 **listpack**（配置项名可能仍残留 ziplist 字样的旧文档） |
| Set 只有 intset / hashtable | 7.2+ 增加小集合 **listpack** |
| SDS 只有一种 `sdshdr{len,free,buf}` | 现为多档头 `sdshdr5/8/16/...`，思想不变 |
| embstr「小于 39 字节」等旧数字 | 常见实现为 **≤ 44 字节**（以源码 `OBJ_ENCODING_EMBSTR_SIZE_LIMIT` 为准） |
| ZSET 的 skiplist 编码「只有跳表」 | 同时有 **dict + skiplist** |
| dict 内含 `dictht ht[2]` | Redis 7.0 已移除 `dictht`，字段扁平化为 `ht_table[2]` / `ht_used[2]` / `ht_size_exp[2]`；rehash 机制不变 |
| 阈值写死 512/64/128 | 以 `CONFIG GET *-max-listpack-*` 为准，可调 |

---

## 9. 相关文档

| 文档 | 关系 |
|------|------|
| [大 Key](bigkey.md) | 集合过大时的危害与拆分 |
| [热 Key](hotkey.md) | 单 key 访问过热 |
| [排行榜与延迟队列](zset-rank-delay.md) | ZSET 场景深挖 |
| [限流](rate-limit.md) | String / ZSET / Hash 在限流中的用法 |
| [Stream 消息队列](stream-mq.md) | 比 List 更适合可靠队列 |
| [慢查询与监控](slowlog-monitor.md) | `HGETALL`/`SMEMBERS` 等全量命令风险 |
