# im-demo：私信不丢消息的最小可运行实现

配套文档：[短视频平台三题](../../short-video-platform.md) 第 2 节。

这个 demo 只解决一件事：**用户发的私信，怎么保证一条都不丢**。

核心取舍一句话说完：

> **推送只是加速手段，真正保证不丢的是客户端的补偿拉取。**
> 长连接必然会断，推送必然会丢。只要客户端每次上线、每次网络恢复、每次进前台
> 都拿本地最大 `seq` 去拉一次增量，消息就丢不了。

所以这套代码里，所有失败路径的处理方式都一样：**记下来，然后放弃，交给 sync**。

---

## 1. 它演示了什么

「不丢」是三段链路，每段各有独立的失败方式，也各有一个 ACK 兜底：

| 链路 | 会怎么失败 | 兜底 | 代码位置 |
|------|-----------|------|----------|
| ① 发送方 → 服务端 | 网络抖动、客户端被杀 | 带同一 `clientMsgId` 重发 | [`runSender`](cmd/client/main.go) |
| ② 服务端 → 存储 | 只写了一半、主从切换 | 一个事务写完全部四张表 | [`Store.Save`](internal/store/send.go) |
| ③ 服务端 → 接收方 | 离线、连接假死、渲染前崩溃 | Delivery ACK + 重推 + sync | [`Redeliver.RunOnce`](internal/im/redeliver.go) |

| 能力 | 代码位置 | 说明 |
|------|----------|------|
| Server ACK | [`Service.Send`](internal/im/service.go) | **持久化成功后**才回，先回 ACK 再落库是最经典的丢消息写法 |
| 发送幂等 | [`Store.Save`](internal/store/send.go) | `(sender_id, client_msg_id)` 唯一键，冲突时原样返回首次的 `msgId` 与 `seq` |
| 事务内分配 seq | [`Store.nextSeq`](internal/store/send.go) | 行锁持有到提交，保证分配顺序等于提交顺序 |
| 单聊写扩散 | [`Store.Save`](internal/store/send.go) | 消息体一份，收发双方各一条收件箱索引，扇出只有 2 |
| 长连接推送 | [`Gateway.Push`](internal/gateway/gateway.go) | SSE，纯标准库，`curl -N` 就能看 |
| 路由表带 TTL | [`RouteTable`](internal/store/route.go) | ZSET 存每台设备的过期时间，没有心跳就自动掉线 |
| Delivery ACK | [`Service.AckDelivery`](internal/im/service.go) | 客户端写完本地库才回，天然幂等 |
| 超时重推 | [`Redeliver.RunOnce`](internal/im/redeliver.go) | 有限次重推，次数用尽也**绝不删除**消息 |
| 增量同步 | [`Service.Sync`](internal/im/service.go) | 不丢消息的最终保障 |
| 空洞检测 | [`receiver.onMessage`](cmd/client/main.go) | `seq` 不连续就立刻 sync，让丢包变成可自愈 |
| 客户端去重 | [`receiver.store`](cmd/client/main.go) | 按 `msgId` 去重，推送和 sync 必然重叠 |
| 已读位点与回执 | [`Store.UpdateReadSeq`](internal/store/conversation.go) | 含两个 `seq` 空间之间的换算 |
| 撤回 | [`Service.Recall`](internal/im/service.go) | 只改状态不删除，另发一条带新 `seq` 的撤回通知 |

发送一条私信的完整调用链：
[`Handler.send`](internal/api/handler.go) → [`Service.Send`](internal/im/service.go) → [`Store.Save`](internal/store/send.go)（事务：消息体 + 双方 seq + 双方收件箱 + 双方会话）→ 提交后才返回 Server ACK → [`Service.deliver`](internal/im/service.go) → [`Gateway.Push`](internal/gateway/gateway.go)。

接收方补齐消息的调用链：
[`Handler.sync`](internal/api/handler.go) → [`Service.Sync`](internal/im/service.go) → [`Store.Sync`](internal/store/inbox.go)，客户端处理完再走 [`Handler.ackDelivery`](internal/api/handler.go) → [`Service.AckDelivery`](internal/im/service.go) → [`Store.MarkDelivered`](internal/store/inbox.go)。

重推的调用链：
[`Redeliver.RunOnce`](internal/im/redeliver.go) → [`Store.ListPendingPush`](internal/store/inbox.go) → [`Gateway.Push`](internal/gateway/gateway.go) → [`Store.MarkPushed`](internal/store/inbox.go)。

---

## 2. 快速开始

### 2.1 起依赖

```bash
docker compose up -d
```

MySQL 映射到 `3312`，Redis 映射到 `6383`，避开了 `seckill-demo`（3310/6381）和 `feed-demo`（3311/6382），三套 demo 可以同时跑。

### 2.2 起服务

```bash
go run ./cmd/server -config ./config.yaml
```

不需要造数：私信没有关系链要预热，直接发就行。

### 2.3 起一个接收端

```bash
go run ./cmd/client -user 2 -device phone
```

它是一个完整的模拟客户端，实现了客户端侧必做的四件事：收到先写本地库再回 ACK、按 `seq` 做空洞检测、按 `msgId` 去重、定时主动 sync。

---

## 3. 验证：六个对照实验

### 实验一：三个 ACK 走一遍

保持接收端开着，另开一个终端发消息：

```bash
curl -s -X POST localhost:8082/messages \
  -d '{"senderId":1,"receiverId":2,"clientMsgId":"c-1","content":"在吗"}'
```

响应就是 **Server ACK**，它出现的前提是消息已经落库：

```json
{"msgId":..., "senderSeq":1, "receiverSeq":1, "duplicated":false,
 "push":{"online":1,"local":1,"remote":0,"dropped":0}}
```

接收端那边会立刻打印 `[收到-推送] seq=1 from=1: 在吗`，紧接着回 **Delivery ACK**。再上报已读位点，就是第三个 ACK：

```bash
curl -s -X POST localhost:8082/ack/read -d '{"userId":2,"conversationId":"1_2","readSeq":1}'
```

注意 `senderSeq` 和 `receiverSeq` 是**两个人各自收件箱里的位置**，不是消息的全局编号。多聊几轮就会发现它们越差越远。

### 实验二：超时重发不会刷屏

客户端超时重发时必须带同一个 `clientMsgId`：

```bash
go run ./cmd/client -user 1 -send-to 2 -text "在吗" -retry 3
```

输出：

```text
第 1 次: msgId=xxx senderSeq=2 duplicated=false 推送到 1/1 个在线连接
第 2 次: msgId=xxx senderSeq=2 duplicated=true  推送到 0/0 个在线连接
第 3 次: msgId=xxx senderSeq=2 duplicated=true  推送到 0/0 个在线连接
```

三次的 `msgId` 完全一样，接收端只收到一条。把 `clientMsgId` 换成每次都新生成，对方就会收到三条——这就是为什么重发**绝对不能**换幂等键。

### 实验三：只靠推送到底会不会丢

关掉重推，并让客户端从不回 Delivery ACK：

```bash
# 终端 1: 关掉重推
IM_REDELIVER_ENABLED=false go run ./cmd/server -config ./config.yaml

# 终端 2: 丢掉 80% 的推送, 且从不回 ACK, 定时同步也关到很久之后
go run ./cmd/client -user 2 -device phone -drop-push 0.8 -no-ack -sync-interval 1h
```

连发五条，接收端只会零星收到一两条，剩下的都打印 `[丢弃推送]`。此时消息**并没有丢**，它们都在库里：

```bash
curl -s "localhost:8082/sync?userId=2&lastSeq=0"
```

五条一条不少。这就是全文的结论：可靠性不能押在推送上，但只要 sync 在，押错了也没事。

### 实验四：空洞检测让丢包自愈

把定时同步关掉，只留空洞检测：

```bash
go run ./cmd/client -user 2 -device phone -drop-push 0.5 -sync-interval 1h
```

连发几条，会看到这样的输出：

```text
[丢弃推送] seq=7 (模拟弱网, 等 sync 补齐)
[空洞] 本地 lastSeq=6 却收到 seq=8, 中间漏了 1 条
[sync-空洞补齐] 从 6 补回 2 条
[收到-sync] seq=7 from=1: ...
[收到-sync] seq=8 from=1: ...
```

客户端靠 `本地 lastSeq + 1 != 收到的 seq` 就发现了问题。没有这个机制，丢一条就得等到下次定时同步——在用户看来就是消息延迟了几分钟。

### 实验五：重推补上「收到但没落地」

打开重推，客户端收得到但从不回 ACK：

```bash
go run ./cmd/client -user 2 -device phone -no-ack
```

发一条消息，接收端会在几秒内重复打印同一条 `[重复] seq=x msgId=y 已在本地, 忽略`——服务端等不到 Delivery ACK 就重推，直到 `redeliver.maxPushCount` 用完。

次数用完之后消息**不会被删除**，`/sync` 照样拿得到。重推只是想让消息早点到，不是最后的保障。

### 实验六：路由表里有 ≠ 对方真的在线

先看在线状态：

```bash
curl -s "localhost:8082/online?userId=2"
```

`routeTable` 是 Redis 里登记的路由，`localDevices` 是本机确实存在的连接。正常情况两者一致。

现在**强杀**客户端（不要用 Ctrl+C，那会走优雅退出），再立刻查一次：`routeTable` 里还留着那条路由，`localDevices` 已经空了。服务端此刻仍然认为对方在线，推送会推到一条没人读的连接上。

等 `gateway.routeTTL`（默认 30 秒）过去，残留路由自动消失。这就是为什么**推出去必须等 Delivery ACK**——路由表只能告诉你「可能在线」。

---

## 4. 接口一览

| 方法 | 路径 | 说明 |
|------|------|------|
| GET | `/connect?userId=&deviceId=` | SSE 长连接，第一条事件是带 `maxSeq` 的 hello |
| POST | `/messages` | 发消息，响应即 Server ACK |
| POST | `/messages/recall` | 撤回，只改状态并发出撤回通知 |
| GET | `/sync?userId=&lastSeq=&limit=` | 增量同步，**不丢消息的最终保障** |
| POST | `/ack/delivery` | Delivery ACK，写完本地库后上报 |
| POST | `/ack/read` | Read ACK，推进已读位点与对方的已读回执 |
| GET | `/conversations?userId=` | 会话列表，含现算的未读数 |
| GET | `/history?userId=&conversationId=&cursor=` | 翻会话历史 |
| GET | `/online?userId=` | 对比路由表与本机连接，观察残留路由 |
| POST | `/admin/reset` | 清空全部数据，便于反复实验 |
| GET | `/healthz` | 健康检查 |

---

## 5. 几个刻意为之的设计

**seq 必须在事务内分配。** 这是整个 demo 最要紧的一处，也是最反直觉的一处。

直觉写法是在事务外用 Redis `INCR im:seq:{uid}` 分配 seq，快且不占数据库。但那样会**真的丢消息**：

```text
事务 A 拿到 seq=5, 事务 B 拿到 seq=6
B 先提交, A 还没提交
此时接收方 sync(lastSeq=4) -> 只查到 6, 客户端把本地水位记成 6
A 随后提交, seq=5 落库
客户端下次 sync(6), 永远不会再查到 5 —— 这条消息就此丢失
```

根因是「seq 的分配顺序」和「事务的提交顺序」不一致。放进事务内自增就没这个问题：行锁一直持有到提交，拿到 seq 5 的事务不提交，拿 6 的事务根本走不到分配那一步。代价是每条消息要对收发双方各加一次行锁，单聊完全扛得住。真扛不住的是万人群，但那种场景本就该走读扩散、用群维度的 seq。

如果一定要用 Redis 号段模式，就必须换一种做法保证顺序，比如按 `userId` 哈希到固定的单写入者串行处理。总之，**光有一个单调递增的 seq 是不够的，它还得和提交顺序对齐**。

**未读数不能用 `lastSeq - readSeq` 相减。** 这是设计文档里一个很容易照抄的坑。相减只在「seq 按会话分配」时成立；本 demo 的 seq 是**按用户**分配的（为的是一次 sync 拉齐所有会话），两个位点之间还夹着别的会话的消息，相减必然偏大。所以 [`convCols`](internal/store/conversation.go) 里老老实实数了 `seq > read_seq` 且属于本会话的行数。`TestReadSeqAndUnread` 专门盯这个：用户 2 的 `lastSeq - readSeq` 是 3，真实未读只有 2。

**已读回执要做 seq 空间换算。** 同一条消息在两个人收件箱里的 seq 完全不同，直接把对方上报的 `readSeq` 抄过来毫无意义。[`Store.UpdateReadSeq`](internal/store/conversation.go) 先找出对方读过的最后一条消息，再查它在我这边的位置，存进 `peer_read_seq`。

**凡是一次动两个人的事务，都按 `user_id` 升序抢行锁。** 这条规矩有两处适用，少写一处就是一个死锁。

发消息时 A 给 B 发、B 同时给 A 发，两个事务要锁 `t_im_user_seq` 里同样的两行，顺序不一致立刻成环。`TestSaveLocksUserSeqInAscendingOrder` 用两个方向各跑一遍锁住这个行为。

**已读上报同样如此**，而且更隐蔽：[`Store.UpdateReadSeq`](internal/store/conversation.go) 要更新我的 `read_seq` 和对方的 `peer_read_seq`，也是两行。按「先自己后对方」这种最自然的写法，两个人同时打开对话框互相已读就是标准的 ABBA 死锁。`TestUpdateReadSeqLocksInAscendingOrder` 里那个「大 ID 上报时先更新的是对方那行」的用例，看着别扭，但正是它保证了顺序一致。

顺带一提，事务里要查东西必须用 `tx` 而不是 `s.db`：后者会另外向连接池要一条连接，在池被打满的那一刻，持有事务的连接正等一条永远拿不到的新连接，直接自锁死。`TestUpdateReadSeqRecheckUsesTx` 把这个约束固定成了「复查查询必须排在 Commit 之前」。

**长连接被重连顶掉时，旧连接不摘路由。** 路由表的 member 是 `deviceID|instanceID`，同一台设备重连时新旧连接算出来完全是同一个值。旧连接退出时无条件执行 `Unbind`，摘掉的其实是新连接刚登记的那条，之后推送全部落空，要等一个心跳周期才恢复。所以 [`Gateway.unregister`](internal/gateway/gateway.go) 会返回「自己是否还占着连接表」，只有还占着的那条才有资格摘路由。`TestReconnectKeepsRouteBound` 用两条真实连接盯着它——注意必须是真实连接，早先那个用手工构造的 conn 的重连用例跑不到 `defer` 里的清理逻辑，正是它让这个 bug 溜了过去。

**对方离线时不累加推送次数。** 否则一个离线三天的用户，重推额度会在几轮扫描内被空转耗光，等他真正上线时反而收不到主动推送了。

**重推次数用尽也不删消息。** 推送、重推都是加速手段，它们放弃之后，消息安静地躺在收件箱里等 sync 把它捞走。这是唯一不会失效的一道防线，所以它必须是无条件的。

**Redis 只存路由表。** 路由表是软状态：丢了最坏的结果是把在线用户当成离线，消息照样在库里。所以 `docker-compose.yml` 里配的是 `allkeys-lru`。消息本体、seq 水位、已读位点一律落 MySQL——**绝不把「不能丢的东西」放在会被淘汰的地方**。这和 [seckill-demo](../seckill-demo/README.md) 用 `noeviction` 保护库存是同一条判断标准：数据丢了会不会造成不可逆后果。

**HTTP 服务不能配 WriteTimeout。** `/connect` 是要一直挂着的长连接，配了写超时就会被 `net/http` 定期掐断，客户端只能不停重连。防慢客户端该用 `ReadHeaderTimeout` 加 `IdleTimeout`。

**用 SSE 而不是 WebSocket。** 纯标准库、`curl -N` 就能观察、私信推送本就是服务端单向下行。换成 WebSocket 只需要替换 [`Gateway.Serve`](internal/gateway/gateway.go) 里的写出方式，其余逻辑一行都不用改。

---

## 6. 目录结构

```text
im-demo/
├── cmd/
│   ├── server/        HTTP + SSE 服务装配与优雅关闭
│   └── client/        模拟客户端: 空洞检测、去重、ACK、补偿拉取
├── internal/
│   ├── api/           HTTP 接口层(很薄, 只做参数解析与错误翻译)
│   ├── config/        分层配置: 环境变量 > 文件 > 默认值
│   ├── gateway/       长连接网关: SSE 连接表 + 路由表 + 推送
│   ├── idgen/         雪花 msgId(压到 52 位, 保证 JSON 数字不丢精度)
│   ├── im/            业务编排: 发送、投递、同步、已读、重推 worker
│   ├── model/         跨层共享的领域实体
│   └── store/         存储层: MySQL 消息/收件箱/会话/seq + Redis 路由表
├── config.yaml
├── docker-compose.yml
└── init.sql
```

### 6.1 文档章节 ↔ 代码对照

拿着[设计文档](../../short-video-platform.md)找实现时用这张表。反过来，每个文件的注释开头也标了它对应文档的哪一节，两个方向都能走通。

| 文档章节 | 讲的是什么 | 对应实现 |
|----------|-----------|----------|
| [§2.1 先把「不丢」拆开](../../short-video-platform.md#21-先把不丢拆开) | 三段链路，可靠性不能押在推送上 | [`internal/im/service.go`](internal/im/service.go) 包注释 |
| [§2.2 完整时序](../../short-video-platform.md#22-完整时序) | 从发送到已读的全过程 | [`Service.Send`](internal/im/service.go) → [`Store.Save`](internal/store/send.go) → [`Gateway.Push`](internal/gateway/gateway.go) |
| [§2.3 三个 ID](../../short-video-platform.md#23-三个-id别搞混) | `clientMsgId` / `msgId` / `seq` 各管什么；**seq 分配顺序的坑** | [`model`](internal/model/model.go) 包注释、[`Store.nextSeq`](internal/store/send.go) |
| [§2.4 逐段兜底](../../short-video-platform.md#24-逐段兜底) | 三段链路各自怎么补 | ① [`cmd/client`](cmd/client/main.go)　② [`Store.Save`](internal/store/send.go)　③ [`Redeliver`](internal/im/redeliver.go) + [`RouteTable`](internal/store/route.go) |
| [§2.5 空洞检测](../../short-video-platform.md#25-空洞检测客户端怎么发现自己丢了消息) | 客户端怎么发现自己漏了消息 | [`receiver.onMessage`](cmd/client/main.go) 步骤 2、[`Store.MaxSeq`](internal/store/inbox.go) |
| [§2.6 不重复与有序](../../short-video-platform.md#26-不重复与有序) | 幂等键、本地去重、按 seq 排序 | [`Store.loadByClientMsgID`](internal/store/send.go)、[`receiver.store`](cmd/client/main.go) |
| [§2.7 多端同步与已读位点](../../short-video-platform.md#27-多端同步与已读位点) | 两个位点、**未读数不能相减** | [`Store.UpdateReadSeq`](internal/store/conversation.go)、`convCols` |
| [§2.8 单聊写扩散](../../short-video-platform.md#28-存储模型单聊写扩散群聊读扩散) | 扇出为 2，双方各一条索引 | [`Store.insertInbox`](internal/store/send.go) |
| [§2.9 表结构](../../short-video-platform.md#29-表结构) | 四张表 | [`init.sql`](init.sql) |
| [§2.10 其他必备能力](../../short-video-platform.md#210-私信的其他必备能力) | 撤回、漫游、风控…… | 只做了撤回：[`Service.Recall`](internal/im/service.go) + [`Store.MarkRecalled`](internal/store/message.go) |

两处**代码反过来改了文档**的地方值得单独看，它们都是写 demo 时才暴露的错误：§2.3 的 seq 分配顺序、§2.7 的未读数算法。

---

## 7. 测试

```bash
go test ./...
```

不需要任何外部依赖：

- `internal/store` 用 [miniredis](https://github.com/alicebob/miniredis) 跑真实的 Lua 脚本，用 [go-sqlmock](https://github.com/DATA-DOG/go-sqlmock) 校验事务里的 SQL 顺序（加锁顺序、幂等回滚）
- `internal/gateway` 用 `httptest` 验证真实的 SSE 输出
- `internal/im` 的端到端用例把**真实网关 + 真实 SSE 传输 + 真实重推 worker**串起来跑，只有存储层用内存替身，覆盖「推送丢失后被 sync 补回」的完整过程

---

## 8. 这个 demo 没做的事

这些在 [short-video-platform.md](../../short-video-platform.md) 里有讨论，但为了控制篇幅没有实现：

| 缺失项 | 生产上怎么做 |
|--------|--------------|
| 跨网关实例投递 | 路由表里已经记了 `instanceId`，按它做 RPC 转发或走 MQ 广播 |
| 离线厂商推送 | 对方不在线时走 APNs / FCM，只发通知不带全文 |
| 群聊读扩散 | 大群改用群维度 seq，成员按群 seq 拉，不给每个成员写收件箱 |
| 陌生人频控 | 非互关限制条数 + 令牌桶，见 [redis/rate-limit.md](../../redis/rate-limit.md) |
| 内容风控 | 落库前过风控，命中要给发送方明确的失败原因，不能静默丢 |
| 消息漫游与归档 | 服务端保留 N 天，冷数据转对象存储 |
| 分库分表 | 消息体按 `conversation_id`、收件箱按 `user_id` 各自拆 |
| 多端已读位点 | 现在每端共用一个 `read_seq`，精细化要按设备维护 |
| 重推 worker 的多实例互斥 | 现在每个进程都全表扫 `delivered = 0`，部署两个实例就会把同一条消息推两遍。生产上要按 `user_id` 取模分片，或用一把分布式锁选主。**注意这不会导致消息丢失或错乱**——客户端本就按 `msgId` 去重，重复推送只是浪费带宽 |
| 撤回的两步原子性 | `Recall` 先改原消息状态、再发撤回通知，两步不在一个事务里。中间失败会留下「原消息已撤回但没人收到通知」的状态。生产上要么合成一个事务，要么把通知投进本地消息表由 worker 补偿重试 |
