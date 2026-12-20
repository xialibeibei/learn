# 短视频平台三题：关注 Feed 推送、私信不丢消息、新用户冷启动

围绕一个假想的短视频平台，讲清楚三件常被问到、也确实难做的事：

1. **用户发布新视频，怎么及时送到订阅者眼前**（关注流 / Feed 分发）
2. **用户私信，怎么保证消息不丢、不重、不乱序**（IM 可靠投递）
3. **新用户刚注册，没有任何画像，推什么**（推荐冷启动）

三者看似无关，底层却共用同一套基建：可靠消息投递、长连接网关、扩散写入与容量控制。文末会单独收敛这部分。

相关专题可交叉阅读：

| 方向 | 文档 |
|------|------|
| 消息队列 / Stream | [redis/stream-mq.md](redis/stream-mq.md) |
| ZSET 排行榜与延迟队列 | [redis/zset-rank-delay.md](redis/zset-rank-delay.md)（收件箱、超时重投都靠它） |
| 大 Key 治理 | [redis/bigkey.md](redis/bigkey.md)（收件箱 ZSET 是典型大 Key 温床） |
| 热 Key | [redis/hotkey.md](redis/hotkey.md)（大 V 的粉丝列表、热门视频计数） |
| 过期与淘汰 | [redis/expire-eviction.md](redis/expire-eviction.md)（收件箱被淘汰＝用户刷不到内容） |
| 缓存与 DB 一致性 | [redis/cache-db-consistency.md](redis/cache-db-consistency.md) |
| 集群与 slot | [redis/cluster-slots.md](redis/cluster-slots.md)（扩散写入的分片路由） |
| 限流 | [redis/rate-limit.md](redis/rate-limit.md)（发布频控、私信反骚扰） |
| 分布式一致性 | [distributed-consistency.md](distributed-consistency.md)（本地消息表、最终一致） |
| 分布式事务 | [mysql/distributed_transactions.md](mysql/distributed_transactions.md) |
| 深分页 | [Elasticsearch/deep-pagination.md](Elasticsearch/deep-pagination.md)（时间线翻页同源问题） |
| 长连接网关扩缩容 | [websocket-scaling.md](websocket-scaling.md)（网关下线时消息怎么不丢） |
| 高并发漏斗 | [flash-sale.md](flash-sale.md) |
| 故障排查 | [troubleshooting.md](troubleshooting.md) |
| **配套可运行 demo** | [feed-demo](demo/feed-demo/README.md)（第 1 节的推拉结合实现，Go + Redis + MySQL） |

---

## 0. 先把边界定下来

不定量级的架构讨论都是空谈。本文假设：

| 指标 | 取值 | 影响 |
|------|------|------|
| MAU | 2 亿 | 决定关系链、收件箱的总存储 |
| DAU | 5000 万 | 决定「值得扩散」的用户范围 |
| 日发布视频数 | 500 万 | 扩散任务的源头量 |
| 人均关注数 | 中位数 150，长尾到几千 | 决定单次扩散的平均扇出 |
| 头部账号粉丝量 | 5000 万+ | **纯推模型在这里直接崩掉** |
| 日私信条数 | 3 亿 | 决定 IM 存储与长连接规模 |
| 在线长连接数 | 峰值 2000 万 | 决定接入层机器数 |

由此可以先算两笔账：

```text
关注流扩散写入 = 500万 × 150 ≈ 7.5 亿次/天
                 平均 ≈ 8.7k QPS，晚高峰按 6 倍算 ≈ 5万 QPS   -> 可接受

单个头部账号发一条 = 5000 万次写入
                 要求 30 秒内送达 -> 需要 166万 QPS 的瞬时扩散   -> 不可接受
```

**结论提前给出**：普通用户走写扩散（推），头部账号走读扩散（拉），两者在读取时归并。下面展开。

---

## 1. 发布新视频，如何及时推给订阅者

> 本节有配套的可运行实现：[feed-demo](demo/feed-demo/README.md)。
> 里面把推拉分层、扩散 worker 的断点续传、两路归并读取都落成了代码，
> 并提供四个对照实验（纯推 / 纯拉 / 开关僵尸粉丝过滤 / 大 V 是否扩散）。

### 1.1 三种模型的本质区别

| 模型 | 别名 | 写的时候做什么 | 读的时候做什么 |
|------|------|----------------|----------------|
| 推模型 | 写扩散、fan-out on write | 发布时把视频 ID 写进**每个粉丝**的收件箱 | 直接读自己的收件箱，一次查询搞定 |
| 拉模型 | 读扩散、fan-out on read | 只写作者自己的发件箱 | 读取时遍历**我关注的所有人**的发件箱，归并排序 |
| 推拉结合 | 混合模型 | 按作者分层，普通人推、大 V 不推 | 收件箱 + 大 V 发件箱，两路归并 |

各自的代价：

| 维度 | 推模型 | 拉模型 |
|------|--------|--------|
| 读延迟 | 极低，一次 ZSET 范围查询 | 高，扇出 N 次查询后归并 |
| 写放大 | **与粉丝数成正比**，头部账号是灾难 | 无写放大 |
| 存储 | 冗余严重，一条视频存 N 份索引 | 无冗余 |
| 实时性 | 扩散完成前，部分粉丝看不到（时间线撕裂） | 天然一致，发布即可见 |
| 关注/取关变更 | 需要回补或清理历史收件箱，很麻烦 | 立刻生效 |
| 僵尸用户 | 给半年不登录的用户白写一堆数据 | 不浪费 |

### 1.2 为什么必须是推拉结合

纯推的死穴是**扇出与时效的乘积**：5000 万粉丝要求 30 秒送达，等于 166 万 QPS 的写入尖峰，而且头部账号往往在同一时段（晚 8 点）集中发布，尖峰会叠加。

纯拉的死穴是**读扇出**：一个用户关注 2000 人，每次刷新要发 2000 次查询再归并，读 QPS 被放大 2000 倍，且无法缓存（每个人的关注集合都不同）。

分层规则（阈值要可配置、可热更新）：

| 作者类型 | 判定 | 分发方式 |
|----------|------|----------|
| 普通用户 | 粉丝数 < 10 万 | 写扩散到粉丝收件箱 |
| 中腰部 | 10 万 ~ 100 万 | 写扩散，但**只扩散给活跃粉丝**，非活跃粉丝走拉 |
| 头部 / 大 V | > 100 万 | 不扩散，只写自己的发件箱，读时拉取 |

> **关键补充：粉丝也要分层。**
> 只按作者分层不够。一个 8 万粉丝的作者，其中 7 万是半年没登录的僵尸号，扩散给他们纯属浪费内存。
> 做法：维护一个「近 30 天活跃用户」的 bitmap 或布隆过滤器，扩散前过滤；
> 非活跃用户**首次回归登录时**，用拉模型现场构建一次收件箱（回补），之后恢复推模型。

### 1.3 数据结构

```text
# 用户收件箱（推模型的落点），只保留最近 N 条
KEY   feed:inbox:{userId}           TYPE ZSET
      member = videoId
      score  = 发布时间戳(ms)  或  雪花 ID（推荐，天然单调且能去重）
      裁剪   = ZREMRANGEBYRANK key 0 -(N+1)，N 取 300~500

# 作者发件箱（拉模型的数据源），大 V 必备，普通用户也建议有
KEY   feed:outbox:{authorId}        TYPE ZSET
      member = videoId
      score  = 发布时间戳(ms)
      保留   = 最近 1000 条，更早的落 DB

# 我关注的大 V 列表（读取时需要遍历）
KEY   follow:bigv:{userId}          TYPE SET     -- 数量少，通常几十个以内

# 视频元数据
KEY   video:meta:{videoId}          TYPE STRING/HASH，MGET 批量取
```

`score` 用**雪花 ID 而不是时间戳**的好处：同一毫秒发布的多条视频不会因为 score 相同而顺序抖动，翻页游标也更稳定。

### 1.4 容量：收件箱是最贵的一块

```text
活跃用户 1 亿（近 30 天）× 每人保留 300 条 × 每条约 70 B（member + score + skiplist 开销）
≈ 2.1 TB
```

纯内存 Redis 存 2 TB 的成本很难接受，可选三条路：

| 方案 | 做法 | 适用 |
|------|------|------|
| 缩短保留长度 | Redis 只存最近 100 条，翻页到更深处走 DB / KV 归并 | 最常用，绝大部分用户只刷前几屏 |
| 换存储引擎 | 收件箱落 Pika / Tair（SSD 型）或 HBase、TiKV | 数据量大、成本敏感 |
| 缩小扩散人群 | 只扩散给近 7 天活跃用户，其余登录时回补 | 僵尸用户占比高时收益最大 |

无论哪种，**收件箱 ZSET 必须有长度上限**，否则关注了几千人的重度用户会把单 Key 撑成大 Key，`ZRANGE` 一次就能拖慢整个分片（参见 [redis/bigkey.md](redis/bigkey.md)）。

### 1.5 发布链路：怎么保证扩散任务不丢

发布是典型的「本地事务 + 下游动作」场景，直接在业务代码里 `发布成功后 for 循环写 Redis` 有两个致命问题：接口会超时，进程重启任务就丢了。

标准做法是 **本地消息表 / 事务消息 → MQ → 异步分批扩散**：

```mermaid
flowchart TD
    A["作者发布视频"] --> B["视频服务: 同一事务内<br/>写 t_video + 写 t_local_message"]
    B --> C["转码 / 审核"]
    C -->|审核通过| D["投递 MQ: video.published"]
    D --> E["扩散服务消费"]
    E --> F{"作者是大 V?"}
    F -->|是| G["只写 outbox<br/>不扩散"]
    F -->|否| H["分页拉取粉丝列表<br/>每批 1000 个"]
    H --> I["过滤非活跃粉丝"]
    I --> J["Pipeline 批量 ZADD 收件箱<br/>+ ZREMRANGEBYRANK 裁剪"]
    J --> K{"还有下一页?"}
    K -->|是| H
    K -->|否| L["扩散完成, 打点上报耗时"]
    G --> M["给在线粉丝推红点"]
    L --> M
```

几个必须注意的点：

| 点 | 说明 |
|----|------|
| 审核后才扩散 | 审核未通过的视频扩散出去再撤回，成本极高。**扩散动作要挂在审核通过事件上**，不是发布事件上 |
| 分批 + 游标 | 粉丝列表按 `id > lastId LIMIT 1000` 游标翻页，绝不能 `OFFSET`（深分页问题同 [deep-pagination.md](Elasticsearch/deep-pagination.md)） |
| 幂等 | `ZADD` 同 member 重复写只是更新 score，天然幂等；消息重复消费不会产生脏数据 |
| 断点续传 | 每批完成后把 `lastFollowerId` 写回任务表，worker 崩溃后从断点继续，而不是从头重来 |
| 扩散限速 | 大扇出任务要限速，否则一个百万粉账号的扩散会把 Redis 分片打满，影响全站读取 |
| 优先级队列 | 活跃粉丝先扩散、非活跃粉丝后扩散；让「最可能马上刷到」的人先看到 |

### 1.6 读取链路：两路归并

```mermaid
sequenceDiagram
    participant C as 客户端
    participant F as Feed 服务
    participant R as Redis
    participant K as 大V发件箱
    participant M as 视频元数据

    C->>F: 拉关注流(cursor)
    F->>R: ZREVRANGEBYSCORE inbox:{uid} (cursor +inf LIMIT 20
    R-->>F: 普通作者的 20 条
    F->>R: SMEMBERS follow:bigv:{uid}
    R-->>F: 我关注的大V(通常 < 50 个)
    F->>K: Pipeline 批量 ZREVRANGEBYSCORE outbox:{bigv}
    K-->>F: 每个大V最近 20 条
    F->>F: 归并排序 + 去重 + 过滤(已看/拉黑/下架)
    F->>M: MGET 视频元数据
    M-->>F: 标题/封面/作者/计数
    F-->>C: 20 条 + next_cursor
```

**翻页必须用游标，不能用 offset**。时间线是动态的，用 `LIMIT 20 OFFSET 40` 翻页时新内容不断插入头部，会导致重复和跳过。游标就是上一页最后一条的 score（雪花 ID），下一页取 `score < cursor` 的数据。

**已读去重**：用户已经刷过的视频不该再出现。常见做法是给每个用户维护一个近期曝光集合（布隆过滤器或 Redis SET，保留 7 天），读取时过滤。注意布隆过滤器有误判，会误伤少量正常内容，对 Feed 场景可以接受。

### 1.7 「及时」到底怎么保证

用户感知的「及时」分两层，不要混为一谈：

| 层次 | 手段 | 时延目标 |
|------|------|----------|
| 数据可见 | 扩散完成 / 大 V 发件箱写入 | 普通作者 P99 < 5s，大 V 写入即可见 |
| 用户被通知 | 长连接推「有新内容」红点 + 端上下拉刷新 | 秒级 |

**不要用长连接直接把视频内容推给几千万人**。正确做法是推一个极轻量的信号（比如 `{type: "feed_new", count: 3}`），客户端收到后展示「N 条新内容」气泡，用户点击时再走正常的拉取接口。这样长连接只承担通知，带宽和推送压力小两个数量级。

对于确实离线的用户，靠 APNs / FCM 等厂商通道做兜底推送，但要做**频次控制**，否则大 V 粉丝一天会被轰炸几十条。

### 1.8 容易翻车的边界情况

| 场景 | 处理 |
|------|------|
| 视频被删除 / 下架 | **不要**去几千万个收件箱里删。读取时用视频状态过滤（MGET 元数据后判断 status），惰性清理 |
| 审核被打回 | 同上，靠读时过滤；同时停止未完成的扩散任务 |
| 用户取关 | 不清历史收件箱，读取时按当前关注关系过滤即可；或者干脆不过滤（已推的旧内容看到无伤大雅，看业务口径） |
| 用户拉黑 | 必须读时强过滤，这是硬性要求 |
| 新关注 | 关注瞬间把对方最近 20 条塞进我的收件箱（回补），否则关注完刷不到任何内容，体验很差 |
| 私密 / 仅粉丝可见 | 扩散阶段就按可见性圈定人群，读时再校验一次 |
| 扩散中途失败 | 靠任务表的断点 + 定时扫描重试；扩散任务表要有状态和重试次数 |
| 定时发布 | 走延迟队列（[redis/zset-rank-delay.md](redis/zset-rank-delay.md)），到点再触发扩散 |

### 1.9 表结构

```sql
-- ---------------------------------------------------------------- 视频
CREATE TABLE `t_video` (
  `id`          bigint       NOT NULL              COMMENT '雪花 ID, 同时作为时间线 score',
  `author_id`   bigint       NOT NULL,
  `title`       varchar(200) NOT NULL DEFAULT '',
  `cover_url`   varchar(512) NOT NULL DEFAULT '',
  `play_url`    varchar(512) NOT NULL DEFAULT '',
  `duration`    int          NOT NULL DEFAULT 0    COMMENT '时长(秒)',
  `visibility`  tinyint      NOT NULL DEFAULT 0    COMMENT '0-公开 1-仅粉丝 2-私密',
  `status`      tinyint      NOT NULL DEFAULT 0    COMMENT '0-待审核 1-已发布 2-审核拒绝 3-已删除',
  `publish_at`  datetime         NULL DEFAULT NULL COMMENT '定时发布时间',
  `created_at`  datetime     NOT NULL DEFAULT CURRENT_TIMESTAMP,
  PRIMARY KEY (`id`),
  KEY `idx_author` (`author_id`, `id`)             COMMENT '作者发件箱回源',
  KEY `idx_status_publish` (`status`, `publish_at`)
) ENGINE = InnoDB COMMENT = '视频表';

-- ---------------------------------------------------------------- 关注关系
-- 两份冗余: 关注列表按 follower 分片, 粉丝列表按 followee 分片
CREATE TABLE `t_follow` (
  `follower_id` bigint   NOT NULL COMMENT '关注者',
  `followee_id` bigint   NOT NULL COMMENT '被关注者',
  `created_at`  datetime NOT NULL DEFAULT CURRENT_TIMESTAMP,
  PRIMARY KEY (`follower_id`, `followee_id`)
) ENGINE = InnoDB COMMENT = '关注表(按 follower_id 分片)';

CREATE TABLE `t_fan` (
  `followee_id` bigint   NOT NULL,
  `follower_id` bigint   NOT NULL,
  `active_flag` tinyint  NOT NULL DEFAULT 1 COMMENT '1-近30天活跃, 扩散时过滤用',
  `created_at`  datetime NOT NULL DEFAULT CURRENT_TIMESTAMP,
  PRIMARY KEY (`followee_id`, `follower_id`),
  -- 扩散时按主键游标翻页: WHERE followee_id = ? AND follower_id > ? ORDER BY follower_id LIMIT 1000
  KEY `idx_active` (`followee_id`, `active_flag`)
) ENGINE = InnoDB COMMENT = '粉丝表(按 followee_id 分片)';

-- ---------------------------------------------------------------- 扩散任务
CREATE TABLE `t_fanout_task` (
  `id`           bigint      NOT NULL AUTO_INCREMENT,
  `video_id`     bigint      NOT NULL,
  `author_id`    bigint      NOT NULL,
  `cursor_id`    bigint      NOT NULL DEFAULT 0 COMMENT '断点续传: 已扩散到的 follower_id',
  `done_count`   bigint      NOT NULL DEFAULT 0,
  `status`       tinyint     NOT NULL DEFAULT 0 COMMENT '0-待处理 1-进行中 2-完成 3-失败',
  `retry`        int         NOT NULL DEFAULT 0,
  `created_at`   datetime    NOT NULL DEFAULT CURRENT_TIMESTAMP,
  `updated_at`   datetime    NOT NULL DEFAULT CURRENT_TIMESTAMP ON UPDATE CURRENT_TIMESTAMP,
  PRIMARY KEY (`id`),
  UNIQUE KEY `uk_video` (`video_id`),
  KEY `idx_status` (`status`, `updated_at`)
) ENGINE = InnoDB COMMENT = '扩散任务表(支持断点续传与重试)';
```

---

## 2. 私信如何确保消息不丢

> 本节有配套的可运行实现：[im-demo](demo/im-demo/README.md)。
> 三个 ACK、事务内分配 seq、长连接路由表、超时重推、客户端空洞检测与补偿拉取
> 都落成了代码，并提供六个对照实验（其中「关掉重推 + 丢弃 80% 推送」这一个，
> 能直接看出消息为什么依然不丢）。

### 2.1 先把「不丢」拆开

「消息不丢」是个笼统说法，实际是三段链路，每一段都有独立的失败方式：

```text
① 发送方 -> 服务端        网络抖动、客户端进程被杀、服务端还没落库就宕机
② 服务端 -> 持久化存储    DB 主从切换、写入失败、只写了缓存没写库
③ 服务端 -> 接收方        接收方离线、长连接断开但服务端不知道、客户端收到但渲染前崩溃
```

对应三个 ACK：

| ACK | 触发时机 | 作用 |
|-----|----------|------|
| **Server ACK** | 服务端**持久化成功后**回给发送方 | 发送方的小转圈变成对勾；没收到就重发 |
| **Delivery ACK** | 接收方客户端收到并写入本地库后回给服务端 | 服务端才敢标记「已送达」；没收到就重推 |
| **Read ACK** | 接收方打开会话后上报已读位点 | 已读回执、未读数清理 |

> **最重要的一条原则**：
> **推送只是加速手段，真正保证不丢的是「客户端主动拉取补偿」。**
> 长连接必然会断，推送必然会丢。只要客户端每次上线、每次网络恢复、每次进前台都用本地最大 seq 去拉一次增量，消息就丢不了。
> 把可靠性押在推送上的设计，一定会在弱网用户身上翻车。

### 2.2 完整时序

```mermaid
sequenceDiagram
    participant A as 发送方客户端
    participant GW as 长连接网关
    participant S as IM 服务
    participant DB as 消息存储
    participant Q as MQ
    participant B as 接收方客户端

    A->>A: 生成 client_msg_id(本地唯一)<br/>写本地库, 状态=发送中
    A->>GW: 发送消息(client_msg_id)
    GW->>S: 转发
    S->>S: 生成 msg_id(雪花)
    S->>DB: 开事务
    DB->>DB: 幂等校验(client_msg_id 唯一键, 冲突则回滚返回原结果)
    DB->>DB: 事务内分配双方 seq(行锁持有到提交, 见 2.3)
    DB->>DB: 写消息体 + 双方收件箱索引 + 双方会话
    DB-->>S: 提交成功
    S-->>A: ① Server ACK(msg_id, seq, 服务器时间)
    A->>A: 状态=已发送

    S->>Q: 投递任务
    Q->>GW: 查路由: 接收方是否在线
    alt 在线
        GW->>B: 推送消息
        B->>B: 按 msg_id 去重, 写本地库
        B-->>GW: ② Delivery ACK
        GW->>S: 标记已送达
        Note over S: 超时收不到 ACK 就重推, 有限次后放弃<br/>但消息绝不删除, 留给 sync
    else 离线
        S->>S: 走厂商推送通道(仅通知, 不含全文)
    end

    Note over B,S: 客户端上线/网络恢复/进前台
    B->>S: ③ 拉增量: sync(last_seq)
    S->>DB: 查 seq > last_seq 的消息
    DB-->>S: 增量列表
    S-->>B: 补齐(这才是不丢的根本保障)
    B->>S: ④ 上报已读位点 read_seq
```

### 2.3 三个 ID，别搞混

| ID | 生成方 | 作用 |
|----|--------|------|
| `client_msg_id` | 发送方客户端（UUID / 设备号+本地自增） | **幂等键**。网络超时重发时，服务端靠它识别是同一条消息 |
| `msg_id` | 服务端（雪花 ID） | 全局唯一标识，客户端去重、引用回复、撤回都用它 |
| `seq` | 服务端，**按用户维度单调递增** | 排序 + 空洞检测 + 增量同步的游标 |

`seq` 是整套方案的核心，必须满足：

- **按用户维度递增**（不是按会话），这样一次 `sync(last_seq)` 就能拉齐这个用户所有会话的增量，多端同步也简单
- **连续无空洞**（或至少单调），客户端才能靠 `本地last_seq + 1 != 收到的seq` 判断中间漏了消息
- **分配顺序必须与落库的提交顺序一致**，否则照样丢消息，见下面这个坑

> **最容易踩的坑：seq 在事务外分配。**
> 直觉写法是用 Redis `INCR im:seq:{userId}` 分配，快且不占数据库。但只要分配发生在
> 持久化事务之外，就会出现这种情况：
>
> ```text
> 事务 A 拿到 seq=5，事务 B 拿到 seq=6
> B 先提交，A 还没提交
> 此时接收方 sync(last_seq=4) -> 只查到 6，客户端把本地水位记成 6
> A 随后提交，seq=5 落库
> 客户端下次 sync(6)，永远不会再查到 5 —— 这条消息就此丢失
> ```
>
> 两种可行的修法：
>
> 1. **把 seq 放进事务内自增**（`UPDATE t_im_user_seq SET seq = seq + 1`），行锁持有到提交，
>    分配顺序必然等于提交顺序。代价是每条消息给收发双方各加一次行锁，单聊完全扛得住。
>    [im-demo](demo/im-demo/README.md) 用的就是这个方案。
> 2. **按 `userId` 哈希到固定的单写入者串行处理**，用「同一个用户的消息只有一个写入者」
>    换取顺序一致，这时才能安全地用 Redis 号段模式。
>
> 记住结论：**光有一个单调递增的 seq 是不够的，它还得和提交顺序对齐。**

如果确实要用 Redis 号段模式（配合上面第 2 种修法），做法是一次取 1000 个，用完再取，DB 存已分配的最大号段，Redis 丢数据时按 DB 里的号段往前跳：

```lua
-- 号段内取号，取完返回 -1 让调用方去 DB 申请下一段（简化示意）
local cur = tonumber(redis.call('HGET', KEYS[1], 'cur') or '-1')
local max = tonumber(redis.call('HGET', KEYS[1], 'max') or '-1')
if cur < 0 or cur >= max then return -1 end
return redis.call('HINCRBY', KEYS[1], 'cur', 1)
```

### 2.4 逐段兜底

**① 发送方 → 服务端**

- 客户端发出前**先写本地数据库**，状态标记为「发送中」，UI 立刻展示（乐观渲染）
- 超时（一般 5~10s）未收到 Server ACK 就重发，指数退避，最多 N 次
- 重发带**同一个 `client_msg_id`**，服务端靠唯一索引幂等；不能每次重发都生成新 ID，否则对方会收到多条
- 彻底失败后消息留在本地，标记为「发送失败」，提供手动重发入口——**永远不要静默丢弃**

**② 服务端 → 存储**

- **必须持久化成功后才回 Server ACK**。先回 ACK 再异步落库，是最常见的丢消息写法
- 消息体和双方收件箱索引要么在同一事务，要么用本地消息表保证最终一致（见 [distributed-consistency.md](distributed-consistency.md)）
- Redis 只作为索引加速层，**不能作为唯一存储**（会被淘汰，见 [redis/expire-eviction.md](redis/expire-eviction.md)）

**③ 服务端 → 接收方**

- 推送后等 Delivery ACK，超时未收到则重推（有限次），仍失败就等对方主动拉
- 路由表（`userId -> 网关实例`）要有 TTL 和心跳保活，**不能相信「路由表里有就是在线」**
- 长连接断开时不删存量消息，一切靠客户端 `sync` 补齐

### 2.5 空洞检测：客户端怎么发现自己丢了消息

```text
本地 last_seq = 100
收到推送 seq = 101   -> 连续，直接入库
收到推送 seq = 105   -> 中间断了！立刻发起 sync(100)，把 101~105 全拉回来
```

这个机制让「推送丢失」变成一个**可自愈**的问题。没有它，丢一条就永远丢了。

### 2.6 不重复与有序

| 问题 | 解法 |
|------|------|
| 服务端重复落库 | `client_msg_id` 建唯一索引，冲突时返回已有的 `msg_id`，视为成功 |
| 客户端收到重复推送 | 按 `msg_id` 本地去重（推送 + sync 拉取必然会重叠，重复是常态，不是异常） |
| 消息乱序展示 | **一律按 `seq` 排序渲染，不按到达顺序、不按客户端时间**。客户端时间可能被用户改过 |
| 同一会话多端顺序不一致 | 会话内的展示顺序由服务端分配的 `msg_id`（雪花，含时间）决定，各端一致 |

### 2.7 多端同步与已读位点

每个设备维护自己的 `last_seq`，各自 `sync`，互不影响。已读位点有两个：

| 位点 | 含义 | 用途 |
|------|------|------|
| `read_seq`（我方） | 我已读到哪条 | 多端未读数同步：手机上读了，Pad 上的红点也要消掉 |
| `peer_read_seq`（对方） | 对方已读到哪条 | 展示「已读 / 未读」回执 |

未读数要**算出来**，**不要用独立计数器**——计数器一旦和消息不一致（漏加、重复减、多端并发清零）就再也对不上了。

但「算」的方式有个陷阱：**不能直接用 `last_seq - read_seq` 相减**。相减只在 seq 按会话分配时才成立；而我们的 seq 是按用户分配的（为的是一次 sync 拉齐所有会话），两个位点之间还夹着其他会话的消息，相减必然偏大。正确写法是数行数：

```sql
SELECT COUNT(*) FROM t_im_inbox
WHERE user_id = ? AND conversation_id = ? AND seq > ?   -- ? 是我的 read_seq
```

配合 `t_im_inbox` 上的 `(user_id, conversation_id, seq)` 索引，它是一次范围扫描，只扫本会话未读的那几行。

另外 `peer_read_seq` 存的必须是**我自己 seq 空间里的值**。对方上报的是他自己的位点，同一条消息在两个人收件箱里的 seq 完全不同，服务端要先找出对方读过的最后一条消息、再查它在我这边的位置，换算完才能存。直接把对方的数字抄过来，渲染出的已读回执是错的。

### 2.8 存储模型：单聊写扩散，群聊读扩散

| 场景 | 模型 | 理由 |
|------|------|------|
| 单聊 | 写扩散：消息体存一份，收件箱索引给双方各写一条 | 扇出只有 2，写扩散代价极小，换来读取极快 |
| 小群（< 500） | 写扩散 | 同上，可接受 |
| 大群 / 频道 | 读扩散：只写群消息表，成员读时按 `群seq` 拉 | 万人群写扩散是灾难，同 1.2 节的大 V 问题 |

短视频平台的私信以单聊为主，写扩散即可。

### 2.9 表结构

```sql
-- ---------------------------------------------------------------- 消息体
-- 按 conversation_id 分库分表, 同一会话的消息落在同一分片, 便于按会话拉历史
CREATE TABLE `t_im_message` (
  `msg_id`         bigint       NOT NULL              COMMENT '雪花 ID, 全局唯一',
  `conversation_id` varchar(64) NOT NULL              COMMENT '单聊: min(uid)_max(uid); 群聊: g_{groupId}',
  `sender_id`      bigint       NOT NULL,
  `client_msg_id`  varchar(64)  NOT NULL              COMMENT '客户端幂等键',
  `msg_type`       tinyint      NOT NULL DEFAULT 1    COMMENT '1-文本 2-图片 3-视频 4-卡片(视频分享)',
  `content`        text         NOT NULL,
  `status`         tinyint      NOT NULL DEFAULT 0    COMMENT '0-正常 1-已撤回 2-已删除',
  `created_at`     datetime(3)  NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
  PRIMARY KEY (`msg_id`),
  -- 幂等的核心: 同一发送者的同一 client_msg_id 只能落一条
  UNIQUE KEY `uk_client_msg` (`sender_id`, `client_msg_id`),
  KEY `idx_conv` (`conversation_id`, `msg_id`)
) ENGINE = InnoDB COMMENT = 'IM 消息表';

-- ---------------------------------------------------------------- 用户收件箱
-- 按 user_id 分库分表, sync(last_seq) 的查询落在单分片
CREATE TABLE `t_im_inbox` (
  `user_id`         bigint      NOT NULL,
  `seq`             bigint      NOT NULL              COMMENT '用户维度单调递增, 排序与增量同步游标',
  `msg_id`          bigint      NOT NULL,
  `conversation_id` varchar(64) NOT NULL,
  `delivered`       tinyint     NOT NULL DEFAULT 0    COMMENT '0-未送达 1-已送达(Delivery ACK)',
  `push_count`      int         NOT NULL DEFAULT 0    COMMENT '已推送次数, 用于限制重推',
  `last_push_at`    datetime(3)     NULL              COMMENT '最后一次推送时间, 重推 worker 据此判超时',
  `created_at`      datetime(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
  PRIMARY KEY (`user_id`, `seq`),
  UNIQUE KEY `uk_user_msg` (`user_id`, `msg_id`),
  -- 重推 worker 的扫描路径: 全局找「未送达且距上次推送已超时」的行
  KEY `idx_redeliver` (`delivered`, `last_push_at`),
  -- 翻会话历史, 以及现算未读数(见 2.7)的查询路径
  KEY `idx_user_conv` (`user_id`, `conversation_id`, `seq`)
) ENGINE = InnoDB COMMENT = 'IM 用户收件箱索引表';

-- ---------------------------------------------------------------- 会话
CREATE TABLE `t_im_conversation` (
  `user_id`         bigint      NOT NULL              COMMENT '会话归属人(每个会话双方各一行)',
  `conversation_id` varchar(64) NOT NULL,
  `peer_id`         bigint      NOT NULL,
  `last_msg_id`     bigint      NOT NULL DEFAULT 0,
  `last_seq`        bigint      NOT NULL DEFAULT 0    COMMENT '本会话在我收件箱中的最大 seq',
  `read_seq`        bigint      NOT NULL DEFAULT 0    COMMENT '我已读到的位点(未读数要数行数, 不能相减, 见 2.7)',
  `peer_read_seq`   bigint      NOT NULL DEFAULT 0    COMMENT '对方已读位点, 换算成我的 seq 空间后存入',
  `is_top`          tinyint     NOT NULL DEFAULT 0,
  `updated_at`      datetime    NOT NULL DEFAULT CURRENT_TIMESTAMP ON UPDATE CURRENT_TIMESTAMP,
  PRIMARY KEY (`user_id`, `conversation_id`),
  KEY `idx_list` (`user_id`, `is_top`, `updated_at`)
) ENGINE = InnoDB COMMENT = 'IM 会话表';

-- ---------------------------------------------------------------- 用户 seq 水位
-- seq 在发消息的事务内自增, 行锁持有到提交, 保证分配顺序等于提交顺序(见 2.3)。
-- 若改用 Redis 号段模式, 这张表就退化成「已分配出去的最大号段」的记录。
CREATE TABLE `t_im_user_seq` (
  `user_id`    bigint   NOT NULL,
  `seq`        bigint   NOT NULL DEFAULT 0 COMMENT '该用户收件箱已分配到的最大 seq',
  `updated_at` datetime NOT NULL DEFAULT CURRENT_TIMESTAMP ON UPDATE CURRENT_TIMESTAMP,
  PRIMARY KEY (`user_id`)
) ENGINE = InnoDB COMMENT = 'IM 用户 seq 水位';
```

### 2.10 私信的其他必备能力

| 能力 | 要点 |
|------|------|
| 反骚扰 | 陌生人私信频控（[redis/rate-limit.md](redis/rate-limit.md)）、非互关限制条数、内容风控 |
| 撤回 | 发一条 `type=recall` 的系统消息，带被撤回的 `msg_id`；原消息标 `status=1`，不物理删 |
| 漫游与清理 | 服务端保留 N 天，冷数据归档；换设备后 `sync` 拉回 |
| 敏感内容 | 落库前过风控，命中则拦截并给发送方明确失败原因，不要静默丢 |
| 大附件 | 图片/视频先直传对象存储，消息体只存 URL 和缩略图信息 |

---

## 3. 新用户注册，没有画像时怎么推荐

### 3.1 冷启动的三种，别混着谈

| 类型 | 问题 | 本节重点 |
|------|------|----------|
| **用户冷启动** | 新用户没行为，不知道他喜欢什么 | ✅ 本节主要讨论 |
| 物品冷启动 | 新视频没曝光，不知道该给谁 | 3.7 节简述（对创作者生态同样关键） |
| 系统冷启动 | 平台刚上线，用户和内容都没有 | 只能靠运营和人工编排，不展开 |

### 3.2 新用户不是「零信息」，只是「零行为」

冷启动的第一步是**把能拿到的弱信号全部榨干**：

| 信号 | 来源 | 能推断什么 | 拿到时机 |
|------|------|------------|----------|
| 地域 | 注册 IP、GPS 授权 | 方言内容、本地生活、地域偏好 | 打开 App 即刻 |
| 机型 / 系统 | 设备信息 | 消费能力、年龄段（老机型 vs 旗舰） | 即刻 |
| 注册渠道 | 应用商店、投放素材、邀请码 | **投放素材是什么内容，来的人多半就喜欢什么** | 即刻 |
| 时间 | 注册时刻 | 深夜注册 vs 早高峰注册，人群差异明显 | 即刻 |
| 手机号归属地 | 注册信息 | 家乡地域，和常驻地不同时更有意思 | 注册时 |
| 邀请人 | 邀请链路 | **协同信号最强的一条**：熟人品味高度相关 | 注册时 |
| 通讯录 / 社交授权 | 用户授权 | 直接拿到关系链，冷启动难度降一个量级 | 用户同意后 |
| 兴趣标签选择 | 新手引导页「选 3 个感兴趣的」 | 显式偏好 | 首次进入 |
| 首刷行为 | 完播、快划、点赞、关注、评论 | **真正有效的信号，前 10 刷就能大致定位** | 进入后 30 秒起 |

> **实践判断**：新手引导页的兴趣标签，转化率通常不高（很多人直接跳过），而且用户自报的兴趣和实际行为差异很大。
> 它的价值不在于「准」，而在于**给系统一个起点**，避免第一刷完全靠猜。真正快速收敛靠的是 3.4 的实时行为回流。

### 3.3 分阶段策略

| 阶段 | 用户状态 | 策略 | 内容池 |
|------|----------|------|--------|
| 第 0 刷 | 无任何行为 | **全局热门 + 地域热门 + 渠道相关**，强调「高质量、普适、低门槛」 | 精选池（人工 + 算法双重筛选） |
| 第 1~10 刷 | 有零星行为 | **高强度探索（EE）**：每刷覆盖 3~5 个不同品类，快速试探 | 精选池 + 分品类头部内容 |
| 第 10~100 刷 | 画像初步成型 | 探索比例逐步降到 20%~30%，开始用实时兴趣做召回 | 常规池 + 探索池 |
| 100 刷以后 | 进入常规推荐 | 标准召回-排序链路，探索比例 10% 左右长期保留 | 全量池 |

**首刷的内容质量决定次日留存**，这是冷启动最值钱的一环。首刷内容池的筛选标准通常比常规推荐严格得多：

- 完播率、点赞率显著高于大盘
- 时长偏短（15 秒内），降低跳出成本
- 无争议、无门槛（不需要前置知识、不依赖梗）
- 画质、音质达标
- 品类分散，覆盖主流兴趣面

### 3.4 快速收敛：让前 10 刷值钱

新用户的耐心只有几分钟，**特征回流必须是秒级的，不能等 T+1 离线计算**：

```mermaid
flowchart LR
    A["用户滑动/完播/点赞"] --> B["埋点上报"]
    B --> C["Kafka 行为流"]
    C --> D["Flink 实时计算<br/>秒级更新用户实时兴趣向量"]
    D --> E["实时特征存储 Redis"]
    E --> F["下一刷的召回与排序<br/>立刻用上"]
    C --> G["离线数仓<br/>T+1 全量画像"]
    G --> E
```

关键在于**负反馈比正反馈更有信息量**：

| 行为 | 信号强度 | 说明 |
|------|----------|------|
| 3 秒内快划 | 强负反馈 | 比「没点赞」有用得多，立刻降权该品类 |
| 完播 | 强正反馈 | 短视频最核心的正向指标 |
| 重复播放 | 极强正反馈 | |
| 点赞 | 中等正反馈 | 存在「礼貌性点赞」噪声 |
| 关注 | 强正反馈 | 但对作者的信号强于对内容的信号 |
| 评论 | 强，但可能是负向 | 需要结合情感分析，骂人也是评论 |
| 长按「不感兴趣」 | 极强负反馈 | 直接拉黑该标签/作者一段时间 |

### 3.5 探索与利用（EE）

冷启动本质上是个多臂老虎机问题：不试就不知道用户喜欢什么，但试错会牺牲当下体验。

| 策略 | 做法 | 特点 |
|------|------|------|
| ε-greedy | 以 ε 概率随机探索，其余走利用 | 最简单，工程上够用；ε 随用户成熟度衰减 |
| UCB | 给曝光少的品类加置信区间奖励 | 探索更有针对性，冷启动收敛更快 |
| Thompson Sampling | 按 Beta 分布采样决定推哪个品类 | 效果通常最好，实现也不复杂 |
| 强制多样性 | 每 N 条必须来自不同品类 | 兜底手段，防止过早收敛到单一品类 |

> **过早收敛是冷启动最大的陷阱**：新用户第一刷点赞了一条萌宠视频，系统立刻全推萌宠，用户第二天就不来了。
> 必须靠强制多样性 + 探索保底，撑过前 100 刷再逐步收窄。

### 3.6 召回侧：新用户能用哪些召回路

| 召回路 | 是否适用新用户 | 说明 |
|--------|----------------|------|
| 热门 / 精选池 | ✅ 主力 | 冷启动的基本盘 |
| 地域召回 | ✅ | 注册 IP 即可，零成本 |
| 渠道 / 投放素材相关 | ✅ | 转化效果好，常被忽略 |
| 社交关系召回 | ✅ 若有通讯录/邀请人 | **信号最强**，能直接跳过冷启动 |
| 标签召回 | ✅ 若选了兴趣标签 | 弱，但有胜于无 |
| 实时行为 i2i | ✅ 从第 1 刷起 | 看了 A 视频，召回和 A 相似的；收敛最快的一路 |
| 协同过滤 u2u2i | ❌ 前期不可用 | 需要足够行为才能找到相似用户 |
| 长期兴趣向量召回 | ❌ 前期不可用 | 依赖 T+1 画像 |
| 关注流 | ❌ 前期为空 | 与第 1 节联动：**引导新用户关注 3~5 个账号是冷启动的关键动作** |

**冷启动与第 1 节的联动**：新用户没有关注关系，关注 Tab 是空的。产品上应该在前几刷里穿插「关注引导」（推荐可能感兴趣的作者卡片），一旦用户关注了几个账号，关注流就活了，同时也给推荐系统提供了强信号。

### 3.7 顺带说：新视频的冷启动（流量池赛马）

作者侧的冷启动决定内容生态是否健康：

```text
新视频发布
  -> 第一级流量池: 500 次曝光（关注的粉丝 + 少量测试流量）
  -> 看完播率/点赞率/评论率/转发率是否达到同品类基准
     达标 -> 第二级: 5000 次曝光
     不达标 -> 停止分发，沉入长尾
  -> 第三级: 5 万 -> 第四级: 50 万 -> ... 逐级放大
```

要点：

- 每级的评估指标要**同品类横向对比**，不能拿知识类和搞笑类比完播率
- 曝光量太少时统计不置信，需要平滑（比如贝叶斯平滑）避免小样本误判
- 要有**新人保护流量**，否则新作者永远拿不到第一波曝光，生态会死
- 防刷：小号刷量、机器完播必须在这一层拦掉，否则流量池机制会被薅穿

### 3.8 效果怎么衡量

| 指标 | 含义 | 注意 |
|------|------|------|
| 次日留存 | 冷启动的**第一北极星指标** | 比人均时长更重要，冷启动做得再准，用户不回来也没用 |
| 首刷完播率 | 首屏内容质量 | 直接反映精选池的水平 |
| 收敛速度 | 多少刷后推荐 CTR 达到大盘水平 | 越快越好，一般目标是 50 刷以内 |
| 品类覆盖度 | 前 100 刷覆盖了多少个品类 | 太低说明探索不足，会形成茧房 |
| 基尼系数 | 曝光在内容/作者间的分布 | 太集中说明马太效应严重，生态不健康 |
| 负反馈率 | 快划率、不感兴趣点击率 | 上升说明推歪了 |

### 3.9 常见坑

| 坑 | 后果 | 解法 |
|----|------|------|
| 只推全局热门 | 所有新用户看到一样的内容，缺乏惊喜；且热门被反复曝光，加剧马太效应 | 热门池要按地域、时段、渠道做切分，并加随机性 |
| 过早收敛 | 一次误点击定终身，茧房形成 | 强制多样性 + 探索保底 |
| 兴趣标签当真理 | 用户随手勾的标签被当成强偏好 | 只作为初始先验，行为一来就该被覆盖 |
| 忽视负反馈 | 用户快划了 10 条舞蹈，系统还在推 | 负反馈要有**立即生效**的降权通道 |
| 冷启动和常规推荐用同一套阈值 | 新用户被当老用户排序，特征全是默认值，效果极差 | **冷启动要有独立的模型或独立的分支** |
| 新老用户混在一个 A/B 实验里 | 新用户占比小，效果被稀释看不出来 | 冷启动实验要单独分流、单独看指标 |

---

## 4. 三个问题共用的基建

| 基建 | 在三个场景中的角色 |
|------|--------------------|
| **可靠消息投递** | Feed 扩散任务、IM 投递任务、行为埋点上报，都靠 MQ + 本地消息表 + 重试 + DLQ（见 [distributed-consistency.md](distributed-consistency.md)） |
| **长连接网关** | Feed 推新内容红点、IM 推消息、推荐侧的实时干预，共用同一条通道；路由表、心跳、多端管理只做一套 |
| **全局 ID** | 视频 ID、消息 ID 都用雪花，天然有序，直接当排序 score 用 |
| **扩散写入模式** | 「推 vs 拉 vs 推拉结合」在 Feed 和 IM 群聊里是同一个问题、同一套解法 |
| **ZSET 收件箱** | Feed 收件箱、IM 收件箱索引，结构完全一致，包括长度裁剪和大 Key 治理 |
| **实时计算** | 行为流同时喂给推荐实时特征、内容风控、流量池赛马评估 |
| **可观测** | 扩散延迟、消息送达率、冷启动收敛速度，都要有独立看板和告警 |

---

## 5. 上线检查清单

**Feed 分发**

- [ ] 作者按粉丝量分层，阈值可热更新
- [ ] 粉丝按活跃度过滤，非活跃用户登录时回补
- [ ] 收件箱 ZSET 有长度上限，且有大 Key 监控
- [ ] 扩散任务表支持断点续传，worker 崩溃可恢复
- [ ] 扩散挂在**审核通过**事件上，不是发布事件
- [ ] 翻页用游标不用 offset
- [ ] 删除/下架/拉黑靠**读时过滤**，不回头改收件箱
- [ ] 大扇出任务有限速，不会打满 Redis 分片
- [ ] 关注瞬间有历史内容回补
- [ ] 长连接只推轻量信号，不推全文

**私信可靠性**

- [ ] `client_msg_id` 有唯一索引，重发幂等
- [ ] **持久化成功后才回 Server ACK**
- [ ] `seq` 按用户维度单调递增，Redis 挂了能从号段表恢复
- [ ] 客户端上线/网络恢复/进前台都会 `sync(last_seq)`
- [ ] 客户端有空洞检测，缺号自动补拉
- [ ] 消息一律按 `seq` 排序，不信客户端时间
- [ ] 客户端按 `msg_id` 去重
- [ ] 发送失败的消息留在本地并可手动重发，不静默丢弃
- [ ] 未读数由 `last_seq - read_seq` 计算，不用独立计数器
- [ ] 路由表有 TTL 和心跳，不假设「表里有就在线」
- [ ] 有陌生人私信频控和内容风控

**推荐冷启动**

- [ ] 有独立的冷启动分支/模型，不复用老用户的默认特征
- [ ] 首刷内容池有独立的高标准筛选规则
- [ ] 弱信号（地域、渠道、邀请人、通讯录）已全部接入
- [ ] 行为特征秒级回流，不依赖 T+1
- [ ] 负反馈（快划、不感兴趣）有立即生效的降权通道
- [ ] EE 策略上线，探索比例随成熟度衰减且有下限
- [ ] 有强制多样性兜底，防过早收敛
- [ ] 有关注引导，把新用户导进关注流
- [ ] 新视频流量池赛马有防刷
- [ ] 冷启动指标（次留、收敛速度、品类覆盖度）单独看板

---

## 6. 速查：症状 → 优先看

| 症状 | 优先看 |
|------|--------|
| 大 V 发视频后，部分粉丝几分钟才刷到 | 是否走了写扩散没分层、扩散任务是否积压、是否被限速拖慢 |
| 关注流刷出重复内容 | 翻页是否用了 offset、游标是否用毫秒时间戳导致同 score 抖动 |
| 关注流是空的 | 新关注是否有回补、收件箱 Key 是否被淘汰、活跃标记是否误判 |
| Redis 内存暴涨 | 收件箱 ZSET 是否忘了裁剪、是否给非活跃用户也扩散了 |
| 单个 Redis 分片 CPU 打满 | 大扇出扩散是否限速、大 V 粉丝列表是否成了热 Key |
| 用户反馈私信丢了 | Server ACK 是否在落库前返回、客户端是否有 sync 补偿、seq 是否有空洞 |
| 私信重复出现 | `client_msg_id` 唯一索引是否缺失、客户端是否按 `msg_id` 去重 |
| 私信顺序错乱 | 是否按到达顺序渲染、是否用了客户端本地时间排序 |
| 未读数对不上 | 是否用了独立计数器而非 `last_seq - read_seq` |
| 消息只在某一端能看到 | 各端 `last_seq` 是否独立维护、多端路由是否只推了一个设备 |
| 新用户次留低 | 首刷内容池质量、前 10 刷的品类覆盖度、是否过早收敛 |
| 新用户推荐一直不准 | 实时特征是否秒级回流、负反馈是否生效、是否误用了老用户模型 |
| 新作者拿不到曝光 | 新人保护流量是否存在、流量池首级曝光量是否太小导致统计不置信 |

---

## 参考资料

- [本项目-电商秒杀系统设计](flash-sale.md)（漏斗、削峰、幂等，与扩散限速同源）
- [本项目-分布式数据一致性](distributed-consistency.md)（本地消息表、最终一致）
- [本项目-分布式事务](mysql/distributed_transactions.md)
- [本项目-Redis ZSET 排行榜与延迟队列](redis/zset-rank-delay.md)
- [本项目-Redis Stream 消息队列](redis/stream-mq.md)
- [本项目-Redis 大 Key 治理](redis/bigkey.md)
- [本项目-Redis 热 Key](redis/hotkey.md)
- [本项目-Redis 过期与淘汰](redis/expire-eviction.md)
- [本项目-Redis 限流](redis/rate-limit.md)
- [本项目-Redis 集群与 slot](redis/cluster-slots.md)
- [本项目-Elasticsearch 深分页](Elasticsearch/deep-pagination.md)
- [本项目-线上故障排查思路](troubleshooting.md)
