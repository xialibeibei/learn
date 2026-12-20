# Redis ZSET：排行榜与延迟队列

ZSET（Sorted Set）按 `score` 排序，member 唯一。同一结构可支撑两类高频场景：

| 场景 | score 含义 | member 含义 |
|------|------------|-------------|
| [排行榜](#2-排行榜) | 分数 / 热度 / 销量 | 用户 ID、内容 ID |
| [延迟队列](#3-延迟队列) | 到期时间戳 | 任务 ID / 业务单号 |

底层实现见 [五种数据类型底层实现原理](datatype.md)。

## 1. ZSET 关键命令速查

| 命令 | 作用 |
|------|------|
| `ZADD key score member` | 添加或更新分数 |
| `ZINCRBY key increment member` | 分数增减 |
| `ZSCORE key member` | 查分数 |
| `ZRANK` / `ZREVRANK` | 升序 / 降序排名（从 0 起） |
| `ZRANGE` / `ZREVRANGE` | 按名次区间取 |
| `ZRANGEBYSCORE` / `ZREVRANGEBYSCORE` | 按分数区间取 |
| `ZREM key member` | 删除成员 |
| `ZCARD` / `ZCOUNT` | 总数 / 分数区间内数量 |
| `BZPOPMIN` / `BZPOPMAX` | 阻塞弹出最小 / 最大 score（5.0+） |

> Redis 6.2+ 可用统一的 `ZRANGE ... BYSCORE / BYLEX REV` 语法；下文同时给出经典命令，便于对照。

---

## 2. 排行榜

### 2.1 适用场景

| 场景 | score 示例 |
|------|------------|
| 游戏战力榜 | 战力值 |
| 热搜 / 热帖 | 热度分 |
| 销量榜 | 销量 |
| 贡献榜 | 积分 |

### 2.2 写入与更新：[rankUpdate](#22-写入与更新rankupdate)

调用链：[rankUpdate](#22-写入与更新rankupdate) → `ZADD` / `ZINCRBY` → 可选写详情 Hash

```bash
# 直接设置分数
ZADD rank:game:s1 9850 user:1001

# 增量（点赞、加积分）
ZINCRBY rank:post:hot 1 post:2002
```

伪代码：

```go
func RankIncr(rdb *redis.Client, key, member string, delta float64) (float64, error) {
    return rdb.ZIncrBy(ctx, key, delta, member).Result()
}

func RankSet(rdb *redis.Client, key, member string, score float64) error {
    return rdb.ZAdd(ctx, key, redis.Z{Score: score, Member: member}).Err()
}
```

详情（昵称、头像）不要塞进 ZSET member；另存 Hash：`user:1001` → `{name, avatar}`，榜单只存 ID。

### 2.3 查 TopN 与自己的名次：[rankQuery](#23-查-topn-与自己的名次rankquery)

调用链：[rankQuery](#23-查-topn-与自己的名次rankquery) → `ZREVRANGE WITHSCORES` + `ZREVRANK` + `ZSCORE`

```bash
# Top 10（分高在前）
ZREVRANGE rank:game:s1 0 9 WITHSCORES

# 我的名次（0 表示第一）
ZREVRANK rank:game:s1 user:1001

# 我的分数
ZSCORE rank:game:s1 user:1001
```

伪代码：

```go
func TopN(rdb *redis.Client, key string, n int64) ([]redis.Z, error) {
    return rdb.ZRevRangeWithScores(ctx, key, 0, n-1).Result()
}

func MyRank(rdb *redis.Client, key, member string) (rank int64, score float64, err error) {
    rank, err = rdb.ZRevRank(ctx, key, member).Result()
    if err != nil {
        return 0, 0, err
    }
    score, err = rdb.ZScore(ctx, key, member).Result()
    return rank, score, err
}
```

分页（第 `page` 页，每页 `size` 条，page 从 1 起）：

```bash
# start = (page-1)*size, stop = start+size-1
ZREVRANGE rank:game:s1 0 19 WITHSCORES
```

### 2.4 同分排名

ZSET 同分时按 member 字典序排，业务上常要「后达到该分的人靠后」。常见手法：用**组合 score**。

思路：`score = 业务分 * 放大系数 + (MaxTime - timestamp)`，或用小数位编码时间。

```text
# 示例：业务分越大越靠前；同分则先达到的靠前
finalScore = score * 1e10 + (9999999999 - unixSeconds)
```

注意浮点精度：放大后总位数别超过 double 可靠精度（约 15~16 位十进制）。分值极大时改用「分桶 + 时间辅助键」或应用层二次排序。

### 2.5 周边排名（我上下各 N 名）

```bash
# 先拿自己的降序名次 r（假设返回 42），取上下各 5 名
ZREVRANK rank:game:s1 user:1001
# 再取 [r-5, r+5]，即 [37, 47]；start 需与 0 取 max，避免负数被当成「从末尾计数」
ZREVRANGE rank:game:s1 37 47 WITHSCORES
```

> 注意别写成 `ZREVRANGE key (r-5) (r+5)`：`(` 在 Redis 中是**分数开区间**前缀（如 `ZRANGEBYSCORE key (5 10`），出现在名次参数里会直接报语法错误。名次必须由客户端算好再传入，且 `start` 为负数时含义是「从末尾倒数」，需先 `max(0, r-N)`。

### 2.6 多维度 / 多周期榜

| 榜类型 | key 示例 |
|--------|----------|
| 总榜 | `rank:game:all` |
| 赛季榜 | `rank:game:s1` |
| 日榜 | `rank:game:daily:20260803` |
| 周榜 | `rank:game:week:202631` |

日榜 / 周榜写时双更（总榜 + 周期榜），周期 key 设 TTL，过期自动清理。

也可用 `ZUNIONSTORE` 做临时合并，但大集合合并贵，生产更常见「写入时维护多份榜」。

### 2.7 排行榜常见坑

| 坑 | 说明 |
|----|------|
| 大 Key | 全服亿级用户进同一 ZSET 会内存与阻塞问题，见 [大 Key](bigkey.md) |
| 截断策略 | 只保留 Top 1 万：定期 `ZREMRANGEBYRANK key 0 -(N+1)`（升序删掉低分尾部） |
| 实时 vs 离线 | 超大榜可用「Redis TopN + 离线全量」分层 |
| 刷分 | 写入口加校验与 [限流](rate-limit.md)，敏感操作加 [分布式锁](distributed-lock.md) |
| 展示断层 | TopN 与详情 Hash 不一致时，批量 `HMGET` / Pipeline 补齐，缺的降级占位 |

截断 TopN 示例（保留分最高的 10000 名）：

```bash
# 升序下，去掉排名 0 ~ (-10001)，即去掉分数最低的那些
ZREMRANGEBYRANK rank:game:s1 0 -10001
```

---

## 3. 延迟队列

### 3.1 适用场景

| 场景 | 到期后动作 |
|------|------------|
| 订单超时关单 | 30 分钟未支付 → 取消 |
| 延迟通知 | 预约提醒、售后回访 |
| 重试退避 | 失败任务 1m / 5m / 30m 后再试 |
| 延时释放资源 | 临时锁库存到期归还 |

和 Stream 的分工：

| 方案 | 适合 |
|------|------|
| [Stream](stream-mq.md) | 即时异步任务、消费组、ACK |
| **ZSET 延迟队列** | 「到点再执行」；到期后可再投递到 Stream / 直接处理 |

### 3.2 模型

| 组成 | 含义 |
|------|------|
| key | `delay:queue:order` |
| score | 到期时间（Unix 秒或毫秒） |
| member | 任务唯一 ID；复杂 payload 另存 `delay:payload:{id}` |

```mermaid
sequenceDiagram
    participant P as 生产者
    participant Z as ZSET 延迟队列
    participant W as 扫描 Worker
    participant B as 业务 / Stream

    P->>Z: ZADD score=到期时间 member=taskId
    loop 轮询或阻塞
        W->>Z: 拉取 score<=now 的任务
        W->>B: 执行或投递
        W->>Z: ZREM 已处理任务
    end
```

### 3.3 投递：[delayOffer](#33-投递delayoffer)

调用链：[delayOffer](#33-投递delayoffer) → 可选写 payload → `ZADD`

```bash
# 30 分钟后执行，member 为订单号
ZADD delay:queue:order 1710001800 order:1001

# payload 较大时分离存储
SET delay:payload:order:1001 '{"order_id":1001,"action":"cancel"}' EX 86400
```

伪代码：

```go
func DelayOffer(rdb *redis.Client, queue, taskID string, executeAt time.Time, payload string) error {
    pipe := rdb.Pipeline()
    if payload != "" {
        pipe.Set(ctx, "delay:payload:"+taskID, payload, 24*time.Hour)
    }
    pipe.ZAdd(ctx, queue, redis.Z{Score: float64(executeAt.Unix()), Member: taskID})
    _, err := pipe.Exec(ctx)
    return err
}
```

取消延迟任务：

```bash
ZREM delay:queue:order order:1001
DEL delay:payload:order:1001
```

### 3.4 消费：轮询 `ZRANGEBYSCORE` + `ZREM`

先明确一件事：**「查出来」和「删掉」这两步的先后顺序，决定了你承担哪种风险**。三种写法对应三种取舍，别把它们混为一谈。

| 写法 | 崩溃时的风险 | 说明 |
|------|--------------|------|
| [3.4.1 先查后删](#341-先查后删风险是重复消费) | **重复消费** | 任务还在 ZSET，下一轮/别的 Worker 会再扫到 |
| [3.4.2 Lua 取出即删](#342-lua-原子取出风险是丢任务) | **丢任务** | 已从 ZSET 消失，崩溃后没人知道它存在过 |
| [3.4.3 两阶段抢占](#343-推荐两阶段抢占delaypoll) | 两者都可控 | 移到 processing 队列 + 可见性超时，超时自动回炉 |

### 3.4.1 先查后删（风险是重复消费）

```bash
# 取到期任务（{now} 请替换为当前时间戳，如 1710001800）
ZRANGEBYSCORE delay:queue:order 0 {now} LIMIT 0 32
# 处理成功后删除
ZREM delay:queue:order order:1001
```

风险是**重复消费，不是丢任务**：`ZREM` 之前崩溃，任务仍留在 ZSET 里，下一轮扫描（或另一个 Worker）会再取到它一次。多 Worker 并发时更明显——大家都能查到同一批任务。

所以这种写法必须配合**业务幂等**，或者用 `ZREM` 的返回值抢占：

```bash
ZREM delay:queue:order order:1001
# 返回 1 = 抢到了，由我处理；返回 0 = 别人已抢走，跳过
```

### 3.4.2 Lua 原子取出（风险是丢任务）

调用链：[delayPoll](#343-推荐两阶段抢占delaypoll) → Lua：`ZRANGEBYSCORE` + `ZREM` 原子取出 → 业务处理

```lua
-- KEYS[1] = delay queue
-- ARGV[1] = now
-- ARGV[2] = limit
local tasks = redis.call("ZRANGEBYSCORE", KEYS[1], 0, ARGV[1], "LIMIT", 0, ARGV[2])
if #tasks > 0 then
    redis.call("ZREM", KEYS[1], unpack(tasks))
end
return tasks
```

这段 Lua 确实解决了**重复消费**（一批任务只会被一个 Worker 取到），但引入了更严重的问题：任务在返回给业务的那一刻就已经从 Redis 删除了。**此后进程崩溃、Pod 被 kill、业务抛异常没接住，任务就彻底消失**，连补偿的线索都没有。

因此它只适合「任务丢了也无所谓」的场景。要兼顾不重复、不丢失，用下面的两阶段写法。

> 另外 `unpack` 在任务很多时可能踩 Lua 参数栈上限（约 8000），批量取值要控制 `limit`。

### 3.4.3 推荐：两阶段抢占：[delayPoll](#343-推荐两阶段抢占delaypoll)

思路和 MQ 的「可见性超时」（visibility timeout）一致：任务不是被删除，而是被**移动**到一个处理中队列，并附带一个「最晚完成时间」。

调用链：[delayPoll](#343-推荐两阶段抢占delaypoll) → Lua 原子把任务从 `delay:queue` 移到 `delay:processing`（score = now + 可见性超时） → 业务处理 → 成功则 `ZREM processing`；超时未完成由巡检回炉

```lua
-- KEYS[1] = delay:queue:order        待执行队列
-- KEYS[2] = delay:processing:order   处理中队列
-- ARGV[1] = now（毫秒或秒，与 score 单位一致）
-- ARGV[2] = limit               本次最多取几条
-- ARGV[3] = visibility_timeout  可见性超时，超时未完成则可被回炉
local tasks = redis.call("ZRANGEBYSCORE", KEYS[1], 0, ARGV[1], "LIMIT", 0, ARGV[2])
if #tasks == 0 then
    return {}
end
local deadline = tonumber(ARGV[1]) + tonumber(ARGV[3])
for i = 1, #tasks do
    -- 从待执行队列移除，同时登记到处理中队列
    redis.call("ZREM", KEYS[1], tasks[i])
    redis.call("ZADD", KEYS[2], deadline, tasks[i])
end
return tasks
```

处理完成后确认（相当于 ACK）：

```bash
ZREM delay:processing:order order:1001
```

回炉巡检（独立协程，间隔可比消费循环长，如 30s 一次）：

```lua
-- KEYS[1] = delay:queue:order
-- KEYS[2] = delay:processing:order
-- ARGV[1] = now
-- ARGV[2] = limit
-- 把 processing 中已超过 deadline 仍未 ACK 的任务放回待执行队列
local stuck = redis.call("ZRANGEBYSCORE", KEYS[2], 0, ARGV[1], "LIMIT", 0, ARGV[2])
for i = 1, #stuck do
    redis.call("ZREM", KEYS[2], stuck[i])
    redis.call("ZADD", KEYS[1], ARGV[1], stuck[i])
end
return stuck
```

| 要点 | 说明 |
|------|------|
| 语义 | 至少一次（at-least-once），业务仍需幂等——回炉会导致重复执行 |
| 可见性超时 | 取「单次处理 P99 耗时」的 2~3 倍；太短会重复执行，太长则故障恢复慢 |
| Cluster | 两个 key 必须同 slot，用 hash tag：`delay:{order}:queue` / `delay:{order}:processing` |
| 死信 | 记录回炉次数（可用 Hash 计数），超过阈值转入 `delay:dlq:order` 并告警，避免无限回炉 |
| 更省事的选择 | 这套机制本质是在重造 Stream 的 PEL；若延迟精度要求不高，直接「到期后投递到 [Stream](stream-mq.md)」复用消费组 + ACK 更省心，见 [3.6](#36-延迟队列-vs-stream-投递) |

伪代码：

```go
// 抢占到期任务：从 queue 移入 processing，并附加可见性超时
func DelayPoll(rdb *redis.Client, queue, processing string, limit int64, visibility time.Duration) ([]string, error) {
    const script = `
local tasks = redis.call("ZRANGEBYSCORE", KEYS[1], 0, ARGV[1], "LIMIT", 0, ARGV[2])
if #tasks == 0 then
  return {}
end
local deadline = tonumber(ARGV[1]) + tonumber(ARGV[3])
for i = 1, #tasks do
  redis.call("ZREM", KEYS[1], tasks[i])
  redis.call("ZADD", KEYS[2], deadline, tasks[i])
end
return tasks`
    now := time.Now().Unix()
    return rdb.Eval(ctx, script, []string{queue, processing},
        now, limit, int64(visibility.Seconds())).StringSlice()
}

// 处理成功后确认，任务彻底出队
func DelayAck(rdb *redis.Client, processing, taskID string) error {
    return rdb.ZRem(ctx, processing, taskID).Err()
}

// 巡检：把超时未 ACK 的任务放回待执行队列
func DelayRecover(rdb *redis.Client, queue, processing string, limit int64) ([]string, error) {
    const script = `
local stuck = redis.call("ZRANGEBYSCORE", KEYS[2], 0, ARGV[1], "LIMIT", 0, ARGV[2])
for i = 1, #stuck do
  redis.call("ZREM", KEYS[2], stuck[i])
  redis.call("ZADD", KEYS[1], ARGV[1], stuck[i])
end
return stuck`
    return rdb.Eval(ctx, script, []string{queue, processing},
        time.Now().Unix(), limit).StringSlice()
}
```

处理失败主动回炉（延期重试，比等可见性超时更快）：

```bash
# 先从处理中队列摘掉，再按退避时间重新排期（两步应放进同一段 Lua）
ZREM delay:processing:order order:1001
ZADD delay:queue:order {now+backoff} order:1001
```

### 3.4.4 阻塞弹出：`BZPOPMIN`（适合单 key、低延迟）

调用链：Worker → `BZPOPMIN` → 若未到期则算等待时间再睡 / 放回 → 到期则处理

```bash
BZPOPMIN delay:queue:order 5
```

注意：

1. `BZPOPMIN` 弹出的是**当前 score 最小**的元素，不一定已到期
2. 若 `score > now`，需要把任务 `ZADD` 回去，并 sleep `score-now`（多实例下会有惊群，可加随机抖动）
3. 「弹出后发现没到期再放回」这个空窗期内任务不在队列里，崩溃即丢，风险与 [3.4.2](#342-lua-原子取出风险是丢任务) 相同
4. 更常见的生产写法仍是：**短间隔轮询 + [3.4.3 两阶段抢占](#343-推荐两阶段抢占delaypoll)**

### 3.5 多实例消费者

多个 Worker 同时抢任务时，必须让「取出」这一步原子化，否则会重复执行。三种做法按可靠性排序：

| 做法 | 不重复 | 不丢失 |
|------|--------|--------|
| `ZREM` 返回值判定（见 [3.4.1](#341-先查后删风险是重复消费)） | ✅ | ✅（任务留在队列直到 ZREM 成功） |
| Lua 取出即删（见 [3.4.2](#342-lua-原子取出风险是丢任务)） | ✅ | ❌ |
| [两阶段抢占](#343-推荐两阶段抢占delaypoll) | ✅ | ✅ |

> `ZREM` 返回值判定其实也能做到不丢——只是「先处理还是先抢占」要想清楚：应当**先 `ZREM` 抢到再处理**，抢到后崩溃就退化为丢任务；若**先处理再 `ZREM`**，崩溃则退化为重复执行。两阶段抢占就是为了摆脱这个二选一。

业务层仍建议幂等：关单前检查订单状态，重复执行应安全。

与分布式锁配合（强互斥场景）：

调用链：[delayPoll](#343-推荐两阶段抢占delaypoll) → [lock](distributed-lock.md#41-加锁lock) → 业务 → unlock

多数订单关单用「状态机 CAS / 乐观更新」即可，不必每单加锁。

### 3.6 延迟队列 vs Stream 投递

到期后不直接做重业务，可写入 Stream，复用消费组、ACK、死信能力：

调用链：[delayPoll](#343-推荐两阶段抢占delaypoll) → [xadd](stream-mq.md#41-写入xadd) → Stream 消费者处理

适合「延迟触发 + 可靠消费」组合，也是**最推荐的生产形态**：ZSET 只负责「到点」这一件事，可靠投递、重试、死信全部交给 Stream 的 PEL 机制，不必自己维护 processing 队列与巡检。

### 3.7 延迟队列常见坑

| 坑 | 说明 |
|----|------|
| 先查再删非原子 | 多 Worker **重复消费**（注意：不是丢任务）；用 `ZREM` 返回值抢占或两阶段方案 |
| 取出即删 | 反过来会**丢任务**：任务已离开 ZSET，崩溃后无迹可寻；见 [3.4.2](#342-lua-原子取出风险是丢任务) |
| 只防重复不防丢失 | 两个风险要分别处理，别以为「用了 Lua 就安全了」；要两者兼顾用 [两阶段抢占](#343-推荐两阶段抢占delaypoll) |
| 大 Key | 延期任务堆积过多；按业务拆队列，监控 `ZCARD` |
| 时钟偏差 | score 用秒级一般够用；极端情况用 Redis `TIME` |
| payload 塞 member | member 过大浪费内存；ID + 外置 payload |
| 处理失败不回炉 | 失败后既不重试也不进死信，任务静默消失；要么主动 `ZADD` 退避重试，要么靠可见性超时兜底 |
| 无限回炉 | 有毒任务反复失败反复回炉，占满 Worker；要记回炉次数并转死信 |
| 扫描间隔过大 | 延迟精度差；间隔过大（如 30s）则误差约 30s |
| 和 List 延迟混淆 | `RPOPLPUSH` + 遍历不适合精确「到点」；到点调度用 ZSET |

---

## 4. 两种场景对照

| 对比项 | 排行榜 | 延迟队列 |
|--------|--------|---------|
| score | 业务分（越大/越小越靠前） | 到期时间 |
| 主读命令 | `ZREVRANGE` / `ZREVRANK` | `ZRANGEBYSCORE` / `BZPOPMIN` |
| 主写命令 | `ZADD` / `ZINCRBY` | `ZADD` / `ZREM` |
| 核心风险 | 大 Key、刷分、同分策略 | 重复消费、丢任务、堆积 |
| 裁剪 | 保留 TopN | 控制 `ZCARD`、失败死信 |
| 常组合 | Hash 存详情 | Stream 做到期后可靠消费 |

## 5. 工程落地清单

| 项 | 建议 |
|----|------|
| key 设计 | `rank:{biz}:{period}` / `delay:queue:{biz}` |
| 监控 | 榜：`ZCARD`、截断次数；延迟队列：堆积量、到期未处理量、抢占失败率 |
| 精度 | 延迟秒级用 Unix 秒；毫秒级用 `UnixMilli`，注意 score 浮点 |
| 幂等 | 延迟任务必幂等；排行榜写入口防刷 |
| 持久化 | 关单等关键延迟任务需 AOF，见 [持久化](persistence.md) |
| 降级 | Redis 异常时，延迟关单可兜底用 DB 扫描 `expire_at < now` |

## 6. 最小可用模板

### 6.1 排行榜 TopN

```go
func GetLeaderboard(rdb *redis.Client, key string, n int64) ([]redis.Z, error) {
    return rdb.ZRevRangeWithScores(ctx, key, 0, n-1).Result()
}
```

调用链：[rankUpdate](#22-写入与更新rankupdate) → [rankQuery](#23-查-topn-与自己的名次rankquery)

### 6.2 延迟关单 Worker 骨架

```go
// queue      = delay:{order}:queue
// processing = delay:{order}:processing   （同 hash tag，保证 Cluster 下同 slot）
func RunDelayWorker(rdb *redis.Client, queue, processing string, handle func(taskID string) error) {
    const visibility = 2 * time.Minute // 可见性超时：取单次处理 P99 的 2~3 倍

    // 巡检协程：把超时未 ACK 的任务放回待执行队列
    go func() {
        t := time.NewTicker(30 * time.Second)
        defer t.Stop()
        for range t.C {
            if stuck, err := DelayRecover(rdb, queue, processing, 100); err == nil && len(stuck) > 0 {
                log.Printf("delay worker recovered %d stuck tasks", len(stuck))
            }
        }
    }()

    ticker := time.NewTicker(time.Second)
    defer ticker.Stop()
    for range ticker.C {
        tasks, err := DelayPoll(rdb, queue, processing, 32, visibility)
        if err != nil {
            continue
        }
        for _, id := range tasks {
            if err := handle(id); err != nil {
                // 失败：主动退避重试（比等可见性超时更快）；超过次数应转死信
                _ = rdb.ZRem(ctx, processing, id).Err()
                _ = rdb.ZAdd(ctx, queue, redis.Z{
                    Score:  float64(time.Now().Add(60 * time.Second).Unix()),
                    Member: id,
                }).Err()
                continue
            }
            // 成功才 ACK，任务彻底出队
            _ = DelayAck(rdb, processing, id)
        }
    }
}
```

调用链：[delayOffer](#33-投递delayoffer) → [delayPoll](#343-推荐两阶段抢占delaypoll) → 业务幂等处理 → 成功 `ZREM processing` / 失败退避回炉；超时未 ACK 由巡检兜底

> 若不想自己维护 processing 队列与巡检，把「到期」与「可靠消费」拆开：ZSET 只管到点，到点后 `XADD` 进 [Stream](stream-mq.md)，由消费组的 PEL + `XAUTOCLAIM` 承担重试，见 [3.6](#36-延迟队列-vs-stream-投递)。

## 相关文档

| 文档 | 关系 |
|------|------|
| [Stream 消息队列](stream-mq.md) | 到期后投递到 Stream，由 PEL 承担重试 |
| [限流](rate-limit.md) | 滑动窗口限流同样基于 ZSET |
| [数据类型底层实现](datatype.md) | ZSET 的 listpack / skiplist 双编码与命令复杂度 |
| [大 Key](bigkey.md) | 排行榜与延迟队列不裁剪就会变成大 Key |
| [分布式锁](distributed-lock.md) | 两阶段抢占依赖 Lua 原子性，思路与锁一致 |
| [电商秒杀系统设计](../flash-sale.md) | 秒杀的超时未支付关单依赖延迟队列，[seckill-demo](../demo/seckill-demo/README.md#超时关单库存的最后一次回补) 里有一份租约式实现 |
| [数据库和缓存双写一致性](cache-db-consistency.md) | 延迟队列可用于实现异步延迟双删 |
