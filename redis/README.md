## redis
Redis是一个开源的使用**C语言**编写、支持网络、可**基于内存**亦可持久化的日志型、**Key-Value**的NoSQL数据库。

但是底层存储不是使用C语言的字符串类型，而是自己开发了一种数据类型SDS进行存储，SDS即**Simple Dynamic String** ，是一种动态字符串。

### 特点
#### 读写速度快
redis官网测试读写能到10万左右每秒。
速度快的原因:
1. 数据存储在内存中, 访问内存的速度是远远大于访问磁盘
2. Redis的**命令执行采用单线程**架构, 避免了上下文的切换和多线程带来的竞争, 也就不存在加锁释放锁的操作, 减少了CPU的消耗
   > 注意：Redis 6.0 引入了**多线程 I/O**（用于网络读写），但命令执行仍然是单线程的。多线程 I/O 只是为了提升网络吞吐量，不影响命令执行的线程安全性。
3. 采用了非阻塞IO多路复用机制
4. 高效的数据结构, 如哈希表、跳跃表、压缩列表等, 针对不同场景做了优化

### 数据结构丰富
Redis不仅仅支持简单的key-value类型的数据, 同时还提供list, set, zset, hash等数据结构。

### 支持持久化
Redis提供了RDB和AOF两种持久化策略, 能最大限度地保证Redis服务器宕机重启后数据不会丢失。

### 支持高可用
可以使用主从复制, 并且提供哨兵机制, 保证服务器的高可用。

### 客户端语言多
因为Redis受到社区和各大公司的广泛认可, 所以客户端语言涵盖了所有的主流编程语言, 比如Java, C, C++, PHP, NodeJS等等。

### 为什么有时要用 Lua 脚本
Redis **单条命令**是原子的，但业务里经常是「多条命令组成一步逻辑」。这些命令若由客户端依次发送，中间可能被其他客户端插入，出现竞态。

Lua（`EVAL` / `EVALSHA`）的价值在于：把多步操作放进**一次脚本执行**，脚本运行期间不会插入其他命令，从而得到「组合原子性」。

典型需要 Lua 的场景：

| 场景 | 多步逻辑 | 不用 Lua 的风险 | 文档 |
|------|----------|-----------------|------|
| 安全解锁 | `GET` 校验 token → `DEL` | 校验后锁过期被别人抢走，误删他人锁 | [分布式锁](distributed-lock.md) |
| 固定窗口限流 | `INCR` → 首次再 `EXPIRE` | `INCR` 成功后进程崩溃，key 永不过期 | [限流](rate-limit.md) |
| 滑动窗口限流 | `ZREMRANGEBYSCORE` → `ZCARD` → `ZADD` | 并发下超限仍写入，限流失效 | [限流](rate-limit.md) |
| 延迟队列抢占 | `ZRANGEBYSCORE` → `ZREM` | 多 Worker 重复取出同一任务 | [ZSET 排行榜与延迟队列](zset-rank-delay.md) |

此外还有附带收益：

1. **少一次往返**：多命令合并成一次网络 RTT，降低延迟
2. **逻辑靠近数据**：判断与写入在服务端完成，避免「先读后写」的中间状态暴露给并发方

使用注意：

1. 脚本应短小，避免在 Lua 里做重计算或长时间阻塞（会卡住 Redis 命令执行）
2. Cluster 下脚本访问的 key 通常需落在**同一 slot**（可用 hash tag，如 `{user:10086}:rl`）
3. 单命令已能表达的语义（如 `SET key value NX EX`）不必强行包一层 Lua

#### 脚本执行到一半出错怎么办？

要分清两件事：

| 保证 | 含义 |
|------|------|
| **隔离 / 执行期原子** | 脚本跑的过程中，不会插入其他客户端命令，外人看不到中间态 |
| **失败回滚** | Redis **不提供**像 DB 事务那样的自动 rollback |

因此：若脚本前半段已经 `INCR` / `ZADD` / `DEL`，后半段因参数错误、`redis.call` 失败等中止，**前面的写操作通常已经生效**，不会自动撤销；客户端会收到脚本错误。

`redis.call` vs `redis.pcall`：

| API | 出错时行为 |
|-----|------------|
| `redis.call(...)` | 抛错，脚本中止，错误返回给客户端；已执行的写仍保留 |
| `redis.pcall(...)` | 不中止脚本，返回错误对象，可自行判断后继续或补偿 |

写法建议：

1. **先校验、后写入**：参数检查、类型判断放前面，副作用命令放后面
2. **保持脚本幂等 / 可重试**：客户端收到错误后重跑，不应把数据弄得更坏
3. 需要「调用失败也不打断后续逻辑」时用 `redis.pcall`，并显式处理返回值
4. 不要把 Lua 当成支持任意回滚的分布式事务；跨 key 强一致仍要靠业务设计

反例（前半段已写、后半段炸）：

```lua
redis.call("INCR", KEYS[1])              -- 已生效
redis.call("EXPIRE", KEYS[1], "abc")     -- 参数非法，脚本报错中止
-- 结果：计数加了，但 EXPIRE 没加上 → 可能留下永不过期的 key
```

正例（尽量避免「写一半」）：

```lua
local ttl = tonumber(ARGV[1])
if not ttl or ttl <= 0 then
  return redis.error_reply("invalid ttl")  -- 尚未写入就失败
end
local n = redis.call("INCR", KEYS[1])
if n == 1 then
  redis.call("EXPIRE", KEYS[1], ttl)
end
return n
```

#### Redis Functions（7.0+）：EVAL 的替代方案

Redis 7.0 引入 **Functions**，把脚本从「每次随请求发过来的临时代码」变成「注册在服务端、可被复用和持久化的函数库」。

| 对比 | `EVAL` / `EVALSHA` 脚本 | Functions（`FCALL`） |
|------|--------------------------|----------------------|
| 生命周期 | **临时**，只存在于脚本缓存中 | **持久**，随 RDB/AOF 持久化，也会复制到从节点 |
| 重启后 | 脚本缓存清空，`EVALSHA` 报 `NOSCRIPT`，客户端要重新 `SCRIPT LOAD` | 依然存在，无需重新加载 |
| 组织方式 | 一段散装脚本 | 一个库（library）可注册多个具名函数 |
| 调用方式 | `EVALSHA {sha1} ...` | `FCALL {函数名} ...`（用可读的名字，不是 sha1） |
| 部署 | 应用启动时逐个 `SCRIPT LOAD` | 运维一次 `FUNCTION LOAD`，全实例可用 |

```lua
-- rate_limit.lua：注册一个函数库
#!lua name=mylib

local function fixed_window(keys, args)
  local n = redis.call('INCR', keys[1])
  if n == 1 then
    redis.call('EXPIRE', keys[1], args[1])
  end
  return n
end

redis.register_function('fixed_window', fixed_window)
```

```bash
# 加载函数库
redis-cli -x FUNCTION LOAD < rate_limit.lua

# 调用：1 表示后面有 1 个 key
FCALL fixed_window 1 rl:user:10086 60

# 只读函数可用 FCALL_RO，能路由到从节点执行
FUNCTION LIST        # 查看已注册的库与函数
FUNCTION DUMP        # 导出，便于跨实例迁移
```

> 选型建议：新项目若确定运行在 **7.0+**，用 Functions 更省心（不用处理 `NOSCRIPT` 重加载）；需要兼容 6.x 或脚本本就随请求动态生成时，继续用 `EVALSHA` + `NOSCRIPT` 降级到 `EVAL` 的经典写法。**两者的原子性语义、出错不回滚的行为完全一致**，上面关于「写一半」的注意事项同样适用。

## 目录

| 文档 | 内容 |
|------|------|
| [五种数据类型底层实现原理](datatype.md) | String / Hash / List / Set / ZSET 的编码与转换条件 |
| [持久化（RDB、AOF、混合持久化）](persistence.md) | COW 与 fork 开销、AOF 重写、7.0 Multi Part AOF |
| [过期删除与内存淘汰](expire-eviction.md) | 惰性/定期过期、maxmemory 策略、lazyfree |
| [数据库和缓存双写一致性](cache-db-consistency.md) | 四种更新策略对比、延迟双删、binlog 订阅 |
| [缓存穿透、缓存击穿、缓存雪崩](cache-avalanche.md) | 布隆过滤器、互斥重建、逻辑过期、多级缓存 |
| [分布式锁](distributed-lock.md) | `SET NX EX` + Lua、看门狗续期、常见错误写法 |
| [Redlock 与可重入锁](redlock-reentrant.md) | 多节点 Redlock 步骤与争议、可重入锁实现 |
| [限流（固定窗口 / 滑动窗口 / 漏桶 / 令牌桶）](rate-limit.md) | 四种算法的 Lua 实现与逐步推演示例 |
| [Stream 消息队列](stream-mq.md) | 消费组、PEL、ACK 与重投，对比 List / Pub/Sub / Kafka |
| [ZSET 排行榜与延迟队列](zset-rank-delay.md) | 排行榜实现、两阶段抢占式可靠延迟队列 |
| [大 Key 问题与优化](bigkey.md) | 检测手段、渐进式删除、拆分方案 |
| [热 Key 问题](hotkey.md) | 定位方法、本地缓存、打散、分段库存 |
| [慢查询排查与监控指标](slowlog-monitor.md) | SLOWLOG、LATENCY、INFO 关键指标 |
| [为什么 Redis 集群有 16384 个槽](cluster-slots.md) | 槽数取值的原因与心跳包开销 |

跨组件排查思路见根目录 [故障排查思路](../troubleshooting.md)。
