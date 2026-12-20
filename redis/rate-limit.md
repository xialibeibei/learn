# Redis 限流

## 1. 适用场景

| 场景 | 说明 |
|------|------|
| 接口防刷 | 同一 IP / 用户单位时间请求上限 |
| 短信 / 验证码 | 如 1 分钟 1 次、1 天 10 次 |
| 开放 API 配额 | 按 AppKey 的 QPS / 日调用量 |
| 秒杀削峰 | 入口层挡住过量流量，保护下游 |
| 第三方调用保护 | 限制调用外部 API 的速率，避免被封 |

> 限流解决的是「请求过多」，分布式锁解决的是「并发互斥」。两者常一起出现，但问题不同。锁见 [分布式锁](distributed-lock.md)。

## 2. 限流维度与指标

| 维度 | 示例 key |
|------|----------|
| IP | `rl:ip:1.2.3.4` |
| 用户 | `rl:user:10086` |
| 接口 | `rl:api:/order/create` |
| 组合 | `rl:user:10086:api:/sms/send` |

常用指标：

| 指标 | 含义 |
|------|------|
| QPS | 每秒请求数 |
| 配额 | 每分钟 / 每天总次数 |
| 并发度 | 同时进行中的请求数（更接近信号量，可用锁或计数实现） |

## 3. 算法对比

| 算法 | 主要数据结构 | 关键字段 / 成员 | 实现成本 | 平滑度 | 突发容忍 | 推荐场景 |
|------|--------------|-----------------|----------|--------|----------|----------|
| [固定窗口](#4-固定窗口incr--ttl) | String | 计数值本身；靠 TTL 划窗口 | 低 | 差（边界突刺） | 窗口切换时可 2 倍突发 | 验证码、日配额 |
| [滑动窗口](#5-滑动窗口zset) | ZSET | member=请求唯一 ID，score=时间戳 | 中 | 好 | 可控（窗口内严格 ≤ limit） | 接口 QPS、防刷 |
| [漏桶](#6-漏桶leaky-bucket) | Hash | `water`（水位）、`last_ms`（上次更新） | 中高 | 好 | ≤ `capacity`（取决于当前水位） | 下游按固定速率消化 |
| [令牌桶](#7-令牌桶token-bucket) | Hash | `tokens`（令牌数）、`last_ms`（上次更新） | 中高 | 好 | ≤ `capacity`（取决于当前令牌数） | 开放 API、网关限流 |

> **重要澄清**：常见说法「漏桶不允许突发、令牌桶允许突发」并不严谨。本文（以及绝大多数 Redis 实现）用的是**计量式**（meter）漏桶——只记水位、超了就拒，不排队。这种实现与令牌桶**数学等价**（`water = capacity - tokens`），两者的突发上限都等于 `capacity`。真正「流出速率恒定」的漏桶必须把请求**排队缓冲**再匀速放行（shaper），Redis 计数器做不到这件事，需要队列 + 消费者定速。详见 [与漏桶的区别](#与漏桶的区别对照)。

选型经验：

1. 简单计数 / 日限额 → 固定窗口
2. 要较准确的「最近 N 秒」→ 滑动窗口
3. 要允许短时突发又控制均速 → 令牌桶（初始满桶）
4. 想让「积压额度随时间恢复」而不是「一上来就能打满」→ 漏桶（初始空桶）
5. 下游必须严格匀速、多余请求要**等待**而非拒绝 → 不要用计数器，改用队列（[Stream](stream-mq.md) / [ZSET 延迟队列](zset-rank-delay.md)）+ 定速消费者

## 4. 固定窗口：`INCR` + TTL

### 4.1 原理

把时间切成固定窗口（如每 60 秒）。窗口内计数，超过阈值拒绝；窗口结束靠 TTL 自动清零。

### 4.2 实现：[fixedWindowLimit](#42-实现fixedwindowlimit)

调用链：[fixedWindowLimit](#42-实现fixedwindowlimit) → `INCR` → 首次设置 `EXPIRE` → 判断是否超限

```bash
# 伪流程
INCR rl:user:10086:sms
# 若返回值为 1，说明是窗口内第一次，设置过期
EXPIRE rl:user:10086:sms 60
# 若计数值 > limit，则拒绝
```

问题：`INCR` 与 `EXPIRE` 非原子。若进程在 `INCR` 后、`EXPIRE` 前崩溃，key 可能永不过期。

推荐用 Lua 保证原子性：

```lua
-- KEYS[1] = rate limit key
-- ARGV[1] = limit
-- ARGV[2] = window seconds
local limit = tonumber(ARGV[1])
local window = tonumber(ARGV[2])

local current = tonumber(redis.call("GET", KEYS[1]) or "0")
if current >= limit then
    -- 已超限：直接拒绝，不再累加，避免计数无限膨胀
    return 0
end

current = redis.call("INCR", KEYS[1])
if current == 1 or redis.call("TTL", KEYS[1]) < 0 then
    -- 首次写入要设窗口；TTL<0 兜底修复「历史遗留的无过期 key」
    redis.call("EXPIRE", KEYS[1], window)
end
return 1
```

两个容易漏掉的细节：

| 细节 | 为什么 |
|------|--------|
| 超限后不再 `INCR` | 否则被拒请求也累加，计数值会远超 limit；若后续想用该值做「超限倍数告警 / 封禁判定」会失真 |
| `TTL < 0` 时补 `EXPIRE` | 只判 `current == 1` 的写法有个漏洞：一旦 key 因历史 bug、手工 `SET`、`PERSIST` 等原因存在且无 TTL，就永远补不上过期时间，该维度被永久限死 |

> 若业务确实需要「统计被拒次数」，请用独立的计数 key（如 `rl:reject:...`），不要让限流计数器承担两种语义。

伪代码：

```go
const fixedWindowScript = `
local limit = tonumber(ARGV[1])
local window = tonumber(ARGV[2])
local current = tonumber(redis.call("GET", KEYS[1]) or "0")
if current >= limit then
    return 0
end
current = redis.call("INCR", KEYS[1])
if current == 1 or redis.call("TTL", KEYS[1]) < 0 then
    redis.call("EXPIRE", KEYS[1], window)
end
return 1`

func FixedWindowLimit(rdb *redis.Client, key string, limit, windowSec int64) (bool, error) {
    n, err := rdb.Eval(ctx, fixedWindowScript, []string{key}, limit, windowSec).Int()
    return n == 1, err
}
```

### 4.3 边界突刺问题

假设 limit=100 / 60s：

1. 第 59 秒打满 100
2. 第 61 秒进入新窗口，又可打 100
3. 约 2 秒内实际打出 200 → **窗口边界突刺**

日配额、验证码等对突刺不敏感时可用；对 QPS 敏感时改用滑动窗口或令牌桶。

## 5. 滑动窗口：ZSET

### 5.1 原理

用 ZSET 存每个请求的时间戳：

| 组成 | 含义 |
|------|------|
| key | 限流键 |
| member | 请求唯一 ID（UUID / 雪花） |
| score | 请求毫秒时间戳 |

只统计「现在往前 `window` 毫秒」内的成员数。

#### 示例：1 秒内最多 3 次

假设：

| 参数 | 值 |
|------|-----|
| key | `rl:user:10086:api:/order` |
| window | `1000ms` |
| limit | `3` |

时间线总览（score = 请求到达的毫秒时间戳；`now - window` 为清理阈值）：

| 时刻 (ms) | 请求 member | 清理阈值 `now-window` | 窗口内已有 | 窗口计数 | 结果 |
|-----------|-------------|----------------------|------------|----------|------|
| 1000 | `r1` | 0 | 无 | 0 → 1 | 通过 |
| 1200 | `r2` | 200 | `r1` | 1 → 2 | 通过 |
| 1500 | `r3` | 500 | `r1,r2` | 2 → 3 | 通过 |
| 1800 | `r4` | 800 | `r1,r2,r3` | 3 | **拒绝** |
| 2100 | `r5` | 1100 | 清掉 `r1` 后剩 `r2,r3` | 2 → 3 | 通过 |

下面按时刻给出**真实执行指令**（生产中应包进同一段 Lua，此处拆开便于对照）。key 统一为 `rl:user:10086:api:/order`。

**t=1000，请求 `r1` → 通过**

```bash
ZREMRANGEBYSCORE rl:user:10086:api:/order 0 0
# 目的：清理窗口外旧请求（score∈[0, now-window]，此时阈值为 0）
# 返回：(integer) 0  —— 无可删成员

ZCARD rl:user:10086:api:/order
# 目的：统计当前窗口内请求数，用于和 limit=3 比较
# 返回：(integer) 0  —— 未超限，允许写入

ZADD rl:user:10086:api:/order 1000 r1
# 目的：记录本次请求（score=到达时间，member=唯一请求 ID）
# 返回：(integer) 1  —— 新增 1 个成员

PEXPIRE rl:user:10086:api:/order 1000
# 目的：给限流 key 本身续期，避免长期无人访问时 key 常驻内存
# 返回：(integer) 1

ZRANGE rl:user:10086:api:/order 0 -1 WITHSCORES
# 目的：仅用于演示查看当前窗口内容（限流逻辑本身不需要）
# 返回：r1=1000
```

**t=1200，请求 `r2` → 通过**

```bash
ZREMRANGEBYSCORE rl:user:10086:api:/order 0 200
# 目的：清理 score<=200 的过期请求，保证只保留最近 1000ms 内的记录
# 返回：(integer) 0  —— r1 的 score=1000 > 200，未删除

ZCARD rl:user:10086:api:/order
# 目的：统计窗口内请求数
# 返回：(integer) 1  —— 1 < 3，允许写入

ZADD rl:user:10086:api:/order 1200 r2
# 目的：写入本次请求 r2
# 返回：(integer) 1

PEXPIRE rl:user:10086:api:/order 1000
# 目的：刷新 key 过期时间，防止限流键泄漏

ZRANGE rl:user:10086:api:/order 0 -1 WITHSCORES
# 目的：演示查看当前窗口（非限流必需）
# 返回：r1=1000, r2=1200
```

**t=1500，请求 `r3` → 通过**

```bash
ZREMRANGEBYSCORE rl:user:10086:api:/order 0 500
# 目的：清理 score<=500 的窗口外请求
# 返回：(integer) 0  —— r1/r2 都还在窗口内

ZCARD rl:user:10086:api:/order
# 目的：统计窗口内请求数
# 返回：(integer) 2  —— 2 < 3，允许写入

ZADD rl:user:10086:api:/order 1500 r3
# 目的：写入本次请求 r3，窗口计数变为 3（已达上限）
# 返回：(integer) 1

PEXPIRE rl:user:10086:api:/order 1000
# 目的：刷新 key 过期时间

ZRANGE rl:user:10086:api:/order 0 -1 WITHSCORES
# 目的：演示查看当前窗口（非限流必需）
# 返回：r1=1000, r2=1200, r3=1500
```

**t=1800，请求 `r4` → 拒绝**

```bash
ZREMRANGEBYSCORE rl:user:10086:api:/order 0 800
# 目的：清理 score<=800 的窗口外请求
# 返回：(integer) 0  —— r1/r2/r3 均未滑出窗口

ZCARD rl:user:10086:api:/order
# 目的：统计窗口内请求数，判断是否超限
# 返回：(integer) 3  —— count >= limit，拒绝本次请求，不再执行 ZADD

ZRANGE rl:user:10086:api:/order 0 -1 WITHSCORES
# 目的：演示确认拒绝后 ZSET 未变化（非限流必需）
# 返回：r1=1000, r2=1200, r3=1500
```

**t=2100，请求 `r5` → 通过**

```bash
ZREMRANGEBYSCORE rl:user:10086:api:/order 0 1100
# 目的：清理 score<=1100 的窗口外请求（r1=1000 已滑出）
# 返回：(integer) 1  —— 删除了 r1

ZCARD rl:user:10086:api:/order
# 目的：统计清理后的窗口内请求数
# 返回：(integer) 2  —— 剩 r2、r3，2 < 3，允许写入

ZADD rl:user:10086:api:/order 2100 r5
# 目的：写入本次请求 r5
# 返回：(integer) 1

PEXPIRE rl:user:10086:api:/order 1000
# 目的：刷新 key 过期时间
# 返回：(integer) 1

ZRANGE rl:user:10086:api:/order 0 -1 WITHSCORES
# 目的：演示查看最终窗口内容（非限流必需）
# 返回：r2=1200, r3=1500, r5=2100
```

和固定窗口的差别：固定窗口在「整秒切换」时可能连续放过接近 `2 * limit` 的请求；滑动窗口始终看**最近 1000ms**，`1800` 被拒、`2100` 才能过，边界突刺更小。

### 5.2 实现：[slidingWindowLimit](#52-实现slidingwindowlimit)

调用链：[slidingWindowLimit](#52-实现slidingwindowlimit) → Lua：`ZREMRANGEBYSCORE` 清过期 → `ZCARD` 计数 → 未超限则 `ZADD` + `PEXPIRE`

```lua
-- KEYS[1] = rate limit key
-- ARGV[1] = now_ms
-- ARGV[2] = window_ms
-- ARGV[3] = limit
-- ARGV[4] = member（唯一请求 ID）
local key = KEYS[1]
local now = tonumber(ARGV[1])
local window = tonumber(ARGV[2])
local limit = tonumber(ARGV[3])
local member = ARGV[4]

redis.call("ZREMRANGEBYSCORE", key, 0, now - window)
local count = redis.call("ZCARD", key)
if count >= limit then
    return 0
end
redis.call("ZADD", key, now, member)
redis.call("PEXPIRE", key, window)
return 1
```

伪代码：

```go
func SlidingWindowLimit(rdb *redis.Client, key, member string, limit int64, window time.Duration) (bool, error) {
    now := time.Now().UnixMilli()
    n, err := rdb.Eval(ctx, slidingWindowScript, []string{key},
        now, window.Milliseconds(), limit, member).Int()
    return n == 1, err
}
```

### 5.3 注意点

| 点 | 说明 |
|----|------|
| member 唯一 | 同一毫秒并发时，score 可相同，member 不能相同，否则会覆盖 |
| 内存 | 高 QPS × 长窗口会堆积大量 member，接近大 Key 风险（见 [大 Key](bigkey.md)） |
| 时钟 | 依赖客户端传入 `now`；多机时钟偏差大会误判，尽量用 Redis `TIME` 或统一授时 |

用 Redis 服务端时间（减少客户端时钟偏差）：

```lua
local time = redis.call("TIME")
local now = tonumber(time[1]) * 1000 + math.floor(tonumber(time[2]) / 1000)
```

## 6. 漏桶（Leaky Bucket）

### 6.1 原理

请求进入桶（水位 +1）；桶按固定速率 `rate` 漏水。加水会超过容量 `capacity` 则拒绝。

这里要区分漏桶的两种形态，它们常被混为一谈：

| 形态 | 做法 | 超量请求 | Redis 能否实现 |
|------|------|----------|----------------|
| **计量式**（meter，本文实现） | 只维护水位，判断能否加水 | **立即拒绝** | 能，Hash + Lua |
| **整形式**（shaper） | 请求真的排进队列，由消费者按 `rate` 匀速取出 | **排队等待** | 计数器做不到，需队列（[Stream](stream-mq.md) / [ZSET 延迟队列](zset-rank-delay.md)）+ 定速消费者 |

下文实现的是**计量式**。它约束的是「平均速率 + 最大积压量」，而不是「让下游收到的流量绝对均匀」——被拒的请求不会被平滑，而是直接丢掉。

### 6.2 简化模型

用「水位 + 上次漏水时间」描述：

1. 按距上次的时间差，计算应漏出的量，降低水位
2. 若水位 + 1 <= 容量，则接入，水位 +1
3. 否则拒绝（水位仍按时间漏出，但不加水）

可用 Hash 存 `water`、`last_ms`，整段逻辑放 Lua（保证原子）。

核心公式：

```text
leaked = (now_ms - last_ms) / 1000 * rate
water  = max(0, water - leaked)
若 water + 1 <= capacity → 通过，water = water + 1
否则 → 拒绝（water / last_ms 仍要写回，避免下次重复扣漏）
last_ms = now_ms
```

> 注意：计量式漏桶**同样允许突发**，突发上限就是 `capacity`（下面 6.3 的示例里 `r1~r3` 在 200ms 内连续通过 3 个即为证）。它与令牌桶的真实差别只在「初始状态」与「参数直觉」，二者完整对照见 [与漏桶的区别](#与漏桶的区别对照)。

### 6.3 示例：容量 3，每秒漏出 1

假设：

| 参数 | 值 |
|------|-----|
| key | `rl:leaky:user:10086` |
| capacity | `3`（桶最多积压 3） |
| rate | `1`（每秒漏出 1，即下游匀速处理能力） |
| 存储 | Hash：`water`（水位）、`last_ms`（上次更新时间） |

时间线总览：

| 时刻 (ms) | 请求 | Δt (ms) | 漏出量 | 加水前水位 | 结果 | 最终水位 |
|-----------|------|---------|--------|------------|------|----------|
| 1000 | `r1` | — | 0 | 0 | 通过 | 1 |
| 1100 | `r2` | 100 | 0.1 | 0.9 | 通过 | 1.9 |
| 1200 | `r3` | 100 | 0.1 | 1.8 | 通过 | 2.8 |
| 1300 | `r4` | 100 | 0.1 | 2.7 | **拒绝**（2.7+1 > 3） | 2.7 |
| 2300 | `r5` | 1000 | 1.0 | 1.7 | 通过 | 2.7 |

下面按时刻给出**真实执行指令**（生产中应包进同一段 Lua；此处拆开便于对照）。小数水位用字符串写入 Hash。

**t=1000，请求 `r1` → 通过（初始化）**

```bash
HMGET rl:leaky:user:10086 water last_ms
# 目的：读取当前水位与上次更新时间
# 返回：(nil) (nil)  —— 首次请求，按 water=0、last_ms=now 初始化

# 计算（客户端/Lua 内完成，非 Redis 命令）：
#   leaked = 0
#   water  = 0
#   0 + 1 <= 3 → 通过，water = 1，last_ms = 1000

HSET rl:leaky:user:10086 water 1 last_ms 1000
# 目的：写回加水后的水位与时间戳
# 返回：(integer) 2  —— 新建了 water、last_ms 两个 field（HSET 返回新增字段数，非 OK）

PEXPIRE rl:leaky:user:10086 4000
# 目的：给限流 key 续期，避免长期无人访问时 key 常驻内存
# （TTL 可取大约 capacity/rate 的数倍，这里示例 4s）
```

**t=1100，请求 `r2` → 通过**

```bash
HMGET rl:leaky:user:10086 water last_ms
# 目的：读取水位与上次时间
# 返回："1" "1000"

# 计算：
#   delta  = 1100 - 1000 = 100
#   leaked = 100 / 1000 * 1 = 0.1
#   water  = max(0, 1 - 0.1) = 0.9
#   0.9 + 1 <= 3 → 通过，water = 1.9，last_ms = 1100

HSET rl:leaky:user:10086 water 1.9 last_ms 1100
# 目的：写回漏水并加水后的状态

PEXPIRE rl:leaky:user:10086 4000
# 目的：刷新 key 过期时间
```

**t=1200，请求 `r3` → 通过**

```bash
HMGET rl:leaky:user:10086 water last_ms
# 目的：读取水位与上次时间
# 返回："1.9" "1100"

# 计算：
#   delta  = 100，leaked = 0.1
#   water  = max(0, 1.9 - 0.1) = 1.8
#   1.8 + 1 <= 3 → 通过，water = 2.8，last_ms = 1200

HSET rl:leaky:user:10086 water 2.8 last_ms 1200
# 目的：写回状态（水位接近桶满）

PEXPIRE rl:leaky:user:10086 4000
# 目的：刷新 key 过期时间
```

**t=1300，请求 `r4` → 拒绝**

```bash
HMGET rl:leaky:user:10086 water last_ms
# 目的：读取水位与上次时间
# 返回："2.8" "1200"

# 计算：
#   delta  = 100，leaked = 0.1
#   water  = max(0, 2.8 - 0.1) = 2.7
#   2.7 + 1 = 3.7 > 3 → 拒绝，不加水
#   但仍要写回 water=2.7、last_ms=1300（时间漏出已发生，避免下次重复扣）

HSET rl:leaky:user:10086 water 2.7 last_ms 1300
# 目的：只更新「漏水后的水位 + 时间」，不加本次请求

PEXPIRE rl:leaky:user:10086 4000
# 目的：刷新 key 过期时间

HGETALL rl:leaky:user:10086
# 目的：演示查看拒绝后状态（非限流必需）
# 返回：water=2.7，last_ms=1300
```

**t=2300，请求 `r5` → 通过**

```bash
HMGET rl:leaky:user:10086 water last_ms
# 目的：读取水位与上次时间
# 返回："2.7" "1300"

# 计算：
#   delta  = 2300 - 1300 = 1000
#   leaked = 1000 / 1000 * 1 = 1.0
#   water  = max(0, 2.7 - 1.0) = 1.7
#   1.7 + 1 <= 3 → 通过，water = 2.7，last_ms = 2300

HSET rl:leaky:user:10086 water 2.7 last_ms 2300
# 目的：写回漏水并加水后的状态
# 说明：空等 1 秒漏掉 1 个名额后，才能再接入

PEXPIRE rl:leaky:user:10086 4000
# 目的：刷新 key 过期时间

HGETALL rl:leaky:user:10086
# 目的：演示查看最终状态（非限流必需）
# 返回：water=2.7，last_ms=2300
```

要点：

1. `r1~r3` 在 200ms 内连续通过——**空桶起步时同样存在突发**，上限就是 `capacity`（3 个）；超出 `capacity` 的部分（`r4`）才被拒
2. 被拒后不能「空转不写 `last_ms`」，否则下次会把同一段时间的漏出量算两次
3. `r5` 等到漏出 1 个名额后才通过，体现**平均速率受 `rate` 约束**；注意被拒的 `r4` 并没有被「延后放行」，而是直接丢弃——这就是计量式与整形式的区别

### 6.4 实现：[leakyBucketLimit](#64-实现leakybucketlimit)

调用链：[leakyBucketLimit](#64-实现leakybucketlimit) → Lua：读 Hash → 按时间漏水 → 判断是否加水 → `HMSET` 写回

```lua
-- KEYS[1] = rate limit key
-- ARGV[1] = capacity
-- ARGV[2] = rate（每秒漏出量）
-- ARGV[3] = now_ms
local key = KEYS[1]
local capacity = tonumber(ARGV[1])
local rate = tonumber(ARGV[2])
local now = tonumber(ARGV[3])

-- 入参校验：rate/capacity 必须为正，否则后面 capacity/rate 会除零，PEXPIRE 收到 inf 直接报错
if not capacity or capacity <= 0 or not rate or rate <= 0 or not now then
    return redis.error_reply("invalid args: capacity/rate must be > 0")
end

local data = redis.call("HMGET", key, "water", "last_ms")
local water = tonumber(data[1])
local last = tonumber(data[2])

if water == nil or last == nil then
    water = 0
    last = now
end

local delta = math.max(0, now - last)
local leaked = (delta / 1000.0) * rate
water = math.max(0, water - leaked)

local allowed = 0
if water + 1 <= capacity then
    water = water + 1
    allowed = 1
end

-- HMSET 自 Redis 4.0 起已 deprecated，统一用 HSET 的多字段形式
redis.call("HSET", key, "water", water, "last_ms", now)
-- TTL：按排空整桶耗时的 2 倍左右续期
local ttl = math.ceil((capacity / rate) * 1000) * 2
redis.call("PEXPIRE", key, ttl)
return allowed
```

> 注：`HSET` 支持多组 field-value 是 Redis 4.0 引入的；若必须兼容 3.x，才继续用 `HMSET`。

伪代码：

```go
func LeakyBucketLimit(rdb *redis.Client, key string, capacity, rate float64) (bool, error) {
    now := time.Now().UnixMilli()
    n, err := rdb.Eval(ctx, leakyBucketScript, []string{key}, capacity, rate, now).Int()
    return n == 1, err
}
```

## 7. 令牌桶（Token Bucket）

### 7.1 原理

桶中按速率放入令牌；每次请求取 1 个令牌。桶满不再增加。短时突发可消耗桶内存量令牌。

| 参数 | 含义 |
|------|------|
| `rate` | 每秒产生令牌数 |
| `capacity` | 桶容量（最大突发） |
| `tokens` | 当前令牌数 |
| `last_ms` | 上次更新时间 |

核心公式：

```text
filled = min(capacity, tokens + (now_ms - last_ms) / 1000 * rate)
若 filled >= requested → 通过，tokens = filled - requested
否则 → 拒绝，tokens = filled（只补齐、不扣令牌）
last_ms = now_ms
```

#### 与漏桶的区别（对照）

先纠正一个流传很广的错误结论：**「漏桶不允许突发、令牌桶允许突发」是不成立的**（至少对 Redis 里这两种计数器实现不成立）。

把两段核心公式放在一起看就很清楚：

```text
漏桶：  water  = max(0, water - 流逝时间 * rate)          若 water + 1 <= capacity  → 通过
令牌桶：tokens = min(capacity, tokens + 流逝时间 * rate)   若 tokens - 1 >= 0        → 通过
```

令 `water = capacity - tokens`，两组公式可以互相推出——**它们是同一个算法的两种记账视角**（一个记「已用掉多少」，一个记「还剩多少」）。因此突发能力都等于 `capacity`，平均速率都收敛到 `rate`。

真实差别只有三点：

| 维度 | 漏桶 | 令牌桶 |
|------|------|--------|
| 记账视角 | 记**已占用**（水位，越大越接近拒绝） | 记**剩余额度**（令牌，越小越接近拒绝） |
| `rate` 含义 | 每秒**漏出/释放**多少占用 | 每秒**补充**多少令牌 |
| 惯用初始状态 | 水位 0（空桶）→ 冷启动时也能立刻突发 `capacity` 个 | 令牌 = capacity（满桶）→ 冷启动时也能立刻突发 `capacity` 个 |
| 拒绝时的写回 | 仍写回漏水后的 `water` 与 `last_ms` | 仍写回补齐后的 `tokens` 与 `last_ms` |
| Redis 结构 | Hash：`water` + `last_ms` | Hash：`tokens` + `last_ms` |
| 参数直觉 | 「最多允许积压多少」 | 「最多允许攒多少额度」 |

同参对照（容量 3、速率 1/秒，均为冷启动）：

- **令牌桶**：连过 3 个（`r1~r3`），第 4 个被拒，等 1 秒补 1 个令牌后再放 1 个（见 [7.2 示例](#72-示例容量-3每秒产生-1-个令牌)）
- **漏桶**：同样连过 3 个（`r1~r3`），第 4 个被拒，等 1 秒漏出 1 个名额后再放 1 个（见 [6.3 示例](#63-示例容量-3每秒漏出-1)）

两者行为一致，这正说明它们等价。

那什么时候才是真正的「漏桶 vs 令牌桶」之选？

| 需求 | 该选什么 |
|------|----------|
| 超量请求**直接拒绝**（返回 429） | 漏桶 / 令牌桶任选，按团队习惯即可；令牌桶的参数语义更直观 |
| 超量请求**排队等待**、下游收到严格匀速流量 | 都不行，必须上**队列 + 定速消费者**（[Stream](stream-mq.md) / [ZSET 延迟队列](zset-rank-delay.md)） |
| 不希望冷启动就被打满 `capacity` | 初始化时把令牌桶的 `tokens` 设为 0（或漏桶 `water` 设为 `capacity`），用「预热」代替满桶 |

> 结论：选型的关键不是「漏桶还是令牌桶」，而是「**超量请求是拒绝还是排队**」以及「`capacity` 定多大」。

### 7.2 示例：容量 3，每秒产生 1 个令牌

假设：

| 参数 | 值 |
|------|-----|
| key | `rl:token:user:10086` |
| capacity | `3`（最多积攒 3 个令牌，即最大突发） |
| rate | `1`（每秒产生 1 个令牌） |
| requested | `1`（每次请求消耗 1 个） |
| 存储 | Hash：`tokens`、`last_ms` |

时间线总览（`r1~r4` 在同一毫秒连打，演示突发；`r5` 隔 1 秒等令牌补齐）：

| 时刻 (ms) | 请求 | Δt (ms) | 补齐后令牌 | 结果 | 最终令牌 |
|-----------|------|---------|------------|------|----------|
| 1000 | `r1` | —（初始化满桶） | 3 | 通过 | 2 |
| 1000 | `r2` | 0 | 2 | 通过 | 1 |
| 1000 | `r3` | 0 | 1 | 通过 | 0 |
| 1000 | `r4` | 0 | 0 | **拒绝** | 0 |
| 2000 | `r5` | 1000 | 1 | 通过 | 0 |

下面按时刻给出**真实执行指令**（生产中应包进同一段 Lua；此处拆开便于对照）。

**t=1000，请求 `r1` → 通过（初始化满桶）**

```bash
HMGET rl:token:user:10086 tokens last_ms
# 目的：读取当前令牌数与上次更新时间
# 返回：(nil) (nil)  —— 首次请求，按 tokens=capacity=3、last_ms=now 初始化

# 计算（客户端/Lua 内完成，非 Redis 命令）：
#   filled = 3
#   3 >= 1 → 通过，tokens = 3 - 1 = 2，last_ms = 1000

HSET rl:token:user:10086 tokens 2 last_ms 1000
# 目的：写回扣令牌后的状态
# 返回：(integer) 2  —— 新建了 tokens、last_ms 两个 field（后续更新已有 field 时返回 0）

PEXPIRE rl:token:user:10086 6000
# 目的：给限流 key 续期，避免长期无人访问时 key 常驻内存
# （TTL 可取大约 capacity/rate 的数倍，这里示例 6s）
```

**t=1000，请求 `r2` → 通过（消耗突发额度）**

```bash
HMGET rl:token:user:10086 tokens last_ms
# 目的：读取令牌与上次时间
# 返回："2" "1000"

# 计算：
#   delta  = 1000 - 1000 = 0
#   filled = min(3, 2 + 0) = 2
#   2 >= 1 → 通过，tokens = 1，last_ms = 1000

HSET rl:token:user:10086 tokens 1 last_ms 1000
# 目的：写回再扣 1 个令牌后的状态

PEXPIRE rl:token:user:10086 6000
# 目的：刷新 key 过期时间
```

**t=1000，请求 `r3` → 通过（突发打光）**

```bash
HMGET rl:token:user:10086 tokens last_ms
# 目的：读取令牌与上次时间
# 返回："1" "1000"

# 计算：
#   filled = min(3, 1 + 0) = 1
#   1 >= 1 → 通过，tokens = 0，last_ms = 1000

HSET rl:token:user:10086 tokens 0 last_ms 1000
# 目的：写回状态（桶内令牌已耗尽）

PEXPIRE rl:token:user:10086 6000
# 目的：刷新 key 过期时间
```

**t=1000，请求 `r4` → 拒绝**

```bash
HMGET rl:token:user:10086 tokens last_ms
# 目的：读取令牌与上次时间
# 返回："0" "1000"

# 计算：
#   filled = min(3, 0 + 0) = 0
#   0 < 1 → 拒绝，不扣令牌（本来也没有）
#   仍要写回 tokens=0、last_ms=1000（补齐逻辑已执行，保持时间基准）

HSET rl:token:user:10086 tokens 0 last_ms 1000
# 目的：拒绝时也写回补齐后的令牌数与时间，避免时间基准漂移

PEXPIRE rl:token:user:10086 6000
# 目的：刷新 key 过期时间

HGETALL rl:token:user:10086
# 目的：演示查看拒绝后状态（非限流必需）
# 返回：tokens=0，last_ms=1000
```

**t=2000，请求 `r5` → 通过（等待补令牌）**

```bash
HMGET rl:token:user:10086 tokens last_ms
# 目的：读取令牌与上次时间
# 返回："0" "1000"

# 计算：
#   delta  = 2000 - 1000 = 1000
#   filled = min(3, 0 + 1000/1000 * 1) = 1
#   1 >= 1 → 通过，tokens = 0，last_ms = 2000

HSET rl:token:user:10086 tokens 0 last_ms 2000
# 目的：写回「补 1 个再花掉」后的状态
# 说明：空等 1 秒产生 1 个令牌后，才能再接入

PEXPIRE rl:token:user:10086 6000
# 目的：刷新 key 过期时间

HGETALL rl:token:user:10086
# 目的：演示查看最终状态（非限流必需）
# 返回：tokens=0，last_ms=2000
```

要点：

1. 初始化为**满桶**，`r1~r3` 可瞬间通过——这就是突发能力（burst），上限 = `capacity`
2. `r4` 被拒：突发额度花光后，必须等 `rate` 补令牌
3. 与 [6.3 漏桶示例](#63-示例容量-3每秒漏出-1) 对比可见，两者放行/拒绝的时刻完全一致——**等价**，不存在「漏桶抑制突发」这回事
4. 拒绝时也要写回 `tokens` / `last_ms`，否则时间基准错乱，补令牌会不准
5. 不想让冷启动就打满突发，可把首次 `tokens` 初始化为 0（预热）而非 `capacity`

### 7.3 实现：[tokenBucketLimit](#73-实现tokenbucketlimit)

调用链：[tokenBucketLimit](#73-实现tokenbucketlimit) → Lua：读 Hash → 按时间补令牌 → 判断是否扣令牌 → `HMSET` 写回

```lua
-- KEYS[1] = rate limit key
-- ARGV[1] = capacity
-- ARGV[2] = rate（每秒令牌数）
-- ARGV[3] = now_ms
-- ARGV[4] = requested（本次需要的令牌，通常 1）
local key = KEYS[1]
local capacity = tonumber(ARGV[1])
local rate = tonumber(ARGV[2])
local now = tonumber(ARGV[3])
local requested = tonumber(ARGV[4])

-- 入参校验：rate/capacity 必须为正，否则 capacity/rate 除零会让 PEXPIRE 收到 inf 而报错
if not capacity or capacity <= 0 or not rate or rate <= 0 or not now then
    return redis.error_reply("invalid args: capacity/rate must be > 0")
end
if not requested or requested <= 0 or requested > capacity then
    -- requested > capacity 时永远无法满足，属调用方参数错误，应尽早暴露
    return redis.error_reply("invalid args: requested must be in (0, capacity]")
end

local ttl = math.ceil((capacity / rate) * 1000) * 2
local data = redis.call("HMGET", key, "tokens", "last_ms")
local tokens = tonumber(data[1])
local last = tonumber(data[2])

if tokens == nil or last == nil then
    tokens = capacity
    last = now
end

local delta = math.max(0, now - last)
local filled = math.min(capacity, tokens + (delta / 1000.0) * rate)
if filled < requested then
    redis.call("HSET", key, "tokens", filled, "last_ms", now)
    redis.call("PEXPIRE", key, ttl)
    return 0
end

tokens = filled - requested
redis.call("HSET", key, "tokens", tokens, "last_ms", now)
redis.call("PEXPIRE", key, ttl)
return 1
```

伪代码：

```go
func TokenBucketLimit(rdb *redis.Client, key string, capacity, rate float64) (bool, error) {
    now := time.Now().UnixMilli()
    n, err := rdb.Eval(ctx, tokenBucketScript, []string{key}, capacity, rate, now, 1).Int()
    return n == 1, err
}
```

工程上常见默认：`capacity = rate`（约 1 秒突发）或 `capacity = 2 * rate`。

## 8. 错误写法与常见坑

### 8.1 `INCR` 后忘记设过期

计数 key 永驻，限流永久卡死或内存泄漏。

### 8.2 先 `GET` 再 `INCR`

非原子，并发下会超发。计数、判断、写回必须在同一 Lua / 单命令路径完成。

### 8.3 滑动窗口 member 用固定值

```bash
ZADD rl:api:/x <timestamp> req
```

同一 member 会覆盖旧 score，统计失真。member 必须唯一。

### 8.4 限流 key 过粗

整站共用一个 key → 误伤所有用户；应按 IP / 用户 / 接口组合细化。

### 8.5 Cluster 跨 slot

限流 Lua 一般只碰一个 key，天然单 slot。若脚本访问多个 key，需用 hash tag，如 `{user:10086}:rl:sms`。

## 9. 与网关 / 本地限流的分工

| 层级 | 工具 | 职责 |
|------|------|------|
| 边缘 / 网关 | Nginx `limit_req`、Kong、APISIX | 粗粒度 IP / 路由限流，挡掉明显恶意流量 |
| 服务集群 | Redis 限流 | 多实例共享配额，用户级 / 业务级精确控制 |
| 单机 | Guava `RateLimiter`（令牌桶）、Go `golang.org/x/time/rate`（令牌桶） | 保护本机资源，减少 Redis 往返 |

推荐：**网关粗限流 + Redis 精细限流 + 单机兜底**。不是所有请求都打 Redis。

## 10. 工程落地清单

| 项 | 建议 |
|----|------|
| 返回语义 | 区分「限流拒绝」与「系统错误」；HTTP 用 429 |
| 响应头 | 可返回 `X-RateLimit-Limit` / `Remaining` / `Retry-After` |
| 降级 | Redis 超时或不可用时，明确策略：放行 / 本地限流 / 拒绝 |
| 可观测 | 拒绝次数、通过次数、脚本耗时、热点 key |
| 热 key | 超高 QPS 的全局限流键可能成热 key，可本地令牌桶 + Redis 间歇同步 |
| 多级配额 | 如「1 分钟 1 次」+「1 天 10 次」用两个 key，都通过才放行 |
| 与锁配合 | 秒杀：先限流削峰，再扣库存 / 加锁（见 [分布式锁](distributed-lock.md)） |

## 11. 算法选择速查

```mermaid
flowchart TD
    A[需要限流] --> B{超量请求怎么处理?}
    B -->|排队等待，下游要严格匀速| C[队列 + 定速消费者<br/>Stream / ZSET 延迟队列]
    B -->|直接拒绝 429| D{是否在意窗口边界突刺?}
    D -->|不在意，实现要简单| E[固定窗口 INCR]
    D -->|在意| F{QPS 是否很高且窗口很长?}
    F -->|是，ZSET 内存压力大| G[令牌桶 / 漏桶<br/>二者等价，按习惯选]
    F -->|否| H[滑动窗口 ZSET]
```

> 注意第一个判断条件：真正区分「漏桶 vs 令牌桶」意义不大（两者等价），有意义的分叉是**超量请求拒绝还是排队**。

## 12. 最小可用模板（固定窗口，Go）

```go
func AllowFixedWindow(rdb *redis.Client, key string, limit, windowSec int64) (bool, error) {
    const script = `
local limit = tonumber(ARGV[1])
local window = tonumber(ARGV[2])
local current = tonumber(redis.call("GET", KEYS[1]) or "0")
if current >= limit then
    return 0
end
current = redis.call("INCR", KEYS[1])
if current == 1 or redis.call("TTL", KEYS[1]) < 0 then
    redis.call("EXPIRE", KEYS[1], window)
end
return 1`
    n, err := rdb.Eval(context.Background(), script, []string{key}, limit, windowSec).Int()
    return n == 1, err
}
```

验证码这类场景通常足够；接口 QPS 建议升级到 [slidingWindowLimit](#52-实现slidingwindowlimit) 或 [tokenBucketLimit](#73-实现tokenbucketlimit)。

## 相关文档

| 文档 | 关系 |
|------|------|
| [缓存穿透、击穿、雪崩](cache-avalanche.md) | 缓存失效时限制回源 DB 的并发 |
| [热 Key](hotkey.md) | 全局限流键本身就是典型热 Key，需要打散 |
| [分布式锁](distributed-lock.md) | 同为 Lua 原子操作的典型应用 |
| [ZSET 排行榜与延迟队列](zset-rank-delay.md) | 滑动窗口与延迟队列都基于 ZSET |
| [集群槽位](cluster-slots.md) | Cluster 下限流脚本需用 hash tag 保证同槽 |
| [电商秒杀系统设计](../flash-sale.md) | 秒杀是多维度限流叠加的典型落地场景 |
| [Redis 入口](README.md#为什么有时要用-lua-脚本) | 为什么限流必须用 Lua |
