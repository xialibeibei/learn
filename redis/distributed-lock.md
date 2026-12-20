# Redis 分布式锁

## 1. 适用场景

多个进程 / 多台机器需要互斥访问同一资源时使用，例如：

| 场景 | 说明 |
|------|------|
| 库存扣减 / 秒杀 | 避免超卖 |
| 定时任务防重 | 多实例部署时只有一个实例执行 |
| 订单状态机关键节点 | 防止并发更新同一订单 |
| 缓存击穿重建 | 只有一个请求回源 DB（见 [缓存击穿](cache-avalanche.md)） |

> Redis 分布式锁提供的是**尽力而为的互斥**，不是数据库事务那种强一致。对资金账本等强一致场景，应优先用 DB 行锁 / 乐观锁，Redis 锁只做辅助。

## 2. 锁需要满足的条件

| 条件 | 说明 |
|------|------|
| 互斥 | 同一时刻只有一个客户端持有锁 |
| 防死锁 | 持有者宕机后，锁必须能自动释放（TTL） |
| 谁加谁解 | 只能删除自己加的锁，不能误删他人锁 |
| 加解锁原子 | 加锁、解锁、续期都必须是原子操作 |
| 可重入（可选） | 同一线程可多次加锁；多数业务不强制需要 |

## 3. 错误写法（面试常考）

### 3.1 只用不带过期的 `SETNX`

```bash
SETNX lock:order:1001 1
# 业务逻辑...
DEL lock:order:1001
```

问题：进程在 `DEL` 前崩溃 → **死锁**。

### 3.2 `SETNX` 成功后再 `EXPIRE`

```bash
SETNX lock:order:1001 uuid
EXPIRE lock:order:1001 30
```

问题：两步非原子，`SETNX` 成功后宕机 → 锁永不过期 → **死锁**。

### 3.3 解锁时直接 `DEL`

```bash
DEL lock:order:1001
```

问题：锁可能已因 TTL 过期被别人抢走，此时 `DEL` 会删掉**别人的锁**。

## 4. 推荐实现：`SET key value NX EX` + Lua 解锁

### 4.1 加锁：[lock](#41-加锁lock)

调用链：[lock](#41-加锁lock) → Redis `SET NX EX` → 返回 OK / nil

```bash
# value 必须是客户端唯一标识（UUID / 雪花 ID），用于安全解锁
SET lock:order:1001 <unique-token> NX EX 30
```

| 参数 | 作用 |
|------|------|
| `NX` | 仅当 key 不存在时写入（互斥） |
| `EX 30` | 30 秒过期（防死锁） |
| `unique-token` | 标识锁持有者 |

伪代码：

```go
func Lock(rdb *redis.Client, key, token string, ttl time.Duration) (bool, error) {
    ok, err := rdb.SetNX(ctx, key, token, ttl).Result()
    return ok, err
}
```

> Redis 2.6.12+ 支持 `SET` 的 `NX` + `EX` 组合，这是官方推荐的加锁方式。

### 4.2 解锁：[unlock](#42-解锁unlock)

调用链：[unlock](#42-解锁unlock) → Lua 脚本原子执行 → 校验 token → `DEL`

必须用 Lua，保证「读 token + 比较 + 删除」原子性：

```lua
-- KEYS[1] = lock key
-- ARGV[1] = unique-token
if redis.call("GET", KEYS[1]) == ARGV[1] then
    return redis.call("DEL", KEYS[1])
else
    return 0
end
```

伪代码：

```go
const unlockScript = `
if redis.call("GET", KEYS[1]) == ARGV[1] then
    return redis.call("DEL", KEYS[1])
else
    return 0
end`

func Unlock(rdb *redis.Client, key, token string) (bool, error) {
    n, err := rdb.Eval(ctx, unlockScript, []string{key}, token).Int()
    return n == 1, err
}
```

### 4.3 完整流程

```mermaid
sequenceDiagram
    participant C as 客户端
    participant R as Redis
    participant B as 业务

    C->>R: SET lock key token NX EX 30
    alt 加锁成功
        R-->>C: OK
        C->>B: 执行临界区
        opt 业务耗时长
            C->>R: 续期 Lua（token 匹配才 PEXPIRE）
        end
        C->>R: Lua 解锁（token 匹配才 DEL）
        R-->>C: 1 / 0
    else 加锁失败
        R-->>C: nil
        C->>C: 重试 / 快速失败
    end
```

## 5. 锁续期（Watchdog）

业务执行时间可能超过 TTL。常见两种策略：

| 策略 | 做法 | 适用 |
|------|------|------|
| 估满 TTL | 按最坏耗时设过期（如 5 分钟） | 耗时稳定、简单场景 |
| 看门狗续期 | 持锁期间定时刷新 TTL | 耗时不确定（推荐） |

续期同样要校验 token（Lua）：

```lua
-- KEYS[1] = lock key
-- ARGV[1] = unique-token
-- ARGV[2] = ttl 毫秒
if redis.call("GET", KEYS[1]) == ARGV[1] then
    return redis.call("PEXPIRE", KEYS[1], ARGV[2])
else
    return 0
end
```

实践建议：

1. 初始 TTL 取「单次业务 P99 耗时」的 2~3 倍，或固定 30s
2. 续期间隔取 `TTL / 3`（如 10s 续一次）
3. 解锁时**停止**看门狗，避免续期已释放的锁
4. Java 生态可参考 Redisson 的 `watchdog`；自研时注意进程退出要停掉续期协程

## 6. 可重入锁（可选）

同一线程多次进入临界区时，可用 Hash 记录持有者与重入次数。采用 **`owner` + `count` 双 field** 模型：

| Hash field | 含义 | 示例 |
|------------|------|------|
| `owner` | 持有者 token（唯一标识某个执行流） | `a1b2c3-uuid` |
| `count` | 重入计数 | `2` |

```bash
# 锁 key 的内部结构
HSET lock:order:1001 owner a1b2c3-uuid count 1
PEXPIRE lock:order:1001 30000
```

加锁思路：

1. key 不存在 → `HSET owner={token} count=1` + `PEXPIRE`，成功
2. key 存在且 `owner == token` → `HINCRBY count 1`，刷新 TTL，成功
3. 否则（owner 是别人）→ 加锁失败

解锁思路：校验 `owner == token` → `HINCRBY count -1`；减到 0 时 `DEL` 整个 key。

> 多数业务用不可重入锁即可；可重入会增加复杂度，非必要不上。
> 完整 Lua 实现、返回值约定（含 Lock/Unlock 不配对的检测）见 [Redlock 与可重入锁](redlock-reentrant.md#2-可重入锁)。

## 7. 主从切换与 Redlock

> 可重入锁与 Redlock 的完整步骤、数值示例见专篇：[Redlock 与可重入锁](redlock-reentrant.md)。

### 7.1 单节点锁的风险

`SET NX EX` 在**单 Redis**（或只写主节点）上足够应对大多数业务。但存在经典风险：

1. 客户端 A 在 Master 加锁成功
2. Master 宕机，锁尚未复制到 Slave
3. Slave 晋升为 Master
4. 客户端 B 再次加锁成功 → **双持锁**

### 7.2 Redlock 简述

Antirez 提出的 Redlock：向 **N 个独立 Redis 节点**（通常 5）加锁，超过半数成功且耗时未超 TTL，才算加锁成功。

争议点（Martin Kleppmann 等）：

- 依赖系统时钟（`EX`/`PX` 与本地时间）
- GC / 网络长时间暂停会导致误判
- 实现复杂，运维成本高

### 7.3 选型建议

| 场景 | 建议 |
|------|------|
| 一般业务互斥、防重、缓存重建 | 单 Redis / 哨兵主节点 + `SET NX EX` 即可 |
| 对「绝不能双持」要求极高 | 优先 DB 锁 / 分布式协调组件（etcd / ZooKeeper） |
| 已评估风险仍要用 Redis 多节点 | 可考虑 Redlock，但要接受其模型边界 |

## 8. 工程落地清单

| 项 | 建议 |
|----|------|
| key 设计 | `lock:{biz}:{id}`，粒度尽量细，避免一把大锁 |
| value | 全局唯一 token，禁止写固定 `1` |
| TTL | 必须设置；结合续期，避免业务未完成锁已过期 |
| 解锁 | 只用 Lua 校验 token 后删除 |
| 拿不到锁 | 明确策略：快速失败 / 有限次重试 + 退避 / 排队 |
| 可观测 | 记录加锁失败率、持锁时长、续期失败 |
| 异常路径 | `defer Unlock`（注意 token 透传）；panic 也要释放 |
| Cluster | 锁 key 不要跨 slot 拆；相关 key 可用 hash tag `{order}:1001` |

## 9. 与缓存击穿互斥的关系

缓存击穿时「只有一个请求回源」本质也是短锁：

调用链：读缓存 miss → [lock](#41-加锁lock) → 查 DB → 写缓存 → [unlock](#42-解锁unlock)

细节见 [缓存穿透、缓存击穿、缓存雪崩](cache-avalanche.md)。区别在于：击穿锁的 TTL 通常更短，失败侧多是「稍等再读缓存」而不是直接报错。

## 10. 最小可用模板（Go）

```go
type RedisLock struct {
    rdb   *redis.Client
    key   string
    token string
    ttl   time.Duration
}

func (l *RedisLock) Lock(ctx context.Context) (bool, error) {
    return l.rdb.SetNX(ctx, l.key, l.token, l.ttl).Result()
}

func (l *RedisLock) Unlock(ctx context.Context) (bool, error) {
    const script = `
if redis.call("GET", KEYS[1]) == ARGV[1] then
    return redis.call("DEL", KEYS[1])
else
    return 0
end`
    n, err := l.rdb.Eval(ctx, script, []string{l.key}, l.token).Int()
    return n == 1, err
}
```

使用注意：

1. `token` 每次加锁前生成（如 `uuid.NewString()`）
2. 业务结束必须调用 [unlock](#42-解锁unlock)
3. 长任务再叠加第 5 节续期逻辑

## 相关文档

| 文档 | 关系 |
|------|------|
| [Redlock 与可重入锁](redlock-reentrant.md) | 多节点 Redlock、可重入锁的完整实现 |
| [缓存穿透、击穿、雪崩](cache-avalanche.md) | 缓存击穿的互斥重建就是本文锁的典型应用 |
| [数据库和缓存双写一致性](cache-db-consistency.md) | 需要串行化读写时使用分布式锁 |
| [限流](rate-limit.md) | 同样依赖 Lua 保证多步操作原子性 |
| [热 Key](hotkey.md) | 锁粒度过粗会让锁 key 本身变成热 Key |
| [集群槽位](cluster-slots.md) | Cluster 下锁与主从切换的风险 |
