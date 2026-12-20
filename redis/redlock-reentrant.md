# Redis Redlock 与可重入锁

基础加解锁（`SET NX EX` + Lua）见 [分布式锁](distributed-lock.md)。本文展开两个进阶主题：**可重入锁**与 **Redlock**。

## 1. 场景对照

| 能力 | 适用场景 | 不适用 |
|------|----------|--------|
| 普通锁 | 下单互斥、缓存重建、定时任务防重 | — |
| [可重入锁](#2-可重入锁) | 同线程/同协程嵌套调用临界区；移植「本地可重入锁」逻辑 | 不同线程互斥（可重入解决不了这点） |
| [Redlock](#3-redlock) | 多独立 Redis 节点上提高锁可用性/安全性（有争议） | 未评估时钟与 GC 风险的资金级强一致 |

选型建议：默认普通锁 → 有嵌套需求再可重入 → 强一致优先 DB/etcd，慎用 Redlock。

---

## 2. 可重入锁

### 2.1 为什么需要

同一执行流两次进入需要同一把锁的代码时，不可重入锁会自我死锁：

```text
func A() { lock(); B(); unlock() }
func B() { lock(); ...; unlock() }  // 第二次 lock 失败 → 死等
```

可重入：同一 owner 再次加锁只增加计数，全部 unlock 后才真正释放。

### 2.2 数据模型

用 Hash 存 owner 与重入次数：

| 组成 | 示例 |
|------|------|
| key | `lock:order:1001` |
| field | `owner` → token（如 `uuid`） |
| field | `count` → 重入次数 |

另一种写法是「单个 field = token，value = count」：

```text
HSET lock:order:1001 {token} {count}
```

它省掉一个 field，但判断「锁是否被别人持有」需要 `HGETALL` 或 `HLEN` 再比对，脚本更绕。

**下文统一采用 `owner` + `count` 双 field 模型**：`owner` 存持有者 token，`count` 存重入次数，同一时刻只允许一个 owner。[分布式锁](distributed-lock.md#6-可重入锁可选) 中提到的可重入锁也以此为准。

### 2.3 加锁：[reentrantLock](#23-加锁reentrantlock)

调用链：[reentrantLock](#23-加锁reentrantlock) → Lua：无锁则创建 / 是自己则 count+1 → 刷新 TTL

```lua
-- KEYS[1] = lock key
-- ARGV[1] = token
-- ARGV[2] = ttl 毫秒
local key = KEYS[1]
local token = ARGV[1]
local ttl = tonumber(ARGV[2])

local owner = redis.call("HGET", key, "owner")
if owner == false or owner == nil then
    redis.call("HSET", key, "owner", token, "count", 1)
    redis.call("PEXPIRE", key, ttl)
    return 1
end

if owner == token then
    redis.call("HINCRBY", key, "count", 1)
    redis.call("PEXPIRE", key, ttl)
    return 1
end

return 0
```

### 2.4 解锁：[reentrantUnlock](#24-解锁reentrantunlock)

调用链：[reentrantUnlock](#24-解锁reentrantunlock) → Lua：校验 owner → count-1 → 减到 0 则删除 key

```lua
-- KEYS[1] = lock key
-- ARGV[1] = token
local key = KEYS[1]
local token = ARGV[1]

local owner = redis.call("HGET", key, "owner")
if owner ~= token then
    return 0
end

local count = redis.call("HINCRBY", key, "count", -1)
if count > 0 then
    return 1
end

redis.call("DEL", key)
-- count < 0 说明 Unlock 比 Lock 多调了，属于配对错误，返回 -1 便于业务告警
if count < 0 then
    return -1
end
return 1
```

返回值约定：

| 返回 | 含义 | 业务应对 |
|------|------|----------|
| `1` | 解锁成功（count 减 1，或减到 0 已删除 key） | 正常 |
| `0` | owner 不是自己（锁已过期被抢走 / token 传错） | 记录告警，说明持锁期间锁已失效 |
| `-1` | 计数减成了负数，Lock/Unlock 次数不配对 | 视为代码缺陷，必须打日志排查 |

### 2.5 示例：嵌套调用

假设 `token = T1`，`TTL = 30000ms`，key = `lock:order:1001`。

**第一次加锁（外层）**

```bash
EVAL "..." 1 lock:order:1001 T1 30000
# 返回 1
HGETALL lock:order:1001
# owner = T1, count = 1
```

**第二次加锁（内层，同一 token）**

```bash
EVAL "..." 1 lock:order:1001 T1 30000
# 返回 1
HGETALL lock:order:1001
# owner = T1, count = 2
```

**其他 token 尝试加锁**

```bash
EVAL "..." 1 lock:order:1001 T2 30000
# 返回 0  —— 互斥仍然有效
```

**内层解锁**

```bash
EVAL "..." 1 lock:order:1001 T1
# count: 2 → 1，key 仍在
```

**外层解锁**

```bash
EVAL "..." 1 lock:order:1001 T1
# count: 1 → 0，DEL key
EXISTS lock:order:1001
# (integer) 0
```

### 2.6 Go 使用示意

```go
func (l *ReentrantLock) Lock(ctx context.Context) (bool, error) {
    n, err := l.rdb.Eval(ctx, reentrantLockScript, []string{l.key}, l.token, l.ttl.Milliseconds()).Int()
    return n == 1, err
}

func (l *ReentrantLock) Unlock(ctx context.Context) (bool, error) {
    n, err := l.rdb.Eval(ctx, reentrantUnlockScript, []string{l.key}, l.token).Int()
    return n == 1, err
}

func DoOrder(ctx context.Context, l *ReentrantLock) error {
    ok, err := l.Lock(ctx)
    if err != nil || !ok {
        return fmt.Errorf("lock fail")
    }
    defer l.Unlock(ctx)

    // 内层再次加锁（同一 token）
    ok, err = l.Lock(ctx)
    if err != nil || !ok {
        return fmt.Errorf("reentrant lock fail")
    }
    defer l.Unlock(ctx)

    // 业务...
    return nil
}
```

### 2.7 注意点

| 点 | 说明 |
|----|------|
| token 必须绑定执行流 | 同一 goroutine/线程持有同一 token；禁止线程池乱传 |
| 加解锁次数配对 | 几次 Lock 就要几次 Unlock，否则提前释放或泄漏 |
| TTL 续期 | 长任务仍需看门狗；每次重入可刷新 TTL |
| 多数业务不需要 | 能扁平化调用栈就别上可重入，降低复杂度 |
| Redisson | Java 常用 Redisson 可重入锁，语义类似 |

---

## 3. Redlock

### 3.1 要解决什么问题

单 Redis（或单主复制）锁的风险：

```mermaid
sequenceDiagram
    participant A as 客户端 A
    participant M as Master
    participant S as Slave
    participant B as 客户端 B

    A->>M: SET lock NX EX
    M--xS: 复制未完成即宕机
    Note over S: Slave 晋升为 Master
    B->>S: SET lock NX EX 成功
    Note over A,B: A 与 B 同时持锁
```

Redlock 目标：在 **N 个独立 Redis 节点**（无主从复制关系、通常 N=5）上分散加锁，用多数派降低「单点切换丢锁」概率。

### 3.2 算法步骤：[redlock](#32-算法步骤redlock)

调用链：[redlock](#32-算法步骤redlock) → 依次向 N 节点 `SET NX PX` → 统计成功数与耗时 → 多数成功且有效 TTL 足够 → 持锁成功，否则解锁全部

1. 记录开始时间 `t1`
2. 依次（或并行）向 N 个节点执行，**每个请求都要带一个远小于 TTL 的超时**：

```bash
SET lock:resource {token} NX PX 10000
```

3. 记录结束时间 `t2`，计算 `elapsed = t2 - t1`
4. 若满足：
   - 成功节点数 `>= N/2 + 1`（如 5 节点至少 3 个）
   - 且 `elapsed < validity_time`（TTL 扣掉漂移后仍为正）
5. 则认为加锁成功，实际有效期约 `TTL - elapsed - clock_drift`
6. 否则向**所有**节点尝试解锁（Lua 校验 token），加锁失败

解锁：对每个节点执行与普通锁相同的 Lua（只删自己的 token）。

#### 关键细节：每个节点的请求超时

这一步最容易被实现漏掉，但它是算法能否工作的前提。

Antirez 原文明确要求：向单个节点请求时要设一个**很小的超时**（数量级为 5~50ms，远小于锁 TTL）。原因是：

| 若不设超时 | 后果 |
|------------|------|
| 某个节点宕机但 TCP 未及时断开 | 客户端会一直等到 TCP 默认超时（可能几十秒），`elapsed` 直接超过 TTL |
| 结果 | 即使其余 4 个节点都加锁成功，也会因「耗时过长、剩余有效期为负」而判定失败 |
| 更糟的是 | 每次加锁都要陪着挂掉的节点等一轮，Redlock 的「多数派可用」优势完全丧失 |

设了超时之后，挂掉的节点会**快速失败**，客户端立刻用其余节点凑多数派，这才是 Redlock 相对单点的意义所在。

```text
超时取值：min(节点级超时) << TTL
例：TTL = 10s，节点级超时取 50ms
    → 即使 2 个节点全挂，最多多等 100ms，仍能在剩余 9.9s 内完成加锁
```

### 3.3 数值示例（N=5，TTL=10s）

| 步骤 | 结果 |
|------|------|
| 节点级超时 | 50ms（远小于 TTL=10s） |
| 向节点 1~5 加锁 | 成功 1、2、4；节点 3 返回 nil（已被占），节点 5 超时失败 |
| 成功数 | 3 ≥ 3，多数派满足 |
| 总耗时 elapsed | 120ms（其中节点 5 贡献了 50ms 超时） |
| 时钟漂移预留 | `2ms + TTL×1%` = 2 + 100 = 102ms |
| 剩余有效期 | 10000 - 120 - 102 = 9778ms > 0 → **加锁成功** |

漂移公式取自 Antirez 原文：`drift = 2ms + TTL × 0.01`。其中 2ms 是常数项（覆盖进程调度等微小误差），1% 用于覆盖各节点时钟走速差异。**持锁方只能按 9778ms 来安排工作，不能按 10s**。

若只成功 2 个节点：多数派不足 → 向 5 个节点发解锁 → **加锁失败**。

伪代码：

```go
const (
    // 单节点请求超时：必须远小于 TTL，保证挂掉的节点快速失败
    nodeTimeout = 50 * time.Millisecond
    // 时钟漂移常数项，与 Antirez 原文一致
    driftConst  = 2 * time.Millisecond
)

func Redlock(nodes []*redis.Client, key, token string, ttl time.Duration) (bool, time.Duration, error) {
    start := time.Now()
    okCount := 0

    for _, n := range nodes {
        // 关键：每个节点单独设超时，避免被单个不可达节点拖死整轮
        nodeCtx, cancel := context.WithTimeout(context.Background(), nodeTimeout)
        ok, err := n.SetNX(nodeCtx, key, token, ttl).Result()
        cancel()
        if err == nil && ok {
            okCount++
        }
        // err != nil（超时/网络错误）视为该节点失败，继续下一个，不中断整轮
    }

    elapsed := time.Since(start)
    drift := driftConst + ttl/100        // 2ms + TTL × 1%
    validity := ttl - elapsed - drift    // 真正可用的持锁时间

    if okCount >= len(nodes)/2+1 && validity > 0 {
        return true, validity, nil
    }

    // 失败：向所有节点清理（含可能已加锁成功的那些）
    for _, n := range nodes {
        _, _ = unlock(n, key, token) // Lua: GET==token then DEL
    }
    return false, 0, nil
}
```

> 注意返回值把 `validity` 也带出来了：业务必须知道「这把锁还能安全用多久」，而不是拿 TTL 当有效期。若 `validity` 不足以完成业务，应当直接放弃而不是硬着头皮执行。

### 3.4 场景示例：多机房定时任务

```text
需求：5 个独立 Redis（或 5 个单机实例），全球多区域调度，希望尽量只有一个 Worker 跑对账任务。
做法：Redlock 锁 key = lock:job:daily-settle，TTL = 60s，持锁者执行，结束解锁；执行中续期。
```

若对账绝对不能双跑：更稳妥是 **DB 唯一约束 / etcd 选举**，而不是只靠 Redlock。

### 3.5 争议与边界（务必读）

Martin Kleppmann 等指出的风险：

| 风险 | 说明 |
|------|------|
| 进程暂停 | GC / 系统休眠导致「以为还持锁，实际 TTL 已过」 |
| 时钟 | 依赖各节点 TTL 与客户端对耗时的计算，非逻辑时钟 |
| 网络分区 | 少数派以为自己失败，但仍可能出现复杂边角 |
| 运维成本 | 需要 N 个真正独立的 Redis，而非一套主从 |

Antirez 有回应文章，双方未完全达成行业共识。工程结论：

1. **一般业务**：单 Redis / 哨兵主上的普通锁足够
2. **强一致互斥**：PostgreSQL/MySQL 行锁、etcd、ZooKeeper
3. **Redlock**：仅在理解上述边界、且多独立节点已具备时考虑

### 3.6 与普通锁、可重入对比

| 维度 | 普通锁 | 可重入锁 | Redlock |
|------|--------|----------|---------|
| Redis 拓扑 | 单实例 / 单主 | 同左 | N 个独立实例 |
| 数据结构 | String | Hash（owner+count） | 每节点一个 String |
| 嵌套加锁 | 否 | 是 | 可在每节点用可重入，但少见 |
| 主从双持风险 | 存在 | 存在 | 多数派下降低（非理论上绝对为零） |
| 实现复杂度 | 低 | 中 | 高 |

## 4. 工程落地清单

| 项 | 建议 |
|----|------|
| 默认 | [分布式锁](distributed-lock.md) 普通 `SET NX EX` + Lua |
| 可重入 | 仅嵌套调用无法消除时使用；token 绑定执行流；Lock/Unlock 配对（解锁返回 -1 要告警） |
| Redlock | 独立部署 N 节点；**每节点必设小超时**；统一 token；失败必清理；按 `validity` 而非 TTL 安排业务；监控加锁耗时与成功率 |
| 续期 | 可重入 / Redlock 长任务都要看门狗，防止 TTL 过期 |
| 安全要求极高 | 优先 DB / etcd，不要只加 Redlock 就当「绝对安全」 |

## 5. 相关文档

| 文档 | 关系 |
|------|------|
| [分布式锁](distributed-lock.md) | 普通锁基础、续期、错误写法 |
| [热 Key](hotkey.md) | 锁粒度过粗会变成热 Key |
| [限流](rate-limit.md) | 秒杀场景先限流再抢锁 |
