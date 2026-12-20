# Redis 过期删除与内存淘汰

两个容易混淆、但机制完全不同的概念：

| 概念 | 触发条件 | 作用对象 | 目的 |
|------|----------|----------|------|
| [过期删除](#2-过期删除策略) | key 设置了 TTL，且已到期 | 带过期时间的 key | 清理过期数据 |
| [内存淘汰](#3-内存淘汰策略) | 内存达到 `maxmemory`，仍要写入 | 由 `maxmemory-policy` 决定 | 腾出内存继续服务 |

过期删除解决「数据时效」；内存淘汰解决「内存打满」。和缓存雪崩、大 Key 强相关，见 [缓存雪崩](cache-avalanche.md)、[大 Key](bigkey.md)。

## 1. TTL 相关命令

| 命令 | 作用 |
|------|------|
| `EXPIRE key seconds` | 设置秒级过期 |
| `PEXPIRE key milliseconds` | 设置毫秒级过期 |
| `EXPIREAT` / `PEXPIREAT` | 设置到期时间戳 |
| `SET key value EX/PX` | 写入同时设置过期（推荐） |
| `TTL` / `PTTL` | 查看剩余生存时间 |
| `PERSIST key` | 移除过期时间，变为永不过期 |
| `EXPIRE key seconds NX/XX/GT/LT` | Redis 7.0+ 条件过期 |

`TTL` 返回值：

| 返回值 | 含义 |
|--------|------|
| `> 0` | 剩余秒数 |
| `-1` | 永不过期 |
| `-2` | key 不存在（含已过期被删） |

```bash
SET session:u1001 token EX 3600
TTL session:u1001          # 约 3600
PEXPIRE session:u1001 500  # 改为 500ms
PERSIST session:u1001      # 取消过期
```

---

## 2. 过期删除策略

Redis 对过期 key 采用 **惰性删除 + 定期删除** 组合，不是到期瞬间立刻删光。

### 2.1 惰性过期（Lazy Expiration）

调用链：客户端访问 key → 发现已过期 → 删除 → 返回「不存在」

| 点 | 说明 |
|----|------|
| 触发时机 | `GET` / `EXISTS` 等读到该 key 时 |
| 优点 | 省 CPU，只处理被访问的过期 key |
| 缺点 | 永不再访问的过期 key 会一直占内存 |

> **别和 lazyfree 搞混**。两者名字像，机制完全无关：
>
> | 名称 | 回答的问题 | 位置 |
> |------|------------|------|
> | **惰性过期**（lazy expiration） | 过期 key **什么时候被判定为删除** | 本节 |
> | **lazyfree**（惰性释放） | 删除动作发生后，**内存由哪个线程回收**（主线程同步 vs bio 线程异步） | [2.5 异步释放](#25-异步释放lazyfree) |
>
> 即：惰性过期决定「删不删」，lazyfree 决定「释放内存卡不卡主线程」。一个 key 可以被定期删除（不是惰性过期）却由 lazyfree 异步释放内存。

### 2.2 定期删除（Active Expiration）

调用链：Redis 后台定时任务 → 抽样检查带 TTL 的 key → 删除已过期 → 按耗时/比例决定是否继续

默认大约每秒多次（与 `hz` 有关，默认 `hz=10`）：

1. 从 expires 字典随机抽一批 key
2. 删除其中已过期的
3. 若过期比例高，继续抽；若耗时超过限额则停下，留给下次

| 点 | 说明 |
|----|------|
| 优点 | 能清理「冷」过期 key，控制内存 |
| 缺点 | 抽样 + 时间上限 → **不是实时、不是全量立刻删干净** |

### 2.3 组合效果

```mermaid
flowchart TD
    A[key 设置 TTL] --> B{到期后?}
    B -->|被访问| C[惰性删除]
    B -->|后台定时抽到| D[定期删除]
    B -->|暂时都没命中| E[暂时仍占内存]
    E --> B
    C --> F[内存释放]
    D --> F
```

结论：

1. 业务上「过期即不可见」——惰性删除保证读路径正确
2. 「过期即立刻释放内存」——**不保证**；依赖定期删除，可能短暂占用
3. 大量 key 同一时刻过期 → 定期删除压力陡增，易引发延迟尖刺（和雪崩相关）

### 2.4 过期与主从 / 持久化

| 场景 | 行为要点 |
|------|----------|
| 主从复制 | **只有 Master 能删过期 key**，删除后向 Replica 传播 `DEL`/`UNLINK`。Replica 即使发现 key 已过期也不会自行删除，只是在**读取时对客户端返回「不存在」**，以此保证主从视图一致 |
| RDB **生成** | 已过期的 key 不会写入 RDB 文件 |
| RDB **载入** | **分角色**：以 Master 身份载入时，会丢弃已过期的 key；以 **Replica** 身份载入时，**保留全部 key**（含已过期的），等 Master 传播删除命令 |
| AOF 追加 | 过期删除发生时会向 AOF 追加显式的 `DEL`/`UNLINK` |
| AOF 重写 | 以内存数据为源，已过期的 key 自然不会被写入 |
| 详情 | 见 [持久化](persistence.md) |

> Replica 载入 RDB 保留过期 key，是这条设计的延伸：**过期删除的决定权完全归 Master**。否则主从会各自按本地时钟删数据，导致读主读从结果不一致。所以在从库上直接 `DBSIZE` 或 `--bigkeys`，可能会数到一批「逻辑上已过期但物理仍在」的 key，不要误判为内存泄漏。

### 2.5 异步释放：`lazyfree`

删除大 Key 时，同步释放内存可能阻塞主线程。可开启惰性释放（异步在 bio 线程回收）：

```conf
lazyfree-lazy-expire yes      # 过期删除异步释放
lazyfree-lazy-eviction yes    # 淘汰时异步释放
lazyfree-lazy-server-del yes  # RENAME 等覆盖删除异步释放
```

业务侧主动删大 Key 用 `UNLINK` 代替 `DEL`，见 [大 Key](bigkey.md)。

### 2.6 实践建议：[expirePractice](#26-实践建议expirepractice)

调用链：写入缓存 → [expirePractice](#26-实践建议expirepractice) 设置 TTL（加随机） → 依赖惰性+定期删除

| 建议 | 原因 |
|------|------|
| 缓存 key 尽量都设 TTL | 避免内存只增不减 |
| TTL 加随机抖动 | 降低同时过期导致的雪崩，见 [缓存雪崩](cache-avalanche.md) |
| 热点「逻辑永不过期」 | 物理 TTL 很长 + 异步更新，避免击穿 |
| 监控 `expired_keys` | `INFO STATS` 中过期删除计数异常飙升要排查 |
| 避免百万 key 同一 `EXPIREAT` | 到期秒容易打出 CPU / 延迟毛刺 |

TTL 需由客户端算好再传入，Redis 命令本身不支持随机数表达式：

```go
// 基础 1 小时，叠加 0~300 秒抖动
ttl := time.Hour + time.Duration(rand.Intn(300))*time.Second
rdb.Set(ctx, "cache:user:1", payload, ttl)
```

```bash
# 等价于最终发出的命令（3712 为客户端算出的具体秒数）
SET cache:user:1 payload EX 3712
```

---

## 3. 内存淘汰策略

当 `maxmemory` 达到上限，再写入需要更多内存时，按 `maxmemory-policy` 淘汰旧数据。

### 3.1 相关配置

```conf
maxmemory 4gb
maxmemory-policy allkeys-lru
maxmemory-samples 5
```

| 配置 | 含义 |
|------|------|
| `maxmemory` | 最大内存；`0` 表示不限制（受 OS 限制） |
| `maxmemory-policy` | 打满后的淘汰 / 拒绝策略 |
| `maxmemory-samples` | LRU/LFU 近似算法的采样个数，越大越准、越耗 CPU |

查看：

```bash
CONFIG GET maxmemory
CONFIG GET maxmemory-policy
INFO MEMORY
```

### 3.2 策略一览

| 策略 | 候选集 | 淘汰规则 | 典型场景 |
|------|--------|----------|----------|
| `noeviction` | — | 不淘汰，写命令返回错误（OOM） | 不能丢数据的队列 / 配置 |
| `allkeys-lru` | 所有 key | 近似 LRU | **纯缓存**（最常见） |
| `volatile-lru` | 仅带 TTL 的 key | 近似 LRU | 混部：缓存可丢，持久 key 保留 |
| `allkeys-lfu` | 所有 key | 近似 LFU（4.0+） | 热点明显、访问频率差异大 |
| `volatile-lfu` | 仅带 TTL | 近似 LFU | 混部 + 按频率 |
| `allkeys-random` | 所有 key | 随机 | 少见 |
| `volatile-random` | 仅带 TTL | 随机 | 少见 |
| `volatile-ttl` | 仅带 TTL | 优先淘汰 TTL 更短的 | 越早过期越先丢 |

> `volatile-*` 在**没有任何带过期 key** 时，行为接近无法淘汰，写可能失败。混用「永久 key + 缓存 key」时要想清楚。

### 3.3 LRU vs LFU

| 算法 | 倾向保留 | 更适合 |
|------|----------|--------|
| LRU | 最近访问过的 | 访问模式偏时间局部性 |
| LFU | 访问频率高的 | 长期热点稳定，避免「偶然扫库」冲掉真热点 |

Redis 的 LRU/LFU 都是**近似实现**（采样），不是精确链表 LRU。`maxmemory-samples` 默认 5，可调到 10 提高精度。

LFU 相关（可选调优）：

```conf
lfu-log-factor 10
lfu-decay-time 1
```

### 3.4 淘汰触发流程：[evictOnWrite](#34-淘汰触发流程evictonwrite)

调用链：写命令 → 内存超 `maxmemory` → [evictOnWrite](#34-淘汰触发流程evictonwrite) 按 policy 选牺牲品 → 删除腾空间 → 再执行写入

```mermaid
flowchart TD
    A[收到写命令] --> B{内存 + 预估占用 > maxmemory?}
    B -->|否| C[直接写入]
    B -->|是| D{policy == noeviction?}
    D -->|是| E[返回 OOM 错误]
    D -->|否| F[按策略采样淘汰]
    F --> G{腾出足够内存?}
    G -->|是| C
    G -->|否| E
```

注意：

1. 淘汰检查发生在**每条命令执行之前**，不限于写命令——只要当前内存超过 `maxmemory`，即使执行 `GET` 也会先触发一轮淘汰
2. 但**只有可能增加内存的命令**（`SET`、`LPUSH` 等）会在腾不出空间时被拒绝并返回 `OOM command not allowed...`；只读命令即便淘汰失败也照常执行
3. 换句话说：「读不触发淘汰」是错的，正确说法是「**读会触发淘汰，但读不会因 OOM 被拒**」
4. 大 Key 被淘汰时释放成本高，配合 `lazyfree-lazy-eviction yes`
5. 淘汰在主线程中进行，一次要腾出很多内存时会造成延迟尖刺

### 3.5 如何选型

```mermaid
flowchart TD
    A[设置 maxmemory] --> B{实例角色}
    B -->|纯缓存| C[allkeys-lru 或 allkeys-lfu]
    B -->|缓存 + 业务持久数据混部| D[volatile-lru / volatile-lfu<br/>且缓存必须设 TTL]
    B -->|队列 / 会话强依赖不丢| E[noeviction + 严格容量规划]
    C --> F{热点是否长期稳定?}
    F -->|是| G[倾向 allkeys-lfu]
    F -->|时间局部性更强| H[倾向 allkeys-lru]
```

实践经验：

1. **缓存实例**：`allkeys-lru`（或 LFU）+ 全员 TTL
2. **不能丢的数据**：独立实例 + `noeviction`，别和缓存混布
3. 混布不得已时用 `volatile-*`，并保证只有缓存带 TTL

---

## 4. 过期删除 vs 内存淘汰：对比与联动

| 对比 | 过期删除 | 内存淘汰 |
|------|----------|----------|
| 前提 | 设置了 TTL 且到期 | 达到 maxmemory |
| 未到期 key | 不会因「过期逻辑」删 | 仍可能被 LRU/LFU 丢掉 |
| 永不过期 key | 不会被过期删除 | `allkeys-*` 下可被淘汰 |
| 内存仍涨 | 定期删除跟不上、或大量无 TTL key | maxmemory 未设或策略不生效 |

联动场景：

1. 缓存雪崩：大量 key 同时过期 → 过期删除 + 回源打爆 DB → TTL 加随机
2. 内存打满但几乎无 TTL：`volatile-*` 淘汰不动 → 写失败；应改 `allkeys-*` 或补 TTL
3. 锁 / 限流 key：必须带 TTL，避免死锁与泄漏，见 [分布式锁](distributed-lock.md)、[限流](rate-limit.md)

## 5. 观测与排查

```bash
INFO STATS
# expired_keys: 过期删除累计次数
# evicted_keys: 内存淘汰累计次数

INFO MEMORY
# used_memory / maxmemory
# mem_fragmentation_ratio

# 抽查 key 是否带 TTL
TTL some:key
```

| 现象 | 可能原因 |
|------|----------|
| `evicted_keys` 持续上涨 | 容量不足或热点写入过大，该扩容 / 降缓存体积 |
| 写报 `OOM command not allowed` | `noeviction` 或 volatile 无候选可删 |
| 内存很高但 `TTL=-1` 很多 | 没设过期，定期删除帮不上忙 |
| 延迟周期性尖刺 | 大量同时过期，或淘汰/惰性删大 Key |

## 6. 工程落地清单

| 项 | 建议 |
|----|------|
| 缓存实例 | 设 `maxmemory` + `allkeys-lru/lfu` |
| 数据实例 | 独立部署，`noeviction`，靠业务清理与容量规划 |
| TTL | 缓存必设；加随机抖动 |
| 大 Key | `UNLINK` + lazyfree；避免过期/淘汰时同步卡顿 |
| 告警 | 内存使用率、`evicted_keys` 速率、`rejected` 写错误、过期尖刺 |
| 雪崩 | 过期分散 + 互斥重建 + 多级缓存，见 [缓存雪崩](cache-avalanche.md) |
| 一致性 | TTL 是最终一致的兜底，不是实时双写的替代，见 [双写一致性](cache-db-consistency.md) |

## 7. 最小配置模板

### 7.1 纯缓存节点

```conf
maxmemory 8gb
maxmemory-policy allkeys-lru
maxmemory-samples 5
lazyfree-lazy-expire yes
lazyfree-lazy-eviction yes
```

### 7.2 业务数据节点（尽量不与缓存混用）

```conf
maxmemory 8gb
maxmemory-policy noeviction
lazyfree-lazy-server-del yes
```

业务写入路径仍应对临时 key（锁、验证码、限流计数）设置 TTL，避免泄漏。

## 相关文档

| 文档 | 关系 |
|------|------|
| [缓存穿透、击穿、雪崩](cache-avalanche.md) | TTL 抖动、逻辑过期，直接对应雪崩与击穿 |
| [大 Key](bigkey.md) | 大 Key 的过期删除与淘汰会造成主线程阻塞 |
| [持久化](persistence.md) | 过期 key 在 RDB/AOF 中的处理、主从差异 |
| [慢查询与监控](slowlog-monitor.md) | `evicted_keys`、`expired_keys`、碎片率等指标 |
| [数据库和缓存双写一致性](cache-db-consistency.md) | TTL 是所有一致性方案的最终兜底 |
| [电商秒杀系统设计](../flash-sale.md) | 库存 Key 被淘汰是秒杀中最隐蔽的超卖来源 |
