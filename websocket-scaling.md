# WebSocket 长连接网关的扩缩容：连接怎么不断、消息怎么不丢、会话怎么不乱

一个高频面试题 / 高频线上事故：**用户用 WebSocket 连着，服务端要扩容或缩容，怎么保证用户连的还是「同一个节点」？**

先把这个问题问对，因为它的前提有一半是错的。

相关专题可交叉阅读：

| 方向 | 文档 |
|------|------|
| 私信可靠投递、`seq` 空洞检测 | [short-video-platform.md](short-video-platform.md)（§2，本文的消息兜底直接复用它） |
| 一致性哈希与 slot 路由 | [redis/cluster-slots.md](redis/cluster-slots.md)（槽迁移思路同源） |
| 限流 | [redis/rate-limit.md](redis/rate-limit.md)（重连风暴、建连限速） |
| 分布式一致性 | [distributed-consistency.md](distributed-consistency.md)（路由表与真实连接的最终一致） |
| 过期与淘汰 | [redis/expire-eviction.md](redis/expire-eviction.md)（路由表 TTL 与脏路由） |
| 热 Key | [redis/hotkey.md](redis/hotkey.md)（大直播间的房间 Key） |
| 故障排查 | [troubleshooting.md](troubleshooting.md) |

---

## 0. 先把问题问对

「保证扩缩容前后用户连的是同一个节点」这句话拆开看：

| 场景 | 能不能做到「同一个节点」 | 真相 |
|------|--------------------------|------|
| **扩容** | ✅ 能，而且是默认行为 | 已建立的 TCP 连接不会因为新节点加入而迁移。真正的问题恰恰相反：**新节点加进来没人连它，扩容等于没扩** |
| **缩容** | ❌ 物理上不可能 | 节点进程要退出，上面的连接必然全断。追求「同节点」是伪需求 |
| **滚动发布** | ❌ 同缩容 | 每个 Pod 都会被替换，全量连接都要迁移一遍 |

所以正确的目标不是「同一个节点」，而是这三条：

1. **扩容不打断任何已有连接**，同时让新节点真的分担到流量；
2. **缩容有序迁移**：连接分批断开、客户端可控重连、迁移窗口内的消息不丢；
3. **无论最终连到哪个节点，逻辑会话是连续的**——用户看不出后面换了机器。

> **一句话结论**：
> 不要试图把用户钉在某个物理节点上，而要让**网关无状态 + 会话状态外置 + 客户端可重连补偿**，使「换节点」这件事变得无所谓。
> 只有一类场景确实需要「同一个 key 必须落同一个节点」——房间聚合（直播间弹幕合并、游戏房间帧同步）。那用 [§4 的 slot 化](#4-真正需要同一个节点的场景slot-化)解决，而不是靠祈祷不缩容。

---

## 1. 为什么扩容不断连、缩容一定断连

关键在于「连哪个节点」这个决定是在**什么时候、由谁**做出的。

```text
客户端 --TCP 三次握手--> LB --> 选中节点 A --HTTP Upgrade--> WebSocket 建立
                              ↑
                        路由决策只在这一刻发生一次
                        之后连接就是一条固定的 socket，谁都改不了
```

WebSocket 建连之后就是一条长期存在的 TCP 连接，**路由决策不会重放**。所以：

- 加节点 → 已有连接毫发无损，只影响之后的新建连接；
- 减节点 → 该节点上的 socket 全部关闭，客户端必须重连。

这里有几个必须知道的层次差异：

| 接入层类型 | 摘除节点时已有连接 | 说明 |
|------------|--------------------|------|
| L4（LVS/NLB/kube-proxy iptables） | **不受影响** | 转发规则只作用于新连接，已有连接由 conntrack 维持。K8s 里把 Pod 从 Endpoints 摘掉，**已连的用户不会掉线**，这是优雅下线的基础 |
| L7（Nginx/ALB/Envoy） | 不受影响，但有额外坑 | 见下方 Nginx reload 与 idle timeout |
| Service Mesh sidecar | 取决于实现，通常同 L7 | 配置下发会重建 upstream 连接，需实测 |

**两个几乎人人踩过的接入层坑：**

| 坑 | 现象 | 解法 |
|----|------|------|
| **LB 空闲超时** | ALB/NLB/Nginx 默认 60s 无数据就断连，用户莫名掉线且没有任何服务端日志 | 心跳间隔必须**小于** LB idle timeout（如 LB 60s，心跳取 25~30s）；同时把 `proxy_read_timeout` / `proxy_send_timeout` 调到心跳的 2~3 倍以上 |
| **Nginx reload 堆积旧 worker** | 每次 reload 旧 worker 要等长连接结束才退出，`worker_shutdown_timeout` 默认不超时，频繁 reload 后 worker 进程越来越多、内存暴涨 | 显式设置 `worker_shutdown_timeout 30s;`，并**降低 reload 频率**（把 upstream 变更交给 dispatch 服务而不是改 Nginx 配置） |

```nginx
# 长连接网关前的 Nginx 关键配置
upstream ws_gw {
    least_conn;                      # 关键：按最少连接数分配，新节点才吃得到流量
    server 10.0.1.11:8080 max_fails=2 fail_timeout=10s;
    server 10.0.1.12:8080 max_fails=2 fail_timeout=10s;
    keepalive 64;
}

worker_shutdown_timeout 30s;         # 防止 reload 后旧 worker 常驻

server {
    location /ws {
        proxy_pass http://ws_gw;
        proxy_http_version 1.1;
        proxy_set_header Upgrade    $http_upgrade;
        proxy_set_header Connection "upgrade";
        proxy_read_timeout  120s;     # > 2 倍心跳间隔
        proxy_send_timeout  120s;
        proxy_buffering off;          # 下行消息要立刻吐给客户端
    }
}
```

---

## 2. 让「连哪个节点」这件事可控

### 2.1 四种粘性方案对比

| 方案 | 做法 | 扩缩容时的表现 | 评价 |
|------|------|----------------|------|
| L4 天然粘性 | 什么都不做，靠 TCP 连接本身 | 扩容无影响；缩容全断 | **绝大多数场景够用**，配合无状态网关即可 |
| `ip_hash` | Nginx 按客户端 IP 哈希 | 加减节点导致哈希重算，但只影响新连接；NAT 后大量用户共享出口 IP，**分布严重不均** | 不推荐，移动端 IP 频繁变化，粘性也是假的 |
| Cookie 亲和 | 握手是 HTTP 请求，可用 Cookie 做会话亲和 | 节点没了 Cookie 就失效，需要回落逻辑 | 只在「必须复用 HTTP 会话」时用 |
| **接入调度（dispatch）** | 客户端先调 HTTP 接口拿到具体网关地址，再直连 | 节点上下线由调度服务掌控，可加权、可灰度、可指定 | ✅ **推荐**，大厂 IM / 直播的标准做法 |

### 2.2 推荐做法：dispatch 派号

把「连哪个节点」从 LB 手里拿回到自己的服务里：

```mermaid
sequenceDiagram
    participant C as 客户端
    participant D as dispatch 接入调度
    participant R as Redis 节点注册表
    participant G as 网关节点

    C->>D: GET /ws/dispatch (token, 设备信息, 地域)
    D->>R: 读可用节点列表 + 各节点连接数/负载/权重
    R-->>D: [gw-01 60%, gw-02 20%, gw-03 5%(新扩容)]
    D->>D: 按加权最少连接选节点<br/>签发短时效 ticket(含 uid/节点/过期时间)
    D-->>C: {endpoint: "wss://gw-03.x.com/ws", ticket, expire_in: 60}
    C->>G: WebSocket 握手, 带 ticket
    G->>G: 本地校验 ticket 签名(不打鉴权服务, 防重连风暴打穿下游)
    G->>R: 注册路由 uid -> 本节点, 带 TTL
    G-->>C: 连接建立
```

这个模式的收益，正是解决扩缩容问题的关键：

| 收益 | 说明 |
|------|------|
| 扩容立刻生效 | 新节点权重可以调高，甚至短期只让它吃新连接，几分钟内追平 |
| 缩容可控 | 节点进入 draining 状态后，dispatch 立刻不再派它，且能**指定客户端重连到哪里** |
| 灰度友好 | 按 uid 尾号 / 白名单把小流量派到新版本网关 |
| 就近接入 | 按地域、运营商派最近的接入点 |
| 抗重连风暴 | dispatch 接口可限流、可在响应里下发 `reconnect_after`，把重连时间打散（见 [§7](#7-重连风暴的防治)） |
| 鉴权前置 | ticket 用对称签名，网关本地校验，**重连洪峰不会打穿鉴权/用户服务** |

> **实践提醒**：dispatch 是新的单点，必须能扛住「全站连接同时重连」的量，且要有**兜底域名**——dispatch 挂了客户端要能用上次成功的 endpoint 或固定 LB 域名直连，否则会出现「全站连不上」的一级故障。

### 2.3 节点注册表

```text
# 网关节点注册（每个节点定时上报，TTL 15s，掉线自动消失）
KEY   ws:node:{nodeId}          TYPE HASH   TTL 15s
      endpoint     = wss://gw-03.x.com/ws
      conn_count   = 82000
      mem_percent  = 43
      state        = ready | draining | full
      version      = v1.8.2
      zone         = sh-1a
      weight       = 100

KEY   ws:nodes                  TYPE SET    -- 节点 ID 集合，dispatch 遍历用
```

`state=draining` 是整套优雅下线的开关：节点一旦置为 draining，dispatch 就再也不会派新连接给它。

---

## 3. 状态放哪里：物理同节点 vs 逻辑同会话

### 3.1 网关必须无状态

判断标准很简单：**杀掉任意一个网关进程，有没有数据是不可重建的？** 有就是有状态，必须外置。

| 状态 | 放哪里 | 说明 |
|------|--------|------|
| socket 本身 | 只能在节点内存 | 这是唯一「必须在本地」的东西，也正因如此它不可迁移 |
| `uid -> nodeId` 路由 | Redis，带 TTL | 见 3.2 |
| 订阅关系 / 房间成员 | Redis Set | 重连后由客户端上报或服务端重建 |
| 会话上下文（业务） | Redis，key 为 `session_id` | 重连带上同一 `session_id` 即恢复，做到「逻辑同会话」 |
| 未确认的下行消息 | 持久化存储 + `seq` | **绝不能只存在节点内存**，见 [§8](#8-迁移窗口内的消息可靠性) |
| 限流计数、去重 | Redis | 本地计数在节点变化后直接失效 |

> **核心思想转变**：用户问的是「还连不连同一个节点」，业务真正需要的是「会话不中断」。
> 把 `session_id` 做成客户端持有、服务端可从 Redis 恢复，物理节点就变成了可替换的无差别算力。

### 3.2 路由表设计

```text
# 一个用户可能多端在线，必须是集合而不是单值
KEY   ws:route:{uid}            TYPE HASH   TTL 90s
      {connId} = {nodeId}|{deviceType}|{loginAt}

# 节点维度反向索引，节点宕机时批量清理用
KEY   ws:node:conns:{nodeId}    TYPE SET
      member = {uid}:{connId}
```

三条铁律：

| 铁律 | 原因 |
|------|------|
| **路由表必须有 TTL，靠心跳续期** | 节点被 `kill -9` 时没有机会清理，没有 TTL 就会留下永久脏路由，消息一直投给已死节点 |
| **不能相信「路由表里有就是在线」** | 路由表是最终一致的。投递失败（目标节点不存在 / 连接已关闭）必须走离线兜底，而不是当成已送达 |
| **节点启动时先清理自己的历史路由** | 同名节点重启（K8s 里 StatefulSet 或 IP 复用）会继承上一世的脏路由，用 `ws:node:conns:{nodeId}` 全量清一次 |

### 3.3 下行消息投递的三种模型

| 模型 | 做法 | 扩缩容时的表现 | 适用规模 |
|------|------|----------------|----------|
| **全网关广播** | 业务侧丢进 Redis Pub/Sub 或 MQ 广播 topic，每个网关自己判断「这个 uid 在我这儿吗」 | **对扩缩容完全免疫**，节点增减无需任何路由维护 | 网关数少（< 20）、下行 QPS 不高。节点数 × 消息量的放大是硬伤 |
| **路由表精确投递** | 查 `ws:route:{uid}` 得到 nodeId，直接 gRPC 打到该节点 | 需要维护路由表；迁移窗口内会有投递失败，靠兜底 | ✅ 主流选择 |
| **按 slot 投递** | uid 映射 slot，slot 映射节点，查 slot 表 | 扩缩容变成搬 slot，路由变更集中且可控 | 需要房间聚合、或路由表本身成为瓶颈时 |

实践上常见的是**混合**：单播走路由表，全站广播（公告、直播间弹幕）走广播通道，避免对同一节点重复 RPC。

---

## 4. 真正需要「同一个节点」的场景：slot 化

### 4.1 什么时候真的需要

只有**聚合**类需求：

- 直播间弹幕/礼物需要在节点内合并后批量下推（不合并的话 10 万人房间会把带宽打爆）；
- 游戏房间需要在同一进程内做帧同步；
- 房间级限流、房间级去重要在本地内存做。

这些场景的要求是「**同一个 roomId 的所有连接落在同一个节点**」，而不是「同一个用户永远在同一节点」。

### 4.2 为什么不能直接用一致性哈希

裸用 `node = hash(roomId) % N` 或一致性哈希环有两个问题：

| 问题 | 说明 |
|------|------|
| **节点数变化即路由漂移** | 扩容瞬间一部分 room 的归属变了，但连接还在老节点上。此时「算出来的节点」和「实际在的节点」不一致，消息投到了空节点上 |
| **迁移不可控** | 谁迁、什么时候迁、迁到哪，全由哈希函数决定，无法限速、无法灰度、无法回滚 |

一致性哈希只解决了「变更影响面小」，没解决「变更过程可控」。

### 4.3 虚拟槽方案（借 Redis Cluster 的思路）

在 room 和 node 之间插入一层固定数量的槽（如 16384 个），思路与 [redis/cluster-slots.md](redis/cluster-slots.md) 完全一致：

```text
slot   = crc32(roomId) % 16384        -- 固定不变，不受节点数影响
node   = 查槽表得到                    -- 可显式修改、可迁移

KEY   ws:slot:owner       TYPE HASH    {slot} -> {nodeId}       -- 权威槽表
KEY   ws:slot:migrating   TYPE HASH    {slot} -> {srcNode}>{dstNode}  -- 迁移中的槽
```

槽迁移流程（缩容时把待下线节点的槽搬走）：

```mermaid
flowchart TD
    A["决定下线 gw-05"] --> B["计算 gw-05 持有的槽<br/>分配给其余节点"]
    B --> C["标记 slot 为 migrating<br/>src=gw-05 dst=gw-02"]
    C --> D["投递方遇到 migrating 槽<br/>双投 src 和 dst(幂等去重)"]
    D --> E["gw-05 对该槽内连接<br/>下发 reconnect 指令<br/>指定 endpoint=gw-02"]
    E --> F["客户端重连到 gw-02<br/>房间状态从 Redis 重建"]
    F --> G{"src 上该槽连接数 = 0<br/>或超时?"}
    G -->|否| E
    G -->|是| H["槽表改为 dst<br/>清除 migrating 标记"]
    H --> I{"还有槽?"}
    I -->|是, 限速逐批| C
    I -->|否| J["gw-05 可以退出"]
```

要点：

- **双投窗口**是迁移期不丢消息的关键，代价是短暂重复，靠客户端按 `msg_id` 去重（同 [short-video-platform.md §2.6](short-video-platform.md)）；
- 迁移必须**限速逐槽**，一次搬 16384 个槽等于全站重连；
- 槽表变更要有版本号，客户端/投递方缓存槽表时带版本，版本落后就重拉。

---

## 5. 扩容：新节点加进来了，但没人连它

这是长连接扩容最反直觉、也最常被忽略的问题。

### 5.1 为什么扩容常常「无效」

短连接服务扩容立刻见效，因为每个请求都会重新路由。长连接不会：

```text
扩容前：gw-01 = 8万连接, gw-02 = 8万连接   （两台都在 80% 内存水位）
扩容后：gw-01 = 8万, gw-02 = 8万, gw-03 = 0
        新节点只能吃「新建连接」，而稳态下每分钟新建连接可能只占总量的 1%
        → 老节点该 OOM 还是 OOM，扩容毫无意义
```

**结论：长连接扩容必须搭配「主动再平衡」，否则只是多花钱。**

### 5.2 三个手段，按激烈程度递增

| 手段 | 做法 | 见效速度 | 风险 |
|------|------|----------|------|
| 新连接倾斜 | dispatch 给新节点更高权重（或 Nginx `least_conn`），新建连接优先给它 | 慢，取决于连接自然更替率 | 无 |
| 借自然更替 | 移动端切网、切前后台本身就会重连，倾斜之下会自动向新节点汇聚 | 中等，几十分钟到几小时 | 无 |
| **主动踢连接（rebalance）** | 让高水位节点主动断开一部分连接，引导重连到新节点 | 快，分钟级 | 有，必须限速 |

主动再平衡的实现要点：

```text
目标连接数 = 总连接数 / 就绪节点数
超载判定   = 当前连接数 > 目标 × 1.15        （留缓冲，避免反复抖动）
本轮踢量   = min(超出量, 每秒上限 N)          （N 取全站连接数的 0.1%~0.5%/s）
优先踢     = 后台/无活跃会话的连接 > 弱网连接 > 活跃会话（活跃会话最后考虑）
踢的方式   = 先发应用层 reconnect 指令（带 endpoint 和错峰延迟），再 close(1001)
收敛条件   = 所有节点落在 [目标×0.85, 目标×1.15] 区间内
```

> ⚠️ **强烈建议**：rebalance 一定要有**全局开关和速率上限**，并且和缩容 drain 共用同一个「重连预算」。
> 见过的真实事故：扩容触发 rebalance，rebalance 造成重连洪峰，重连洪峰把 dispatch 和鉴权打挂，连接建不上导致水位继续升高，HPA 继续扩容 → 正反馈雪崩。

### 5.3 扩容触发指标：别用 CPU

长连接网关的瓶颈几乎从来不是 CPU：

| 指标 | 是否适合触发扩容 | 说明 |
|------|------------------|------|
| CPU 使用率 | ❌ | 空闲长连接几乎不耗 CPU，等 CPU 高时内存早就爆了。**用 CPU 做 HPA 等于永不扩容** |
| **单节点连接数** | ✅ 首选 | 最直接，配合压测得出的单机上限（如 10 万/节点，阈值设 70%） |
| 内存使用率 | ✅ | 每连接读写 buffer 是主要开销，百万连接场景要把 buffer 从默认 4KB 降到 1KB 甚至按需分配 |
| goroutine 数 | ✅ 辅助 | Go 实现里每连接常见 1~2 个 goroutine，可作为连接数的交叉验证 |
| 下行消息 QPS / 出口带宽 | ✅ | 弹幕、群消息场景下，带宽先到顶而不是连接数 |
| 文件描述符使用率 | ✅ 辅助 | `ulimit -n` 和 `fs.file-max` 必须先调，否则连接数上不去 |

还有两个容量硬约束，压测时才会暴露：

- **端口耗尽**：单个 LB IP → 单个后端 `IP:port` 只有约 6 万个源端口。百万连接需要多 LB IP、多后端监听端口，或直接客户端直连（dispatch 模式天然规避）。
- **conntrack 表**：L4 转发路径上 `nf_conntrack_max` 打满会静默丢新连接，日志里什么都看不到。

---

## 6. 缩容：优雅下线全流程

### 6.1 完整时序

```mermaid
sequenceDiagram
    participant K as 编排系统(K8s)
    participant N as 待下线节点 gw-05
    participant R as Redis 注册/路由表
    participant D as dispatch
    participant C as 客户端

    K->>N: SIGTERM / preStop 触发
    N->>R: state = draining
    Note over D: dispatch 立刻不再派 gw-05
    N->>N: 停止接受新的 Upgrade 请求<br/>readiness 返回失败
    K->>K: 从 Endpoints/LB 摘除<br/>(已有连接不受影响)
    N->>N: 等待 5~10s 让摘流生效

    loop 分批 drain, 每批限速
        N->>C: 下发应用层 {cmd:"reconnect",<br/>after_ms: rand(0,30000), endpoint: "gw-02"}
        N->>N: 等待客户端自行断开
        N->>C: 超时未断则 close(1001 Going Away)
        C->>D: (延迟 after_ms 后) 重新 dispatch
        D-->>C: 新 endpoint
        C->>R: 新节点注册路由, 覆盖旧记录
    end

    N->>R: 清理 ws:node:conns:{gw-05} 残留路由
    N->>R: 删除 ws:node:{gw-05}
    N->>N: 关闭监听, 等待在途消息处理完
    N->>K: 进程退出
```

### 6.2 每一步的坑

| 步骤 | 坑 | 正确做法 |
|------|----|----------|
| 置 draining | 只改了自己的内存状态，dispatch 不知道 | 状态必须写到共享注册表，且 dispatch 有实时性保证（TTL 短 / 订阅变更） |
| 摘流 | 立刻开始踢连接，此时 LB 还在往这台发新连接，踢一个来一个 | **摘流后必须 sleep 一段（5~10s）**，等 LB / kube-proxy 规则真正生效 |
| 通知客户端 | 直接 `close`，客户端按默认策略立刻重连，全部同时涌向剩余节点 | 先发**应用层** reconnect 消息，携带**随机化的延迟**和目标 endpoint |
| 通知客户端 | 只用 close frame 的 reason 字段传信息 | close reason 上限 123 字节，且很多客户端库根本不透出。**必须走应用层消息** |
| 分批 | 一次性全踢 | 按速率分批，速率 = 剩余节点能承受的建连 QPS。10 万连接、限速 2000/s → 50 秒完成 |
| 等待 | 无限等待「优雅」 | 要有硬超时（如 120s），超时后强制关闭，否则遇到永不响应的僵尸连接会卡住发布流程 |
| 清理 | 依赖 TTL 自然过期 | 主动清理，否则 90s 内的消息都会投给一个已死的节点 |
| 退出 | 收到 SIGTERM 立刻 `os.Exit` | 在途的下行消息要处理完（或重新入队），未 ACK 的消息要标记为未送达 |

### 6.3 K8s 落地

```yaml
apiVersion: apps/v1
kind: Deployment
metadata:
  name: ws-gateway
spec:
  replicas: 6
  strategy:
    rollingUpdate:
      maxSurge: 2          # 先起新的，保证总容量不下降
      maxUnavailable: 0    # 长连接场景绝不允许先减再加
  template:
    spec:
      # 关键：长连接 drain 需要几分钟，默认 30s 远远不够
      terminationGracePeriodSeconds: 300
      containers:
        - name: gateway
          lifecycle:
            preStop:
              exec:
                # 1) 置 draining 并等待摘流生效  2) 分批引导重连  3) 清理路由
                command: ["/bin/sh", "-c", "/app/drain.sh --wait-lb=10s --rate=2000 --timeout=240s"]
          readinessProbe:            # 只控制「是否接受新连接」
            httpGet: { path: /readyz, port: 8080 }
            periodSeconds: 3
            failureThreshold: 2
          livenessProbe:             # 阈值必须宽松，误杀 = 10 万人瞬间掉线
            httpGet: { path: /healthz, port: 8080 }
            periodSeconds: 10
            failureThreshold: 6
---
apiVersion: policy/v1
kind: PodDisruptionBudget           # 防止节点维护时批量驱逐
metadata:
  name: ws-gateway-pdb
spec:
  maxUnavailable: 1
  selector:
    matchLabels: { app: ws-gateway }
---
apiVersion: autoscaling/v2
kind: HorizontalPodAutoscaler
metadata:
  name: ws-gateway-hpa
spec:
  scaleTargetRef: { apiVersion: apps/v1, kind: Deployment, name: ws-gateway }
  minReplicas: 6
  maxReplicas: 40
  metrics:
    - type: Pods                     # 用连接数，不用 CPU
      pods:
        metric: { name: ws_active_connections }
        target: { type: AverageValue, averageValue: "70000" }
  behavior:
    scaleUp:
      stabilizationWindowSeconds: 60
      policies: [{ type: Percent, value: 50, periodSeconds: 60 }]
    scaleDown:
      stabilizationWindowSeconds: 900   # 缩容要极其保守，每次缩容都是一批用户重连
      policies: [{ type: Pods, value: 1, periodSeconds: 300 }]  # 一次只缩 1 个
```

几个 K8s 特有的注意点：

| 点 | 说明 |
|----|------|
| `preStop` 与 Endpoints 摘除是**并发**的 | 二者没有先后保证，所以 `drain.sh` 开头必须先 sleep 等摘流生效 |
| `terminationGracePeriodSeconds` 是**总预算** | 它包含 preStop 的执行时间。preStop 超时会被 SIGKILL 打断，所以 drain 超时要设得比它小 |
| kube-proxy iptables 只影响新连接 | 这正是「摘流不掉线」的原理，也是优雅下线能成立的前提 |
| `maxUnavailable: 0` 必须 | 否则发布时先杀 Pod，容量瞬时下降，重连打到更少的节点上 |
| `externalTrafficPolicy: Local` 要谨慎 | 能保留真实客户端 IP，但节点上无 Pod 时流量直接黑洞 |
| 缩容比扩容危险得多 | 扩容最坏是浪费钱，缩容会造成真实用户掉线。`scaleDown` 窗口开大、步长设小 |

### 6.4 Go 侧的 drain 实现

```go
// Drain 优雅下线：分批引导连接迁移，保证重连速率可控。
//
// 流程：
//  1. 标记节点为 draining，dispatch 停止派发新连接
//  2. readiness 置为失败，等待 LB/Endpoints 摘流生效
//  3. 按令牌桶限速，分批向客户端下发 reconnect 指令
//  4. 超时仍未断开的连接强制 close(1001)
//  5. 清理路由表并注销节点
func (g *Gateway) Drain(ctx context.Context, ratePerSec int, waitLB, timeout time.Duration) error {
	// 步骤 1：置 draining，dispatch 立刻停止派新连接
	if err := g.registry.SetState(ctx, g.nodeID, StateDraining); err != nil {
		return fmt.Errorf("set draining: %w", err)
	}
	// 步骤 2：readiness 失败 + 等待摘流生效，避免踢一个来一个
	g.ready.Store(false)
	select {
	case <-time.After(waitLB):
	case <-ctx.Done():
		return ctx.Err()
	}

	// 步骤 3：令牌桶限速，逐批引导重连
	deadline := time.Now().Add(timeout)
	limiter := rate.NewLimiter(rate.Limit(ratePerSec), ratePerSec) // golang.org/x/time/rate
	for _, c := range g.conns.Snapshot() {
		if time.Now().After(deadline) {
			break
		}
		if err := limiter.Wait(ctx); err != nil {
			break
		}
		// 错峰延迟由服务端下发，客户端不得自行立即重连
		_ = c.Send(&Msg{
			Cmd:      "reconnect",
			AfterMs:  rand.Intn(30_000),
			Endpoint: g.registry.PickPeer(ctx), // 可为空，空则让客户端走 dispatch
		})
	}

	// 步骤 4：给客户端自行断开的时间，超时后强制关闭
	g.conns.WaitEmpty(ctx, time.Until(deadline))
	g.conns.CloseAll(websocket.CloseGoingAway, "server draining")

	// 步骤 5：主动清理路由，不能等 TTL 自然过期
	if err := g.registry.PurgeRoutes(ctx, g.nodeID); err != nil {
		return fmt.Errorf("purge routes: %w", err)
	}
	return g.registry.Deregister(ctx, g.nodeID)
}
```

---

## 7. 重连风暴的防治

缩容、发布、机房故障的共同后果都是**大量连接同时重连**。这是长连接系统最典型的自伤方式。

| 风险 | 机制 | 对策 |
|------|------|------|
| 惊群同时重连 | 客户端库默认「断开即重连」，N 万人同一毫秒发起 | 服务端**下发**随机延迟 `after_ms`，不信任客户端自己的退避 |
| 退避不带抖动 | 指数退避但所有客户端节奏一致，第 1s、2s、4s 出现整齐尖峰 | `sleep = min(base * 2^n, cap) * (0.5 + rand*0.5)`，必须加 jitter |
| 鉴权服务被打穿 | 每次重连都调用户/鉴权服务，重连量 = 平时的几百倍 | ticket 本地校验（对称签名 + 短过期），网关不打下游 |
| 首帧数据风暴 | 重连后每个客户端都拉一次离线消息/会话列表 | 拉取接口限流 + 分片降级；`sync` 只拉增量（`seq` 游标），不拉全量 |
| 剩余节点被压垮 | 缩容 1 台，它的连接全压到剩下的节点 | 缩容前先确认剩余节点有余量；缩容步长设为 1；建连侧限流 |
| 重连打回同一个将死节点 | dispatch 缓存了 draining 节点的旧列表 | 注册表 TTL 短（15s）+ 变更主动推送；客户端 endpoint 缓存也要有过期 |

客户端重连策略的推荐形态：

```text
断开原因分类处理：
  服务端 reconnect 指令      -> 按下发的 after_ms 延迟，直连指定 endpoint（最优路径）
  close(1001 Going Away)     -> 随机 0~10s 后走 dispatch
  网络错误 / 心跳超时         -> 指数退避 1s,2s,4s,8s...上限 60s，全部带 ±50% jitter
  鉴权失败(4001 等业务码)     -> 不重连，走登录流程（避免死循环打鉴权）

重连成功后必须做：
  用同一个 session_id 恢复上下文
  用本地 last_seq 发起 sync，补齐断连期间的消息
  重新上报订阅关系 / 重新进房
```

---

## 8. 迁移窗口内的消息可靠性

从「节点开始 drain」到「客户端在新节点注册完成」，中间有几秒到几十秒的空窗。这期间发给该用户的消息会遇到：路由表还指向旧节点、旧连接已关闭、新连接还没建立。

**不要试图在网关层解决这个问题，它已经在 IM 可靠投递里被解决过了**（详见 [short-video-platform.md §2](short-video-platform.md)）：

| 环节 | 做法 |
|------|------|
| 投递前 | 消息**先持久化并分配 `seq`**，再尝试推送。推送只是加速手段 |
| 投递失败 | 无论是路由查不到、节点不存在、还是连接已关闭，统一按「未送达」处理，落离线队列 |
| 重复投递 | 迁移期双投是可接受的，客户端按 `msg_id` 去重 |
| 客户端补偿 | 重连后立刻 `sync(last_seq)` 拉增量——**这才是不丢消息的根本保障** |
| 空洞检测 | 收到的 `seq` 不连续就主动补拉，让「推送丢失」成为可自愈问题 |

> **判断一个长连接系统是否敢缩容的唯一标准**：把任意节点 `kill -9`，用户重连后消息是否完整。
> 如果答案依赖「优雅下线是否执行成功」，那这个系统本质上是脆的——优雅下线只是优化体验，不是正确性保障。

---

## 9. 可观测与演练

| 指标 | 为什么要看 | 告警建议 |
|------|------------|----------|
| 各节点连接数分布（min/max/P95） | 判断扩容是否真的生效、是否需要 rebalance | max/min > 2 持续 10 分钟 |
| 连接建立速率 / 失败率 | 重连风暴的第一现场 | 失败率 > 1% |
| 断连原因分布 | 区分「客户端主动」「心跳超时」「服务端 drain」「LB idle timeout」 | idle timeout 占比突增说明心跳配置错了 |
| drain 耗时与残留连接数 | 发布流程是否卡住、超时强杀了多少人 | 强杀连接数 > 阈值 |
| 重连成功率与首次重连耗时 | 用户实际感知 | P99 > 30s |
| 路由表脏数据率 | 采样对比路由表与真实连接 | > 0.1% |
| 消息投递失败率（按原因） | 迁移窗口的影响面 | 突增即告警 |
| `sync` 补拉量 | 间接反映推送丢失量 | 与推送量的比值异常升高 |

必须做的演练（不演练就等于没做）：

- 随机 `kill -9` 一个网关节点，观察重连曲线、脏路由清理、消息是否完整；
- 执行一次完整滚动发布，统计强杀连接数与重连 P99；
- 缩容一半节点，验证剩余节点余量与 dispatch 限流是否生效；
- 断开 Redis（注册表 + 路由表）30 秒，验证网关降级行为——**注册表挂了不能导致已有连接被断开**。

---

## 10. 上线检查清单

**接入与路由**

- [ ] 心跳间隔小于 LB idle timeout，且 `proxy_read_timeout` 已调大
- [ ] Nginx 设置了 `worker_shutdown_timeout`，reload 不会堆积旧 worker
- [ ] upstream 用 `least_conn` 或 dispatch 加权，新节点能吃到新连接
- [ ] dispatch 有兜底方案（固定域名 / 上次成功 endpoint），不会全站连不上
- [ ] 握手鉴权用可本地校验的 ticket，重连洪峰不打穿下游
- [ ] 节点注册表有短 TTL，`draining` 状态能实时生效

**状态与投递**

- [ ] 网关无状态：`kill -9` 任意节点无不可重建的数据
- [ ] 路由表有 TTL 且靠心跳续期
- [ ] 节点启动时清理自己的历史脏路由
- [ ] 投递失败一律按「未送达」处理，走离线兜底
- [ ] 消息先持久化分配 `seq` 再推送，客户端有 `sync` 补偿与空洞检测
- [ ] 客户端按 `msg_id` 去重（迁移期双投是常态）
- [ ] 会话上下文由 `session_id` + Redis 恢复，换节点对业务透明

**扩容**

- [ ] HPA 用连接数/内存触发，**不用 CPU**
- [ ] 有主动 rebalance 能力，且有全局开关与速率上限
- [ ] rebalance 与 drain 共用重连预算，不会叠加成雪崩
- [ ] 已压测出单节点连接上限，`ulimit`、`conntrack`、端口范围均已调优

**缩容与发布**

- [ ] `terminationGracePeriodSeconds` 按 drain 实测耗时设置（远大于默认 30s）
- [ ] `maxUnavailable: 0`、`maxSurge > 0`，先加后减
- [ ] preStop 先等摘流生效再开始踢连接
- [ ] 通过**应用层消息**下发 reconnect（含随机延迟 + 目标 endpoint），不依赖 close reason
- [ ] drain 分批限速，且有硬超时
- [ ] 退出前主动清理路由并注销节点
- [ ] 配置了 PDB，节点维护不会批量驱逐
- [ ] HPA `scaleDown` 窗口足够长、步长足够小
- [ ] livenessProbe 阈值宽松，不会误杀导致万人掉线

**房间聚合场景（如需）**

- [ ] room 走固定数量的虚拟槽，不裸用一致性哈希
- [ ] 槽表有版本号，投递方缓存可失效
- [ ] 槽迁移支持双投窗口、限速、可回滚

---

## 11. 速查：症状 → 优先看

| 症状 | 优先看 |
|------|--------|
| 用户每隔 60s 左右规律性掉线，服务端无异常日志 | LB idle timeout 与心跳间隔的关系 |
| 扩容后新节点连接数一直是 0 | upstream 是否 `least_conn`、dispatch 权重、是否缺少主动 rebalance |
| 扩容后老节点仍然 OOM | 长连接不会自动迁移，必须主动 rebalance |
| HPA 从来不扩容 | 是否用了 CPU 指标（长连接场景 CPU 恒定很低） |
| 发布时大量用户掉线且久久连不上 | `maxUnavailable` 是否为 0、drain 是否限速、dispatch/鉴权是否被打挂 |
| 缩容后消息投递失败率飙升 | 路由表是否主动清理、投递失败是否走了离线兜底 |
| 消息投给了已经不存在的节点 | 路由表缺 TTL、节点被 `kill -9` 后无人清理 |
| 同名节点重启后收到不属于它的消息 | 启动时未清理历史路由 |
| 重连时鉴权服务被打挂 | 握手是否每次都调下游、ticket 是否本地校验 |
| 重连曲线出现整齐的尖峰 | 退避是否加了 jitter、服务端是否下发了随机 `after_ms` |
| Nginx 内存持续上涨、worker 进程越来越多 | 频繁 reload + 未设 `worker_shutdown_timeout` |
| 连接数上不去，新连接静默失败 | `ulimit -n`、`nf_conntrack_max`、源端口耗尽 |
| 用户重连后消息缺失 | 是否只依赖推送、客户端是否做了 `sync` 与空洞检测 |
| 直播间弹幕在扩容后部分用户收不到 | room 是否漂移到了新节点、槽表版本是否过期 |
| drain 流程长期卡住不退出 | 是否缺硬超时、是否有不响应的僵尸连接 |

---

## 参考资料

- [本项目-短视频平台三题](short-video-platform.md)（§2 私信可靠投递、`seq` 与空洞检测，本文的消息兜底基础）
- [本项目-Redis 集群与 slot](redis/cluster-slots.md)（虚拟槽与槽迁移）
- [本项目-Redis 限流](redis/rate-limit.md)（建连限速、重连预算）
- [本项目-分布式数据一致性](distributed-consistency.md)（路由表与真实连接的最终一致）
- [本项目-Redis 过期与淘汰](redis/expire-eviction.md)（路由表 TTL）
- [本项目-电商秒杀系统设计](flash-sale.md)（洪峰削峰，与重连风暴同源）
- [本项目-线上故障排查思路](troubleshooting.md)
