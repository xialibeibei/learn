# 多级缓存与分布式缓存：怎么实现、怎么保证一致性、各自用在哪

> 配套可运行 demo：[multi-cache-demo](demo/multi-cache-demo/README.md) —— 自研分片 LRU 本地缓存 + Redis 失效广播 + 墓碑抑制旧值回填 + L2 故障降级限流，本文 §3 与 §4 的结论都能在里面跑出来看。

## 0. 先厘清概念：这不是二选一

很多人把「多级缓存」和「分布式缓存」当成两种方案对比选型，其实它们是**两个不同维度**的东西：

| 维度 | 分布式缓存 | 多级缓存 |
|------|-----------|----------|
| 解决的问题 | 单机内存不够、多实例要**共享**同一份缓存数据 | 远程访问有网络开销、缓存层可能整体故障、热点集中在少数 key |
| 关注点 | 数据怎么**分片**、怎么**高可用** | 请求路径上摆**几层**缓存、层间怎么**收敛** |
| 典型形态 | Redis Cluster / Codis / Memcached 集群 | CDN → Nginx 本地 → 进程内 → Redis → DB |
| 关系 | 是多级缓存里的**其中一级**（通常是 L2） | 把分布式缓存**包在中间**的一整套架构 |

一句话：**分布式缓存是「一层怎么做大」，多级缓存是「多层怎么串起来」**。生产系统里绝大多数是「进程内本地缓存 + Redis 集群 + DB」的组合。

> 常见误解：「加了本地缓存就不需要 Redis 了」。本地缓存容量小、进程重启即丢、多实例天然不一致，只能做**加速层**，不能做**数据层**。

## 1. 缓存分层全景

一个完整的读请求可能穿过五层缓存：

```text
浏览器/App 本地缓存
      │ miss
      ▼
   CDN / 边缘节点            ← 静态资源、图片、JS、可公开的接口结果
      │ miss
      ▼
接入层缓存（Nginx/OpenResty） ← shared dict、proxy_cache，无业务侵入
      │ miss
      ▼
L1 进程内缓存（本地）         ← 纳秒~微秒级，无网络，多实例不一致
      │ miss
      ▼
L2 分布式缓存（Redis 集群）    ← 亚毫秒~毫秒级，跨实例共享，主力缓存层
      │ miss
      ▼
      DB（MySQL）             ← 最终数据源
```

各层的量级差异是分层的根本理由：

| 层级 | 典型延迟 | 容量 | 命中率目标 | 一致性 |
|------|----------|------|-----------|--------|
| 进程内 L1 | 100ns ~ 1µs | 几十 MB ~ 几 GB（受 GC 制约） | 热点数据 80%+ | 最差，实例间独立 |
| Redis L2 | 0.3 ~ 2ms（含网络） | 几十 GB ~ TB（集群） | 整体 95%+ | 最终一致，全实例统一 |
| DB | 1 ~ 100ms | 无上限 | - | 数据源 |

**分层的收益不是线性的**：L2 命中率已经 99% 时，再加 L1 只能省掉那 1% 之外的网络往返，收益主要体现在「削掉 Redis 的 QPS 和带宽」，而不是「降低平均延迟」。所以要不要上 L1，看的是**单 key QPS 是否集中**，而不是「架构看起来是否高级」。

## 2. 分布式缓存是怎么实现的

### 2.1 数据分片：三种路由方式

单机内存放不下，就要把 key 打散到多个节点，核心是「给定一个 key，算出它该去哪个节点」。

| 方式 | 算法 | 扩容影响 | 代表 |
|------|------|----------|------|
| 取模哈希 | `hash(key) % N` | **灾难性**：N 变化后几乎所有 key 都要换节点，缓存瞬间全 miss | 早期自研方案 |
| 一致性哈希 | key 和节点都映射到 `2^32` 的哈希环，key 顺时针找到第一个节点 | 只影响新节点与它前驱之间的那段 key | Memcached 客户端、Twemproxy |
| 哈希槽 | `CRC16(key) % 16384` 得到 slot，slot 再由运维/集群分配给节点 | 迁移**以 slot 为单位**，可精确控制、可灰度 | Redis Cluster |

一致性哈希必须配**虚拟节点**：物理节点直接上环时，环上分布不均会导致数据倾斜（某节点扛 50% 数据），给每个物理节点生成 150 ~ 200 个虚拟节点后分布才接近均匀。

哈希槽相当于在 key 与节点之间插了一个**固定数量的中间层**，把「key → 节点」的动态映射变成「key → slot（永久固定）」+「slot → 节点（可迁移）」，这也是 Redis Cluster 选 16384 这个数字的背景，见 [为什么 Redis 集群有 16384 个槽](redis/cluster-slots.md)。

### 2.2 路由放在哪：客户端 / 代理 / 服务端

| 模式 | 路由位置 | 优点 | 缺点 | 代表 |
|------|----------|------|------|------|
| 客户端分片 | 业务进程内的 SDK | 无中间跳数，延迟最低 | 每种语言都要实现一套；扩容要改配置重启一批应用 | Memcached 客户端、Jedis Sharded |
| 代理分片 | 独立 Proxy 进程 | 业务无感知，运维集中；可做连接池复用 | 多一跳网络；Proxy 本身要高可用 | Twemproxy、Codis、云厂商 Redis 代理 |
| 服务端集群 | 节点自己告诉客户端 | 无中心节点，节点间 Gossip 同步拓扑 | 客户端要支持 `MOVED`/`ASK` 重定向 | Redis Cluster |

Redis Cluster 的关键机制：客户端本地缓存一份 slot → 节点映射，key 算错节点时服务端返回 `MOVED`（映射已变更，更新本地路由表）或 `ASK`（slot 正在迁移中，本次请求临时重定向）。

### 2.3 高可用：主从 + 自动故障转移

| 部署形态 | 故障转移 | 适用 |
|----------|----------|------|
| 单机 | 无 | 本地开发 |
| 主从 | 手动切换 | 读扩展，不算高可用 |
| 主从 + Sentinel | Sentinel 集群投票选新主，通知客户端 | 数据量不大、只需高可用 |
| Cluster | 分片内主从，节点间 Gossip 判定下线并选主 | 数据量大、需要水平扩容 |

### 2.4 必须知道的分布式缓存限制

| 限制 | 说明 | 应对 |
|------|------|------|
| **跨 slot 操作不可用** | `MGET`、`Lua`、事务要求所有 key 在同一 slot，否则报 `CROSSSLOT` | 用 hash tag（`{user:10086}:profile`）把关联 key 绑到同一 slot |
| **主从复制是异步的** | 主库写成功即返回，failover 时未同步的写会**丢** | `WAIT` 命令可等待 N 个副本确认，但它只保证「副本收到」，不是强一致，且会显著拉高延迟 |
| **不能当强一致存储** | 网络分区期间旧主可能仍在接受写入，恢复后被覆盖 | 强一致需求用 etcd/DB，缓存别背这个责任 |
| **热点无法靠分片解决** | 同一个 key 永远落在同一节点，分片再多也没用 | 见 [热 Key](redis/hotkey.md)，靠本地缓存 / 打散 / 分段 |
| **大 Key 放大一切问题** | 单 key 过大导致网络、阻塞、迁移全部变慢 | 见 [大 Key](redis/bigkey.md) |

> 注意最后两条：**热 Key 和大 Key 是分布式缓存自身解决不了的问题**，热 Key 恰恰是引入多级缓存最正当的理由。

## 3. 多级缓存是怎么实现的

### 3.1 L1 本地缓存的实现要点

本地缓存不是一个 `map[string]any` 就完事，四件事必须有：

| 要点 | 原因 | 做法 |
|------|------|------|
| **容量上限 + 淘汰** | 没有上限的进程内缓存等于内存泄漏 | LRU / LFU / W-TinyLFU，按条数或字节数限制 |
| **短 TTL** | 这是层间不一致的**根本兜底**，不是可选项 | 秒级（1 ~ 10s）；配置类可放宽到分钟级 |
| **控制 GC 压力** | Go 里大 map 会被 GC 反复扫描，堆内对象越多 STW 标记成本越高 | 缓存序列化后的 `[]byte`、限制条数、必要时用 bigcache 之类的分片/堆外方案，见 [Go GC](go/gc.md) |
| **回源并发合并** | L1 过期瞬间同一 key 的并发请求会一起打 L2/DB | 进程内用 `singleflight`，跨进程仍需 L2 层互斥，见 [缓存击穿](redis/cache-avalanche.md) |

选型：Java 用 Caffeine（W-TinyLFU，命中率优于 Guava Cache）；Go 用 `ristretto`、`bigcache`，或基于 `golang.org/x/sync/singleflight` + 分片 map 自研。

### 3.2 完整读路径：Get

调用链：请求 → [Get](#32-完整读路径get) → [loadL2](#33-回源与并发合并loadl2) → [loadDB](#33-回源与并发合并loadl2) → 逐层回填

```go
// Get 多级缓存读取
//
// 流程：
// 1. 查 L1 本地缓存，命中直接返回
// 2. L1 miss，用 singleflight 合并同 key 的并发回源
// 3. 查 L2 Redis，命中则回填 L1（短 TTL）后返回
// 4. L2 miss，回源 DB，同时回填 L2 与 L1
func (c *MultiCache) Get(ctx context.Context, key string) ([]byte, error) {
    // 1. L1
    if v, ok := c.l1.Get(key); ok {
        metrics.Hit("l1")
        return v, nil
    }

    // 2. 同一进程内同 key 只放行一个回源请求
    v, err, _ := c.sf.Do(key, func() (interface{}, error) {
        return c.loadL2(ctx, key)
    })
    if err != nil {
        return nil, err
    }
    return v.([]byte), nil
}
```

### 3.3 回源与并发合并：loadL2

```go
// loadL2 从 L2/DB 回源，并逐层回填
//
// 流程：
// 1. 读 Redis，命中则回填 L1 后返回
// 2. Redis miss，读 DB（DB 层再加互斥锁防击穿）
// 3. 空结果也要缓存（短 TTL 空值），防止缓存穿透
// 4. 回填 L2（TTL 加随机抖动）与 L1
func (c *MultiCache) loadL2(ctx context.Context, key string) ([]byte, error) {
    b, err := c.rdb.Get(ctx, key).Bytes()
    if err == nil {
        c.l1.Set(key, b, c.l1TTL) // l1TTL = 3s
        metrics.Hit("l2")
        return b, nil
    }
    if err != redis.Nil {
        // Redis 故障：降级读 DB，但必须叠加回源限流，否则 DB 被打穿
        return c.loadDB(ctx, key)
    }

    b, err = c.loadDB(ctx, key)
    if err != nil {
        return nil, err
    }
    // TTL 抖动，避免批量同时失效引发雪崩
    ttl := c.l2TTL + time.Duration(rand.Intn(300))*time.Second
    c.rdb.Set(ctx, key, b, ttl)
    c.l1.Set(key, b, c.l1TTL)
    return b, nil
}
```

三点容易漏掉的细节：

1. **Redis 故障时的降级要限流**：L2 全挂时 L1 的命中率通常只有 30% ~ 80%，剩下的全部落到 DB。必须配合回源限流/熔断，见 [限流](redis/rate-limit.md)。
2. **空值也要缓存**，否则不存在的 key 每次都穿到 DB，见 [缓存穿透](redis/cache-avalanche.md)。
3. **L1 的 TTL 决定了一致性窗口下界**，写入路径再怎么优化，L1 里的旧值也至少能活 `l1TTL`（若无广播失效）。

### 3.4 写路径：Invalidate

写路径的原则是**只删不更新，且要删两层**：

```go
// Invalidate 写后失效
//
// 流程：
// 1. 先写 DB（事务内完成业务写入）
// 2. 删除 L2 缓存
// 3. 广播失效消息，让所有实例删除本地 L1
// 4. 本实例也要删自己的 L1（广播可能不回投给自己）
func (c *MultiCache) Invalidate(ctx context.Context, key string) error {
    if err := c.db.Update(ctx, key); err != nil {
        return err
    }
    c.rdb.Del(ctx, key)        // L2
    c.l1.Del(key)              // 本实例 L1
    c.publishInvalidate(key)   // 广播其他实例的 L1
    return nil
}
```

为什么不「更新缓存」而是「删除缓存」：写写并发下两个请求的「写 DB」和「更新缓存」顺序可能倒挂，导致缓存留旧值；且写多读少时更新缓存纯属浪费。四种更新策略的完整对比见 [数据库和缓存双写一致性](redis/cache-db-consistency.md)。

### 3.5 接入层与 CDN 缓存

这两层常被忽略，但对静态化程度高的业务收益极大：

| 层 | 实现 | 适用 |
|----|------|------|
| CDN | 缓存静态资源与可公开的接口 JSON | 图片、JS/CSS、商品详情页、榜单快照 |
| Nginx `proxy_cache` | 磁盘缓存响应体，按 URL 做 key | 无个性化的 GET 接口 |
| OpenResty `lua_shared_dict` | Worker 间共享的内存字典，Lua 直接读写 | 秒杀「售罄」标记、开关、限流计数 |

它们的特点是**离用户最近、无业务侵入，但失效最难控制**（CDN 刷新有延迟）。所以只放「能容忍分钟级旧值」或「变更时可主动刷新」的数据。

## 4. 一致性怎么保证

### 4.1 先接受一个前提

**只要用了缓存，就不可能有强一致。** 缓存和 DB 是两个独立数据源，没有跨系统事务；分层越多，不一致窗口越大：

```text
总不一致窗口 ≈ L2 与 DB 的不一致窗口
             + 失效广播延迟（或 L1 的 TTL，取决于是否有广播）
```

因此一致性设计的真实目标是三条：**窗口足够短、窗口内影响可接受、异常时能自动收敛**。

### 4.2 L2 ↔ DB：已有成熟结论

推荐 **Cache Aside（先写 DB，再删缓存）+ TTL 兜底 + binlog 订阅补偿**。四种策略的概率分析、延迟双删为什么不能用 `sleep`、binlog 链路的可靠性边界，仓库里已有完整推演，不再重复：[数据库和缓存双写一致性](redis/cache-db-consistency.md)。

只强调一点：**读写分离会显著放大不一致窗口**，因为回源读的是从库，主从延迟会直接叠加进窗口。多级缓存下这个旧值还会被回填到 L1 再驻留几秒。

### 4.3 L1 ↔ L2：多级缓存真正的难点

L1 在每个实例的进程内，没有任何天然的同步机制。有五种手段，实践中是**组合使用**：

| 手段 | 收敛速度 | 可靠性 | 复杂度 | 说明 |
|------|----------|--------|--------|------|
| **短 TTL 被动过期** | 等于 TTL（秒级） | 最高（不依赖任何外部链路） | 最低 | **必选兜底**，其他手段都只是加速 |
| Redis Pub/Sub 广播 | 毫秒级 | 低（fire-and-forget，断连即丢） | 低 | 最常用的加速手段 |
| MQ 广播消费 | 毫秒 ~ 秒级 | 高（可持久化、可重投） | 中 | 每个实例独立消费组 / 广播模式 |
| 版本号轮询 | 轮询间隔（秒级） | 高（拉模型，不怕丢消息） | 中 | 配置类数据常用 |
| binlog 订阅后广播 | 秒级 | 高（不漏事件、业务无侵入） | 高 | 与 L2 的补偿链路复用 |

#### 手段一：Redis Pub/Sub 广播失效

调用链：写请求 → [Invalidate](#34-写路径invalidate) → [publishInvalidate](#手段一redis-pubsub-广播失效) → 各实例 [subscribeInvalidate](#手段一redis-pubsub-广播失效) → 删除本地 L1

```go
// publishInvalidate 广播失效消息
func (c *MultiCache) publishInvalidate(key string) {
    msg, _ := json.Marshal(invalidateMsg{Key: key, From: c.nodeID, At: time.Now().UnixMilli()})
    c.rdb.Publish(context.Background(), "cache:invalidate", msg)
}

// subscribeInvalidate 订阅失效消息，进程启动时以独立 goroutine 运行
//
// 流程：
// 1. 订阅失效频道
// 2. 收到消息后删除本地 L1
// 3. 记录 tombstone，抑制「删除后旧值又被回填」
// 4. 连接断开自动重连；重连期间的丢失由 L1 短 TTL 兜底
func (c *MultiCache) subscribeInvalidate(ctx context.Context) {
    sub := c.rdb.Subscribe(ctx, "cache:invalidate")
    for m := range sub.Channel() {
        var msg invalidateMsg
        if json.Unmarshal([]byte(m.Payload), &msg) != nil {
            continue
        }
        c.l1.Del(msg.Key)
        c.tomb.Mark(msg.Key, 500*time.Millisecond) // 见 4.4
    }
}
```

Pub/Sub 的三个真实缺陷，必须知道：

| 缺陷 | 后果 | 应对 |
|------|------|------|
| **无持久化、无 ACK** | 实例重启、网络抖动、GC 停顿期间的消息直接丢失，该实例的 L1 会一直留旧值到 TTL | 短 TTL 兜底；重要数据改用 MQ |
| **Cluster 下广播放大** | Redis 7.0 之前 `PUBLISH` 会被广播到集群所有节点，高频失效会吃掉节点间带宽 | Redis 7.0+ 用 sharded pub/sub（`SPUBLISH`/`SSUBSCRIBE`），消息只在所属 slot 的分片内传播 |
| **消息无序** | 同一 key 的多次失效乱序到达本身无害（删除幂等），但「失效」与「回填」之间会乱序 | 见 4.4 的 tombstone |

> 另一种写法是用 keyspace notification 监听 `__keyevent@0__:del`，好处是不用业务显式广播。但它同样是 Pub/Sub 语义（会丢），事件量大时开销明显，且默认关闭，实践中不如显式广播可控。

#### 手段二：MQ 广播

把失效消息发到 MQ，**每个应用实例使用不同的 consumer group**（或 RocketMQ 的广播消费模式），这样每个实例都能收到全量消息：

```text
写请求 → 写 DB → 删 L2 → 发送失效消息到 MQ Topic
                              │
        ┌─────────────────────┼─────────────────────┐
        ▼                     ▼                     ▼
   实例 A（group-A）      实例 B（group-B）     实例 C（group-C）
   删除本地 L1            删除本地 L1           删除本地 L1
```

比 Pub/Sub 强的地方是消息可持久化、实例重启后能补消费；代价是延迟略高、要处理 group 随实例动态创建（容器化环境下 group 名可用 Pod 名，注意清理僵尸 group 的堆积）。

#### 手段三：版本号轮询（推荐给配置类数据）

不广播具体 key，而是在 Redis 里维护一个**全局版本号**，各实例定时（1 ~ 5s）只读这一个 key，版本变了才重新加载：

```go
// refreshIfChanged 定时检查版本号，变更时重载本地快照
//
// 流程：
// 1. 读取 Redis 中的版本号（一次 GET，开销极低）
// 2. 与本地版本一致则直接返回
// 3. 不一致则从 L2/DB 全量重载，并更新本地版本
func (c *ConfigCache) refreshIfChanged(ctx context.Context) error {
    ver, err := c.rdb.Get(ctx, "config:version").Int64()
    if err != nil {
        return err // 拿不到版本号时保持旧快照，不要清空
    }
    if ver == c.localVer.Load() {
        return nil
    }
    snapshot, err := c.loadAll(ctx)
    if err != nil {
        return err
    }
    c.snapshot.Store(snapshot)
    c.localVer.Store(ver)
    return nil
}
```

它的优势是**拉模型不怕丢消息**：任何原因导致的漏更新，下一个轮询周期都会自动收敛。缺点是数据量大时不适合全量重载，只适合低基数的配置、字典、开关、灰度规则。

#### 手段四：写后延迟二次失效

跨机房、主从延迟大的场景，一次失效可能删得太早（删完之后旧值又被回填）。做法是投递一个延迟任务，几百毫秒后再删一次两层缓存。注意**不要在请求线程里 `sleep`**，用 MQ 延迟消息或 [Redis ZSET 延迟队列](redis/zset-rank-delay.md)。

### 4.4 一个容易忽略的时序坑：失效被回填覆盖

多级缓存下这个坑比单层更明显：

```text
时刻 1：实例 A 的读请求 miss，开始回源，从 DB 读到旧值 V1（慢查询，耗时 200ms）
时刻 2：写请求更新 DB 为 V2，删 L2，广播失效
时刻 3：实例 A 收到失效消息，删掉 L1（此时 L1 里本来就没有）
时刻 4：实例 A 的回源返回，把 V1 写进 L1 和 L2  ← 旧值复活，且驻留一个完整 TTL
```

失效消息到得再快也没用，因为它到的时候旧值**还没写进来**。两种处理：

| 方案 | 做法 | 代价 |
|------|------|------|
| **tombstone（推荐）** | 失效时给 key 打一个只保留数百毫秒的墓碑；回填前检查：若本次回源**开始于失效之前**，则丢弃这次回填 | 需要给每次回源带上「开始时刻」；墓碑本身占少量内存 |
| 缩短窗口 | 只靠短 TTL + 延迟二次失效降低概率 | 简单，但旧值仍会存在一小段时间 |

墓碑的「开始时刻」建议用**单调递增的逻辑计数器**而不是 `time.Now()`：这里判定的是事件先后，而 Windows 与部分容器环境下墙上时钟的分辨率可能只有毫秒甚至更粗，「失效」与「紧随其后的读」会落在同一个时间戳上，保守判定就会把大量正常回填也拦掉，表现为缓存莫名其妙填不进去。配套 demo 里最初正是用时间戳实现的，被单元测试直接抓到了这个坑（[实现](demo/multi-cache-demo/internal/localcache/tombstone.go)）。

墓碑的**保留窗口必须覆盖回源耗时的 p99**，这一点比它看起来重要得多。墓碑不能永久保留（否则就是个只增不减的 map），但窗口一旦短于回源耗时，慢回源返回时墓碑已经被当作过期清掉，旧值照样写回——墓碑等于没设，而且监控上完全看不出来。两侧代价并不对等：窗口开大只是多几次回源，窗口开小则是旧值驻留一整个 L2 TTL，所以应当宁大勿小。这个失败态在配套 demo 里可以直接跑出来（[实验四](demo/multi-cache-demo/README.md#实验四慢回源墓碑以及墓碑窗口该设多大)：窗口 200ms 配 800ms 回源，两层缓存双双被写脏）。

顺带一提，这类问题**在单元测试里发现不了**：测试里的回源都是瞬间返回的，窗口取多少都够用。它只在「回源真的慢」时才现形，而这恰恰是墓碑唯一有用的场景。

同样的道理适用于 L2：这就是 [数据库和缓存双写一致性](redis/cache-db-consistency.md) 里「先写库再删缓存仍有脏数据窗口」的那个交错场景，只是多级缓存把驻留时间从「一个 L2 TTL」变成了「L1 + L2 两个 TTL」。

### 4.5 按一致性要求选手段

| 业务对旧值的容忍度 | 推荐组合 |
|-------------------|----------|
| 容忍分钟级（首页配置、榜单、文案） | L1 分钟级 TTL + 版本号轮询；可加 CDN/Nginx 层 |
| 容忍秒级（商品基础信息、类目、开关） | L1 秒级 TTL + Pub/Sub 广播失效 + L2 Cache Aside |
| 只容忍毫秒级（价格、优惠、库存展示） | **不放 L1**，只用 L2 + Cache Aside + binlog 补偿 |
| 不容忍（库存扣减、余额、下单校验） | 不走缓存读判断；用 Redis Lua 原子扣减或 DB 行锁，见 [电商秒杀系统设计](flash-sale.md) |

> 判断依据是「**读到旧值会不会造成业务损失**」，而不是「数据看起来重不重要」。商品价格展示读到 1 秒旧值只是展示问题，但**下单时的价格校验必须回源**——同一份数据在不同链路上可以有不同的一致性要求，这是最实用的一条设计原则。

## 5. 使用场景

### 5.1 什么数据适合放 L1 本地缓存

必须**同时**满足：

| 条件 | 原因 | 反例 |
|------|------|------|
| 读多写少 | 写多则频繁失效，L1 命中率上不去，还多一层广播开销 | 实时计数器 |
| **key 基数低** | 高基数下每个实例都要缓存全量才有命中率，内存放不下 | 用户维度数据（`user:{id}`，上亿 key） |
| 单实例访问集中 | 命中率靠重复访问，均匀分散的 key 缓存了也不命中 | 长尾商品详情 |
| 容忍秒级旧值 | L1 的一致性下界就是 TTL | 账户余额 |
| value 体积小 | 大对象吃内存、加重 GC | 大列表、大 JSON |

典型清单：全局配置与开关、灰度规则、类目/字典/地区表、限流阈值、首页楼层、秒杀「已售罄」标记、热门商品 TopN、鉴权用的公钥与路由表。

### 5.2 什么数据不适合放 L1

| 数据 | 原因 |
|------|------|
| 用户个人数据（订单、收货地址、余额） | key 基数极大、命中率低、旧值影响大 |
| 库存、优惠券余量 | 需要原子扣减，读缓存判断毫无意义 |
| 会话数据 | 必须跨实例共享，否则请求换实例就丢；这正是 L2 的职责 |
| 高频变更的实时统计 | 失效比命中还频繁 |

### 5.3 分布式缓存 L2 的典型场景

| 场景 | 用法 |
|------|------|
| 共享会话 / Token | 无状态应用的必需品，天然要求跨实例共享 |
| DB 查询结果缓存 | 挡住 90%+ 的读，Cache Aside 标准用法 |
| 计数器 / 限流 | `INCR` 原子性，见 [限流](redis/rate-limit.md) |
| 排行榜 / 延迟队列 | ZSET，见 [ZSET 排行榜与延迟队列](redis/zset-rank-delay.md) |
| 分布式锁 | 见 [分布式锁](redis/distributed-lock.md) |
| 库存扣减 | Lua 原子判断+扣减，见 [电商秒杀系统设计](flash-sale.md) |

### 5.4 决策树

```mermaid
flowchart TD
    A[需要缓存] --> B{要跨实例共享吗}
    B -->|要，如会话/锁/计数| C[只用 L2 分布式缓存]
    B -->|不强制| D{单 key QPS 是否集中}
    D -->|分散，无热点| C
    D -->|集中，存在热 Key| E{能容忍秒级旧值吗}
    E -->|不能| F[只用 L2 + binlog 补偿<br/>关键链路回源校验]
    E -->|能| G{key 基数}
    G -->|低，配置/字典类| H[L1 分钟级 TTL<br/>+ 版本号轮询]
    G -->|中，热点商品类| I[L1 秒级 TTL<br/>+ Pub/Sub 广播失效<br/>+ tombstone]
    G -->|高，用户维度| C
    C --> J[Cache Aside + TTL 抖动<br/>+ 空值缓存 + binlog 兜底]
```

### 5.5 反面案例

| 做法 | 问题 |
|------|------|
| 给用户维度数据加本地缓存 | 上亿 key，每实例命中率不到 1%，纯浪费内存和 GC |
| 本地缓存不设容量上限 | 内存缓慢涨到 OOM，且现象滞后难排查 |
| 本地缓存不设 TTL，只靠广播失效 | 广播一丢，旧值**永久**驻留，故障不会自愈 |
| 用本地缓存读库存再判断能不能下单 | 必然超卖，缓存不能承担原子判断 |
| L1 和 L2 用同一个 TTL（比如都 30 分钟） | 不一致窗口被放大到 30 分钟，L1 应该比 L2 短一到两个数量级 |
| 引入 L1 却不加监控 | 出现数据不一致投诉时，完全无法判断是哪一层的旧值 |

## 6. 工程落地清单

| 项 | 建议 |
|----|------|
| TTL 设置 | L1 秒级、L2 分钟到小时级，且 L2 TTL 必须加随机抖动 |
| 容量 | L1 按条数或字节数设上限 + LRU/LFU 淘汰 |
| 防击穿 | L1 层 `singleflight` + L2 层互斥重建（或逻辑过期） |
| 防穿透 | 空值短 TTL 缓存 / 布隆过滤器 |
| 降级 | L2 故障时限流回源 DB，并允许返回 L1 旧值 |
| 失效链路 | 广播 + 短 TTL 双保险，广播失败不影响主流程 |
| 监控 | **分层统计命中率**（L1/L2/DB 各自 QPS 与命中率）、失效消息积压与丢失、L1 内存占用与 GC 停顿 |
| 预热 | 上线/扩容时预热 L2；L1 靠流量自然预热，避免启动瞬间全量回源 |
| 排查工具 | 提供「按 key 查看各层当前值 + 剩余 TTL」的内部接口，一致性问题定位效率天差地别 |
| 压测 | 必须压「缓存全 miss」和「L2 整体宕机」两个场景，而不是只压命中路径 |

## 7. 相关文档

| 文档 | 关系 |
|------|------|
| [multi-cache-demo](demo/multi-cache-demo/README.md) | 本文的可运行实现：分层读写、失效广播、墓碑、降级限流、分层排查接口 |
| [数据库和缓存双写一致性](redis/cache-db-consistency.md) | 本文 4.2 的完整展开：四种更新策略、延迟双删、binlog 订阅 |
| [缓存穿透、击穿、雪崩](redis/cache-avalanche.md) | 回源保护，多级缓存是其中一种雪崩应对手段 |
| [热 Key 问题](redis/hotkey.md) | 引入 L1 本地缓存最主要的动因 |
| [大 Key 问题](redis/bigkey.md) | 大 value 放本地缓存会放大 GC 问题 |
| [过期删除与内存淘汰](redis/expire-eviction.md) | TTL 兜底机制与淘汰策略 |
| [为什么 Redis 集群有 16384 个槽](redis/cluster-slots.md) | 哈希槽分片的取值背景 |
| [限流](redis/rate-limit.md) | 缓存失效时的回源保护 |
| [分布式数据一致性](distributed-consistency.md) | 缓存一致性在整体一致性方案中的位置 |
| [电商秒杀系统设计](flash-sale.md) | 多级缓存 + 分段库存的实战落地 |
| [Go GC](go/gc.md) | 本地缓存的 GC 压力来源 |
| [故障排查思路](troubleshooting.md) | 缓存相关线上问题的排查路径 |

## 参考资料

- [Caching Strategies and How to Choose the Right One（AWS）](https://aws.amazon.com/caching/best-practices/)
- [Redis Cluster Specification](https://redis.io/docs/latest/operate/oss_and_stack/reference/cluster-spec/)
- [Redis Sharded Pub/Sub](https://redis.io/docs/latest/develop/interact/pubsub/#sharded-pubsub)
- [Caffeine: W-TinyLFU 设计说明](https://github.com/ben-manes/caffeine/wiki/Efficiency)
- [Consistent Hashing with Bounded Loads（Google Research）](https://research.google/blog/consistent-hashing-with-bounded-loads/)
