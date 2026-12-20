# Redis 热 Key 问题

## 1. 什么是热 Key

热 Key 指**极短时间内被超高频率访问**的同一个 key（读或写），请求打到单个 Redis 分片 / 实例上，形成流量热点。

和大 Key 的区别：

| 对比 | [大 Key](bigkey.md) | 热 Key |
|------|---------------------|--------|
| 核心问题 | value 太大 / 元素太多 | **访问频率**极高 |
| 主要伤害 | 阻塞、内存倾斜、带宽 | 单点打满 CPU / 连接 / 带宽 |
| 可能重叠 | 大且热最危险 | 小 Key 也可以很热 |

> 没有绝对 QPS 阈值。实践中：单 key QPS 远高于实例均值、或某 slot/节点打满而其他空闲，即可视为热 Key。

## 2. 适用 / 易发场景

| 场景 | 示例 key | 说明 |
|------|----------|------|
| 秒杀商品 | `stock:sku:10086` | 瞬时读写打爆单分片 |
| 热点缓存 | `cache:home:banner` | 首页配置被全站读 |
| 全局限流 | `rl:global:api` | 所有请求共用一个限流键，见 [限流](rate-limit.md) |
| 排行榜顶 | `rank:game:s1` 的 Top 读写 | 读 TopN 极频繁 |
| 会话 / 开关 | `config:feature:pay` | 全局开关被每请求读取 |
| 分布式锁过粗 | `lock:order`（整站一把锁） | 所有订单抢同一把锁，见 [分布式锁](distributed-lock.md) |

## 3. 危害

| 危害 | 说明 |
|------|------|
| 单分片打满 | Cluster 下热 Key 固定落在一个 slot → 一个节点 CPU 100% |
| 延迟飙升 | 该节点上其他无关 key 也被拖慢 |
| 连接打满 | 客户端重试风暴进一步放大 |
| 缓存击穿连锁 | 热点过期瞬间，回源 DB 被打穿，见 [缓存击穿](cache-avalanche.md) |
| 主从复制压力 | 热写产生大量复制流量 |

## 4. 如何发现

### 4.1 redis-cli --hotkeys

`--hotkeys` 的原理是 `SCAN` 全库 + 对每个 key 执行 `OBJECT FREQ`，而 `OBJECT FREQ` 读的是 **LFU 计数器**。所以 LFU 策略不是「更准」的可选项，而是**硬性前置条件**：

```bash
# 前置条件：必须先切到 LFU 策略，否则命令直接失败
CONFIG SET maxmemory-policy allkeys-lfu     # 或 volatile-lfu

redis-cli --hotkeys
```

未切 LFU 时会直接报错，而不是给出退化结果：

```text
Error: ERR An LFU maxmemory policy is not selected, access frequency not tracked.
Please note that when switching between policies at runtime LRU and LFU data will take some time to adjust.
```

使用注意：

| 注意点 | 说明 |
|--------|------|
| 有扫描负载 | 全库 `SCAN` + 逐 key `OBJECT FREQ`，key 多时耗时长且占 CPU；建议在**从节点**或低峰执行，并用 `-i 0.1` 限速 |
| 切策略有副作用 | 线上把 `allkeys-lru` 改成 `allkeys-lfu` 会改变淘汰行为，且计数器需要一段时间才准（如报错信息所说）；排查完记得改回 |
| 只反映「频率」不反映「QPS 分布」 | LFU 计数是对数近似且会随 `lfu-decay-time` 衰减，只能给出相对热度排序，不能当精确 QPS 用 |
| 单 key 查询 | 定位到可疑 key 后可直接 `OBJECT FREQ <key>` 单独确认 |

### 4.2 监控与代理层

| 手段 | 说明 |
|------|------|
| `INFO commandstats` | 观察命令调用量异常上涨 |
| Redis 代理 / 中间件 | 如 Codis、自研 proxy 按 key 聚合 QPS |
| 客户端埋点 | 对高频业务 key 打点（秒杀 SKU、全局配置） |
| 云厂商热 Key 分析 | 阿里云、AWS 等控制台热 Key 报表 |

### 4.3 示例：定位秒杀热 Key

```bash
# 1) 看实例是否单节点打满（Cluster 逐节点 INFO）
INFO CPU
INFO STATS

# 2) 业务侧日志：stock:sku:* 的 GET/DECR QPS
# 3) 对照 slot：
CLUSTER KEYSLOT stock:sku:10086
# 确认该 key 落在哪个节点后，单独观察该节点延迟与 CPU
```

## 5. 解决方案与示例

### 5.1 本地缓存（最常用）：[localCache](#51-本地缓存最常用localcache)

调用链：请求 → 本地缓存（Caffeine / 进程内 map）→ miss 再读 Redis → 回填本地（短 TTL）

适用：读多写少的配置、字典、首页数据。

```go
// 伪代码：本地 1s 缓存 + Redis
func GetBanner(ctx context.Context) (string, error) {
    if v, ok := local.Get("cache:home:banner"); ok {
        return v.(string), nil
    }
    v, err := rdb.Get(ctx, "cache:home:banner").Result()
    if err != nil {
        return "", err
    }
    local.Set("cache:home:banner", v, time.Second) // 短 TTL，降低不一致窗口
    return v, nil
}
```

注意：多实例间会有短暂不一致；配置类通常可接受。

### 5.2 读写分离 / 副本读

热点只读可走 Replica：

```bash
# 应用配置：读请求打从库；写仍打主库
GET cache:home:banner   # 从库
SET cache:home:banner ...  # 主库
```

注意：主从延迟导致读到旧值；秒杀库存等强一致写路径不能靠从库。

### 5.3 热 Key 打散（分片副本）

把一个逻辑 key 拆成 N 个物理 key，读时随机一个，写时更新全部（或异步）。

```text
逻辑：cache:home:banner
物理：cache:home:banner#0 ... cache:home:banner#15
```

读示例：

```go
func GetBannerSharded(ctx context.Context) (string, error) {
    i := rand.Intn(16)
    return rdb.Get(ctx, fmt.Sprintf("cache:home:banner#%d", i)).Result()
}
```

写示例（要保证最终一致）：

```go
func SetBannerSharded(ctx context.Context, val string) error {
    pipe := rdb.Pipeline()
    for i := 0; i < 16; i++ {
        pipe.Set(ctx, fmt.Sprintf("cache:home:banner#%d", i), val, time.Minute)
    }
    _, err := pipe.Exec(ctx)
    return err
}
```

Cluster 注意：若要打到不同节点，**不要**给它们加相同 hash tag；若必须原子批量写，则反而要同一 tag（又会落到同一节点，打散失败）。读多写少的配置适合打散；库存扣减不适合简单打散。

### 5.4 秒杀库存：分段库存

```text
stock:sku:10086           → 拆成
stock:sku:10086:seg:0..N  每段一部分库存
```

扣减时随机选一段 `DECR`；卖完再换段。降低单 key 写热。

扣减必须在**一次原子操作**里完成「判断有货 + 扣减」。常见的反例是先 `DECR` 再判负回补：

```go
// 反例：DECR 与 INCR 回补是两条命令，非原子
n, _ := rdb.Decr(ctx, key).Result()
if n < 0 {
    rdb.Incr(ctx, key)   // 回补
    return false, nil
}
```

它有两个真实问题：

| 问题 | 后果 |
|------|------|
| 回补窗口内库存偏低 | `DECR` 到 -1 与 `INCR` 回补之间，其他请求读到的是负数/更小值，会误判为「已售罄」而拒单 |
| 两条命令之间崩溃 | 进程在 `DECR` 后、`INCR` 前挂掉，这一件库存**永久少掉**，且没有任何记录 |

正确做法是用 Lua 把判断与扣减合并：

```go
// 返回扣减后的余量；返回 -1 表示该段无货
const decrStockScript = `
local stock = tonumber(redis.call("GET", KEYS[1]) or "0")
if stock <= 0 then
    return -1
end
return redis.call("DECR", KEYS[1])`

func DecrStock(ctx context.Context, sku string, segs int) (bool, error) {
    // 随机起点 + 顺序轮询，避免某段卖空后仍反复随机命中它
    start := rand.Intn(segs)
    for i := 0; i < segs; i++ {
        seg := (start + i) % segs
        key := fmt.Sprintf("stock:sku:%s:seg:%d", sku, seg)
        n, err := rdb.Eval(ctx, decrStockScript, []string{key}).Int64()
        if err != nil {
            return false, err
        }
        if n >= 0 {
            return true, nil // 扣减成功
        }
        // n == -1：该段已空，尝试下一段
    }
    return false, nil // 所有段均无货
}
```

分段库存的额外注意点：

| 点 | 说明 |
|----|------|
| 段内售罄不等于整体售罄 | 必须轮询其他段再判定失败，否则会出现「明明有货却下不了单」 |
| 段数不宜过多 | 段越多越分散写压力，但尾部碎片（每段剩 1~2 件）也越多；秒杀常见 8~32 段 |
| 总库存展示 | 用 `MGET` 各段求和，或另存一个近似总量（可容忍短暂偏差） |
| Cluster | 各段**不要**加相同 hash tag，否则全落同一节点，分段就白做了 |

### 5.5 全局限流键改造

反例（热 Key）：

```text
rl:global:api   ← 所有请求 INCR 同一 key
```

正例：

```text
网关层粗限流（本地/Nginx） + 用户/IP 级 Redis 限流
rl:user:{id}:api:/order
rl:ip:{ip}:api:/order
```

见 [限流](rate-limit.md)。

### 5.6 锁粒度拆细

```text
反例：lock:order
正例：lock:order:{orderId}
```

见 [分布式锁](distributed-lock.md)。

## 6. 选型速查

```mermaid
flowchart TD
    A[发现热 Key] --> B{读写比}
    B -->|读多写少| C[本地缓存 + 可选打散]
    B -->|写多| D{能否拆分}
    D -->|能| E[分段库存 / 细粒度锁 / 分 key]
    D -->|不能| F[升配单分片 + 限流削峰 + 业务降级]
    C --> G[配置类可 Replica 读]
    E --> H[配合监控与压测验证]
```

## 7. 工程落地清单

| 项 | 建议 |
|----|------|
| 设计阶段 | 避免全局单 key；配置走本地缓存 |
| 秒杀 | 分段库存 + 限流 + 排队，而不是单 key `DECR` 硬扛 |
| Cluster | 观察节点 CPU / 命令耗时是否倾斜 |
| 与大 Key | 热 + 大优先拆分 value，再打散访问 |
| 过期 | 热点 TTL 加随机，避免同时失效，见 [过期删除](expire-eviction.md) |
| 降级 | 热点接口可返回缓存旧值 / 默认值，保护 DB |

## 8. 和相关文档

| 文档 | 关系 |
|------|------|
| [大 Key](bigkey.md) | 体积问题；本文是访问频率问题 |
| [缓存击穿](cache-avalanche.md) | 热 Key 过期时的回源风暴 |
| [限流](rate-limit.md) | 用限流保护热路径，避免限流键本身变热 |
| [Cluster 槽](cluster-slots.md) | 热 Key 固定落在单 slot |
| [电商秒杀系统设计](../flash-sale.md) | 秒杀库存是最典型的热 Key，含分桶与三层防线 |
| [多级缓存与分布式缓存](../multi-level-cache.md) | 本地缓存的完整落地：容量/TTL、失效广播、层间一致性 |
