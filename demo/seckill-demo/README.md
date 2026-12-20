# 秒杀 demo：用压测实际验证「不超卖」

[flash-sale.md](../../flash-sale.md) 里讲的三层防线，这里给出一份可运行的最小实现，并配了压测客户端**实际跑出结果**——包括一个故意写错的对照实现，它会真的超卖。

```
第一层  Redis Lua 原子预扣   限流阀, 把请求拦到与库存同量级
第二层  MySQL 条件更新       绝对不超卖的底线, DB 是唯一真相源
第三层  唯一索引             同一请求/同一用户不会重复下单
```

在此之上还实现了 **RocketMQ 削峰**：下单异步化、排队中状态、结果轮询接口。三种模式可以直接对比：

| 模式 | 含义 | 下单接口做的事 |
|------|------|----------------|
| `safe` | 同步正确实现 | 预扣 + 落库，直接返回订单号 |
| `async` | MQ 削峰 | 预扣 + 投递消息，返回「排队中」，落库交给消费者 |
| `naive` | 错误实现（对照） | 先查再改，**会真的超卖** |

再往后是**超时关单**：延迟消息 + ZSET 兜底扫描 + DB 扫表兜底。不做这一步，不付款的用户会把库存永久占住——那是比超卖更隐蔽的一类事故。

最后补上**支付链路**：回调验签、幂等入账、主动查单补偿，以及关单前必须做的渠道对账。关单与支付是同一枚硬币的两面——关单要回补库存，而判断「能不能关」的唯一依据是渠道那边到底收没收到钱。

## 目录

- [快速开始](#快速开始)
- [看点：正确实现 vs 错误实现](#看点正确实现-vs-错误实现)
- [MQ 削峰：下单异步化](#mq-削峰下单异步化)
- [超时关单：库存的最后一次回补](#超时关单库存的最后一次回补)
- [支付：关单之前必须先问渠道](#支付关单之前必须先问渠道)
- [代码结构](#代码结构)
- [核心实现讲解](#核心实现讲解)
- [接口说明](#接口说明)
- [测试](#测试)
- [这个 demo 没有做什么](#这个-demo-没有做什么)

## 快速开始

### 前置要求

Go 1.23+、Docker、可用内存 2G 左右（RocketMQ 的 broker 需要 512M 堆）。

### 三步跑起来

```bash
cd demo/seckill-demo

# 1. 起 MySQL + Redis + RocketMQ
#    MySQL/Redis 用 3310/6381 避开默认端口; RocketMQ 必须用默认的 9876/10911
docker-compose up -d

# 2. 启动秒杀服务, 启动时会自动把库存预热进 Redis
#    broker 启动要 20~40 秒, 服务端内置了连接重试, 不必手工等
go run ./cmd/server -config ./config.yaml

# 3. 另开一个终端跑压测: 10000 个请求抢 100 件库存
go run ./cmd/bench -n 10000 -c 200                # 同步模式
go run ./cmd/bench -n 10000 -c 200 -mode async    # MQ 削峰模式
```

> 不想装 RocketMQ？把 `config.yaml` 里的 `rocketmq.enabled` 改成 `false`，`safe` 与 `naive` 模式照常可用，只有 `mode=async` 会被拒绝。

RocketMQ 控制台在 <http://127.0.0.1:9090>，可以看到主题堆积量、消费进度、重试队列与死信队列。

### 预期输出

```text
活动 1 已重置
压测前: 总库存=100, DB 剩余=100, Redis 剩余=100

发出 10000 个请求, 并发 200, 耗时 4.2s, 约 2381 QPS

请求结果分布
------------------------------------------
  下单成功        : 100
  已售罄          : 9900
  超过限购        : 0
  处理中          : 0
  库存未初始化    : 0
  其他业务错误    : 0
  网络/传输错误   : 0

对账结果
------------------------------------------
  模式            : safe
  活动总库存      : 100
  订单数          : 100
  已售数量        : 100
  DB 剩余库存     : 0
  Redis 剩余库存  : 0

结论
------------------------------------------
  是否超卖        : 否
  两侧库存漂移    : 否
  已售+剩余=总量  : 是
```

> 上面的耗时与 QPS 只是示意，实际数字取决于机器。**关键是「下单成功 = 100」和「是否超卖 = 否」。**
> 超卖或库存对不上时 `bench` 会以非 0 退出码结束，可以直接接进 CI。

## 看点：正确实现 vs 错误实现

同一套压测，换个 `-mode` 就能看到超卖真的发生：

```bash
# 错误实现: 跳过 Redis 预扣与 DB 条件更新, 直接「先查再改」
go run ./cmd/bench -n 2000 -c 200 -mode naive
```

```text
  下单成功        : 1893        <- 库存只有 100
  DB 剩余库存     : -1793       <- 被扣成了负数
  是否超卖        : 是(严重事故)
```

错误实现就是这段：

```go
// 步骤 1: 先查库存(非加锁读, 拿到的是快照)
stock := SELECT stock FROM t_seckill_stock WHERE activity_id = ?

// 步骤 2: 在应用层判断 —— 竞态就发生在这里
if stock < qty { return ErrSoldOut }

// 步骤 3: 无条件扣减, 于是可以扣成负数
UPDATE t_seckill_stock SET stock = stock - ? WHERE activity_id = ?
```

多个请求同时读到「还有库存」的同一个快照，于是一起扣。完整代码见 [CreateOrderNaive](internal/store/order_repo.go)。

正确实现只改了一处——把判断从应用层挪进 SQL 的 `WHERE` 里：

```sql
UPDATE t_seckill_stock SET stock = stock - ?
WHERE activity_id = ? AND bucket_id = 0 AND stock >= ?;
-- 受影响行数 = 0 即库存不足
```

## MQ 削峰：下单异步化

### 链路

```
POST /seckill (mode=async)
  ├─ 售罄标记短路
  ├─ Redis Lua 预扣            <- 第一层防线, 与同步模式完全一样
  ├─ 写「排队中」结果 (Redis)
  ├─ RocketMQ 同步发送
  └─ 202 { requestId, status: QUEUED }

RocketMQ Consumer (集群消费, 并发度可配)
  ├─ 事务落库: INSERT 订单 + 条件扣减    <- 第二、三层防线
  ├─ 按失败类型分流(见下表)
  └─ 写最终结果 (Redis)

GET /result?requestId=xxx
  └─ QUEUED / SUCCESS / FAILED
```

削峰的效果就是 `rocketmq.consumeGoroutines` 这一个参数：无论前端涌进来多少请求，落到 MySQL 的并发始终是这个值。峰值被压成了一条平线，代价是用户拿到的不再是订单号而是一个请求号。

### 消费失败怎么分流

这是整条链路里最容易写错的地方，判断错任何一个方向线上都会出事：

| 落库结果 | 判定 | 回补库存 | 是否重投 | 为什么 |
|----------|------|----------|----------|--------|
| 成功 | — | 否 | 否 | — |
| `uk_request` 冲突 | 幂等命中 | **否** | 否 | 订单已存在，那份预扣已经有主，**回补就是超卖** |
| `uk_activity_user` 冲突 | 确定性失败 | 是 | 否 | 超限购，重投一万次结果也一样 |
| 条件更新影响 0 行 | 确定性失败 | 是 | 否 | DB 说没货，不回补就变成少卖 |
| DB 连接错误等 | 瞬时故障 | **否** | 是 | 消息还会再来，提前回补会让同一份库存放出两次 |
| 瞬时故障且重试耗尽 | 终态 | 是 | 否 | 转死信处理，必须释放库存并告警 |
| 消息无法解析 | 丢弃 | 否 | 否 | 连请求号都拿不到，无从回补，只能告警人工介入 |

「把瞬时故障当成确定性失败」会白白让掉名额，「把确定性失败当成瞬时故障」会无限重投拖垮消费能力。这两个方向的错误线上都很常见，所以 [worker_test.go](internal/seckill/worker_test.go) 把每一行都固化成了断言。

完整实现见 [Worker.Handle](internal/seckill/worker.go)。

### 用 RocketMQ 自带的重试机制，不要自己写退避

返回 `ConsumeRetryLater` 之后，RocketMQ 会把消息投进 `%RETRY%<消费组>` 主题，并按重试次数逐级拉长延迟（1s / 5s / 10s / 30s / 1m …），这本身就是一套现成的退避重试。自己在消费逻辑里 `sleep` 重试是反模式：消费线程被占住，堆积只会更严重。

`maxReconsumeTimes` 到了之后，本 demo **在业务侧就做终态处理**（回补库存 + 写失败结果 + 告警），而不是任由消息进入 `%DLQ%<消费组>`。原因是死信队列里的消息如果没人消费，那份库存就被永久占住了——这正是 [flash-sale.md](../../flash-sale.md) 里强调「死信队列必须有消费者」的实际含义。

> 如果确实要消费真实的 DLQ 主题，注意死信主题默认只有写权限，得先改成读写：
> `sh mqadmin updateTopicPerm -n 127.0.0.1:9876 -t %DLQ%seckill_consumer -p 6`

### 投递失败必须回补

Redis 已经扣了，消息却没进 broker，这份库存就没有任何人会认领。所以 `Publish` 用的是**同步发送**，失败立即回补：

```go
if _, err := s.publisher.Publish(ctx, req.RequestID, payload); err != nil {
    s.refund(ctx, req)                                    // 回滚预扣
    s.saveFailedResult(ctx, req, "ENQUEUE_FAILED", ...)   // 让客户端能查到结论
    return nil, err
}
```

同理，「写排队中结果」必须排在「发送消息」**之前**。反过来的话，消费者可能先于排队标记写入就完成了落库，成功结果会被后写入的「排队中」覆盖，客户端就永远轮询不到终态了。

### 异步模式的压测输出

```bash
go run ./cmd/bench -n 10000 -c 200 -mode async
```

```text
发出 10000 个请求, 并发 200, 耗时 1.8s, 约 5556 QPS
异步模式: 接口只负责入队, 上面的耗时是**入队**耗时, 不含落库

请求结果分布
------------------------------------------
  入队成功        : 100
  已售罄          : 9900

等待 100 个排队请求出结果(最长 1m0s)...
  剩余排队中: 12
  剩余排队中: 0

异步结果轮询
------------------------------------------
  最终成功        : 100
  最终失败        : 0
  超时仍在排队    : 0

结论
------------------------------------------
  是否超卖        : 否
  两侧库存漂移    : 否
  已售+剩余=总量  : 是
```

注意入队 QPS 明显高于同步模式，但这**不代表系统更快**——订单落库的时间被移到了后面，只是用户不用等了。削峰换来的是响应时间和可用性，不是吞吐。

## 超时关单：库存的最后一次回补

下单只是占住了库存，用户不付款的话这份库存必须还回去。少了这一步，一场秒杀里那些「点了但没付」的订单会把库存永久锁死，表面上卖光了，实际一件没卖出去。

`config.yaml` 里 `seckill.payExpire` 默认配成 `1m`，就是为了能在一两分钟内看到关单效果（生产环境一般 15~30 分钟）。

### 三条通道，一个执行器

```
下单落库成功
  ├─ ZSET 登记兜底任务  (score = expire_at)     <- 正确性保证
  └─ RocketMQ 延迟消息  (delay = 到期剩余时长)   <- 及时性

DB 扫表兜底 (周期性, 不依赖上面任何一步)         <- 修复登记失败的订单

到期后, 三条通道都会触发同一个 Closer:
  BEGIN
    SELECT 订单快照
    UPDATE t_order SET status='CLOSED' WHERE status='UNPAID' AND expire_at <= NOW()
    受影响行数 = 0  -> 回滚, 按真实状态分流
    受影响行数 = 1  -> UPDATE t_seckill_stock SET stock = stock + qty
  COMMIT
  └─ 拿到「本次关单成功」的那一方, 才回补 Redis 预扣
```

三条通道的分工要说清楚：

| 通道 | 职责 | 触发时机 | 依赖 |
|------|------|----------|------|
| RocketMQ 延迟消息 | 及时 | 到期即触发 | MQ 可靠 |
| ZSET 兜底扫描 | 正确 | 每 `scanInterval` | Redis + 登记成功 |
| DB 扫表兜底 | **修复** | 每 `dbSweep.interval` | 只依赖数据库 |

延迟消息会因为 broker 磁盘故障、消息被误删、消费者长时间宕机导致重试耗尽而丢掉，一旦丢了那份库存就再没人回补。所以 [CloseWorker](internal/seckill/close_worker.go) 处理失败时可以放心地直接丢弃消息——ZSET 里那条任务从来没被移除过，扫描会接管。这也是这条链路**不需要死信队列**的原因。

反过来，只有 ZSET 扫描也能正确工作，代价是关单延迟等于 `closing.scanInterval`。把 `rocketmq.enabled` 改成 `false` 就是这个退化形态。

第三条通道解决的是另一类问题，见下一节。

### 为什么还需要第三条通道

前两条通道都建立在同一个前提上：**下单成功后，关单任务被登记上了**。但登记本身也会失败——订单事务已经提交，紧接着 Redis 和 MQ 同时不可用，这一单就没有任何通道认领了。

[registerClosing](internal/seckill/service.go) 里这两条通道都失败时会计数告警：

```go
if zsetErr != nil && (s.closePublisher == nil || mqErr != nil) {
    s.counters.CloseUnregistered.Add(1)
    // 该订单超时后不会被关单, 库存将被永久占用
}
```

注意这里所有失败都只记日志、不返回错误。订单事务已经提交了，为了登记失败去回滚订单，反而会让用户「明明下单成功却看不到订单」——那是更糟的结果。

这类订单只能靠直接查订单表找出来，这就是 [DBSweeper](internal/seckill/sweeper.go) 的存在意义：

```sql
SELECT order_no, expire_at FROM t_order
WHERE activity_id = ? AND status = 'UNPAID' AND expire_at <= ?   -- ? = now - grace
  AND (expire_at > ? OR (expire_at = ? AND order_no > ?))        -- 游标
ORDER BY expire_at, order_no LIMIT ?
```

三个设计点：

**宽限期 `grace` 是这条通道能安静待着的关键。** 只处理「到期超过 2 分钟仍未支付」的订单。少了它，每一轮都会扫出一大堆正被前两条通道处理的订单，白耗数据库资源，`found` 这个告警指标也就彻底失去意义了。正常情况下**这条通道应该什么都扫不到**，`found > 0` 就是告警信号。

**用游标翻页而不是 OFFSET。** OFFSET 深翻页要扫过并丢弃前面所有行；更要命的是关单会把行移出 `UNPAID`，用 OFFSET 会导致后续页整体前移而漏扫。游标必须带 `order_no` 做次级排序键——秒杀里成千上万个订单会落在同一秒，而 `expire_at` 只有秒级精度，只按它翻页会在这一批上原地打转。

**扫表锁只是负载优化，不是正确性机制。** 多实例部署时不加锁就是 N 倍的数据库负载，所以用一把 [SweepLock](internal/store/sweeplock.go)（`SET NX PX` + Lua 校验持有者后删除）让同一时刻只有一个实例扫。但即便锁失效导致两个实例同时扫，关单的正确性依然由条件更新保证。想清楚这一点就知道：这里**不需要 Redlock，也不需要看门狗续期**，最坏后果只是多扫一遍。

抢不到锁时立刻跳过而不是等待——排队等待会让所有实例挤在一起，下一轮又同时醒来，反而制造出周期性的负载尖峰。

### 幂等靠 DB 条件更新，不靠锁

三条通道随时可能同时处理同一个订单。这里没有加分布式锁，而是让 `UPDATE ... WHERE status='UNPAID'` 来裁决：

**只有真正把订单从 `UNPAID` 改成 `CLOSED` 的那一方拿到 `rowsAffected = 1`，也只有它负责回补库存。**

这是整个超时关单里唯一需要记住的不变式。重复回补就是超卖，[CloseResult.Closed](internal/store/order_repo.go) 这个字段存在的全部意义就是把「谁有资格回补」这件事变成一个由数据库裁决的原子判断。

关单与回补库存必须在**同一个事务**里。分成两步的话，关单成功而回补失败时订单已经是关闭态，后续任何重试都拿不到 `Closed = true`，那份库存就永久蒸发了。

### 各种非成功结论怎么处置

| 关单前状态 | 结论 | 回补库存 | 队列任务 | 为什么 |
|------------|------|----------|----------|--------|
| `UNPAID` 且已到期 | `CLOSED` | 是 | 移除 | 正常关单 |
| `PAID` | `ALREADY_PAID` | **否** | 移除 | 用户付了钱，库存就该归他。回补等于超卖，还附带资金事故 |
| `CLOSED` | `ALREADY_CLOSED` | **是（幂等补做）** | 移除 | 见下 |
| `UNPAID` 但未到期 | `NOT_DUE` | 否 | **按真实到期时间重排** | 延迟消息投早了，不能把还能付款的订单关掉 |
| 渠道未确认 | `CHANNEL_PENDING` | 否 | **保留** | 不能排除用户已付款，见[支付章节](#支付关单之前必须先问渠道) |
| 订单不存在 | `NOT_FOUND` | 否 | 移除 | 无从回补，重试也没用 |
| 执行出错 | — | 否 | **保留** | 关单是回补库存的最后一环，它自己丢任务不可接受 |

第三行容易被漏掉：订单已是 `CLOSED`，说明另一方已经关过了，看起来什么都不用做。但上一次关单可能在**事务提交成功之后、回补 Redis 之前**宕机了——DB 关单已经完成，此后任何重试都拿不到 `Closed = true`，那份 Redis 预扣就再也没人回补。由于回补脚本本身幂等，无条件补做一次是安全的，这一条由 `TestCloserRetriesRedisRefundWhenAlreadyClosed` 覆盖。

### RocketMQ 4.x 只有 18 个延迟级别

这是必须知道的限制。RocketMQ 4.x **不支持任意时长的延迟消息**，只支持 broker 配置项 `messageDelayLevel` 定义的 18 个档位：

```
1s  5s  10s  30s  1m  2m  3m  4m  5m  6m  7m  8m  9m  10m  20m  30m  1h  2h
```

实现上每个级别对应 `SCHEDULE_TOPIC_XXXX` 下的一条内部队列，broker 用定时任务按序扫描，所以档位固定、不能插值。三条应对路线：

| 方案 | 代价 |
|------|------|
| 升级到 RocketMQ 5.x | 支持精确到秒的定时消息，但要动基础设施 |
| 改 broker 的 `messageDelayLevel` | 要重启 broker，且是全局影响 |
| **最接近的级别 + 到期校验 + 未到期续投** | 本 demo 的做法，不动基础设施 |

[DelayLevel](internal/mq/delay.go) 选的是**能覆盖该时长的最小级别**（向上取整），而不是向下取整：

```go
DelayLevel(1 * time.Minute)   // -> 5   恰好命中, 不抬档
DelayLevel(15 * time.Minute)  // -> 15  即 20m, 宁可晚到
DelayLevel(3 * time.Hour)     // -> 18  即 2h, 由消费端续投补足
```

向下取整会让消息在订单到期前就被消费，那次消费必然判定 `NOT_DUE` 而空转一趟，白白浪费一次消费和一次续投。向上取整虽然晚一点，但那段间隙由 ZSET 扫描覆盖，不影响及时性。

超过 2 小时的支付时限只能靠续投：先按 2 小时投一次，消费时发现还没到期，就用剩余时长再投一次。所以**消费端必须自己再校验一次是否真的到期**，绝不能信任消息到达的时间——这也是 `CloseOrder` 的 SQL 条件里必须带 `expire_at <= NOW()` 的原因。

### 兜底扫描用租约，不用删除

[ClosingQueue.Due](internal/store/lua/due.lua) 取任务时不删除 member，而是把 score 改成 `now + lease`：

```lua
local due = redis.call('ZRANGEBYSCORE', KEYS[1], '-inf', now, 'LIMIT', 0, batch)
-- 取到的任务续上租约, 租约期内其他实例取不到
redis.call('ZADD', KEYS[1], now + lease, member)
```

取出即删除的话，实例在处理途中宕机，任务就随之消失，库存永久占住。用租约则相当于自动重试：租约到期后若任务还在队列里（说明上次没处理成功），会被重新取到。只有确认订单进入终态才调 `Done` 真正移除。

`closing.scanLease` 必须大于 `closing.scanInterval`，否则上一批还没处理完就被下一轮重复取到——这一条在配置校验里直接拦掉了。

### 亲手验证一遍

```bash
# 1. 重置活动, 下一单但不付款
curl -X POST 'http://127.0.0.1:8080/admin/reset?activityId=1'
curl -X POST http://127.0.0.1:8080/seckill -H 'Content-Type: application/json' \
  -d '{"userId":1001,"qty":1,"requestId":"req-timeout-1"}'

# 2. 立刻看对账: 卖出 1 件, 有 1 条待关单任务
curl -s 'http://127.0.0.1:8080/stats?activityId=1'
# {"total":100,"soldQty":1,"dbRemain":99,"redisRemain":99,"pendingClose":1}

# 3. 等过 payExpire(默认 1m) + scanInterval, 再看一次
curl -s 'http://127.0.0.1:8080/stats?activityId=1'
# {"total":100,"soldQty":0,"dbRemain":100,"redisRemain":100,"pendingClose":0}
#  ^ 库存回来了, 队列也空了
```

对比一下「付款后不会被关单」：

```bash
curl -X POST http://127.0.0.1:8080/seckill -H 'Content-Type: application/json' \
  -d '{"userId":1002,"qty":1,"requestId":"req-paid-1"}'
# 拿返回的 orderNo 去支付
curl -X POST http://127.0.0.1:8080/pay -H 'Content-Type: application/json' \
  -d '{"orderNo":"1717000000000123456"}'

# 等超过 payExpire, 库存不会被回补, soldQty 仍是 1
curl -s 'http://127.0.0.1:8080/stats?activityId=1'
```

`/stats` 的 `pendingClose` 是这条链路的健康度指标：**持续增长说明扫描跟不上或关单一直在失败**，意味着有库存正被占住无法回补。

## 支付：关单之前必须先问渠道

上一章的关单逻辑有一个隐含前提——**本地状态为「未支付」就等于用户没付钱**。这个前提是错的。它真正的含义只是「我们没收到回调」，而公网回调的丢失率并不低。

前提一旦不成立，损失是这样发生的：

```
用户付款成功 -> 回调丢失 -> 本地仍是 UNPAID -> 超时关单 -> 库存回补
             -> 库存被卖给第二个人 -> 钱收了、货没了 -> 只能退款赔笑脸
```

### 关单前对账，且必须「先关渠道再关本地」

[CheckBeforeClose](internal/seckill/payment.go) 在关单前做四件事：

| 渠道状态 | 结论 | 处置 |
|---------|------|------|
| `SUCCESS` | `PAID` | 补记为已支付，**拒绝关单** |
| `CLOSED` | `SAFE_TO_CLOSE` | 墓碑已在，放行 |
| `NOTPAY` / `NOT_FOUND` | 先调 `CloseTrade` | 关掉才放行，关不掉则暂缓 |
| 查不通 | `UNKNOWN` | 暂缓关单，任务留在队列里重试 |

第三行是最容易被省略的一步。只查不关的话，「查到未付」与「本地关单回补库存」之间存在一个时间窗，用户在窗口里付款成功，库存已经给了别人。必须**先让渠道关闭交易、断掉收款的可能，再动本地状态**。

`NOT_FOUND` 同样要走关闭流程。查无此单只说明用户此刻还没发起支付，不代表他下一秒不会发起——收银台可能就开在他手机上。所以 [ChannelStatus.Settled()](internal/payment/gateway.go) 只认 `CLOSED` 一个状态。

查不通时宁可不关单。多占一会儿库存只是少卖几件，误关一笔已付款的订单则是实打实的资损加客诉。代价是渠道故障期间关单会暂停，这个交换是划算的。

### 回调处理的四道关卡

[HandleNotify](internal/seckill/payment.go) 依次做：验签 → 时间戳新鲜度 → 状态过滤 → 事务内入账。

**验签**用 HMAC-SHA256，比较时用 `hmac.Equal` 而不是 `==`。字符串比较会在第一个不同字节处提前返回，攻击者能据此逐字节爆破签名。

**新鲜度校验**不能省。光验签挡不住重放——攻击者原样重发一个合法回调，签名当然是对的。上下界都要判：太旧是重放，太新说明双方时钟差得离谱。

**金额校验**在 [PaymentRepo.Settle](internal/store/payment_repo.go) 里做。渠道回调里的金额是最容易被伪造的字段，少了这一校验，一笔 1 分钱的支付就能买走一台手机。即便有验签也要独立做这一层：验签只能证明消息没被篡改，证明不了金额本来就是对的。

### 入账的三种分流

`Settle` 用 `SELECT ... FOR UPDATE` 锁住订单行再分流。这里用悲观锁而不是条件更新，是因为分流逻辑要先读到状态才能决定怎么写，而支付回调的 QPS 比下单低好几个数量级，完全付得起这个锁的代价。下单路径就不能这么写——那里是热点行。

| 订单状态 | 处置 | `Applied` |
|---------|------|-----------|
| `UNPAID` | 记流水 + 推进为已支付 | `true` |
| `PAID` | 同一交易号则累加通知次数；不同交易号说明重复扣款，报 `TRADE_CONFLICT` | `false` |
| `CLOSED` | 记 `ABNORMAL` 流水，**绝不改订单状态** | `false` |

只有拿到 `Applied = true` 的那一次调用才该触发后续动作（发货、通知、积分），否则渠道重推几次就发几次货。这与关单的 `CloseResult.Closed` 是同一个思路。

第三行的克制是刻意的。订单已关闭意味着库存已经回补给了别人，强行把状态改回 `PAID` 会让同一份库存对应两张有效订单，把库存问题升级成发货问题。正确处置是记下异常单，由退款流程退钱或客服协调补货。[订单状态机](internal/store/order_state.go)里两个终态之间没有任何边，就是为了让这条捷径在编译期之后的第一次测试就红。

### 回调之外的第二条通道

与关单的三通道是同一个设计思路：**任何一条链路都可能断，所以每个关键状态变更都要有至少两条独立的触发路径**。

支付这边是「渠道回调」+「主动查单」。`/pay/query` 手动触发，关单前的对账则是自动触发的那一次——即便回调彻底丢了、也没人手动查，订单到期时的对账仍会把它救回来。

### 亲手复现一次丢回调

```bash
# 1. 下一单
curl -X POST http://127.0.0.1:8080/seckill -H 'Content-Type: application/json' \
  -d '{"userId":2001,"qty":1,"requestId":"req-lost-1"}'

# 2. 付款, 但让回调「丢失」—— 渠道收到钱, 本地一无所知
curl -X POST http://127.0.0.1:8080/pay -H 'Content-Type: application/json' \
  -d '{"orderNo":"1717000000000123456","dropNotify":true}'

# 3. 此时本地订单仍是 UNPAID。等过 payExpire, 关单前的对账会发现渠道已收款,
#    补记为已支付并放弃关单。库存不会被回补, soldQty 仍是 1
curl -s 'http://127.0.0.1:8080/stats?activityId=1'
```

再验证「渠道查不通时不关单」：

```bash
# 1. 下单但不付款
curl -X POST http://127.0.0.1:8080/seckill -H 'Content-Type: application/json' \
  -d '{"userId":2002,"qty":1,"requestId":"req-down-1"}'

# 2. 把渠道打挂
curl -X POST http://127.0.0.1:8080/admin/channel -H 'Content-Type: application/json' \
  -d '{"down":true}'

# 3. 等过 payExpire。库存不会被回补, pendingClose 一直是 1 ——
#    这正是我们要的: 宁可少卖, 不可误关
curl -s 'http://127.0.0.1:8080/stats?activityId=1'

# 4. 恢复渠道, 下一轮扫描就会把单关掉、库存回补
curl -X POST http://127.0.0.1:8080/admin/channel -H 'Content-Type: application/json' \
  -d '{"down":false}'
```

## 代码结构

```
seckill-demo/
├── cmd/
│   ├── server/          HTTP 服务入口, 依赖装配与优雅关闭
│   └── bench/           压测客户端 + 对账输出
├── internal/
│   ├── config/          分层配置: 环境变量 > 配置文件 > 默认值
│   ├── store/
│   │   ├── lua/
│   │   │   ├── deduct.lua   预扣库存(第一层防线)
│   │   │   ├── refund.lua   幂等回补
│   │   │   └── due.lua      租约式取出到期关单任务
│   │   ├── redis_stock.go   Redis 预扣组件
│   │   ├── order_repo.go    订单与库存的 DB 操作(第二、三层防线) + 条件关单
│   │   ├── result.go        异步下单结果, 供轮询
│   │   ├── closing.go       ZSET 关单延迟队列
│   │   ├── sweeplock.go     扫表锁, 避免多实例重复扫表
│   │   ├── payment_repo.go  支付流水: 事务内记账 + 状态分流
│   │   ├── order_state.go   订单状态机: 终态之间没有边
│   │   └── errors.go        存储层业务错误
│   ├── mq/
│   │   ├── producer.go      生产者
│   │   ├── consumer.go      消费者
│   │   └── delay.go         18 个固定延迟级别的映射
│   ├── payment/
│   │   ├── gateway.go       渠道抽象: 查单 + 关闭交易
│   │   ├── mock_gateway.go  模拟渠道, 可复现丢回调与渠道故障
│   │   └── sign.go          HMAC-SHA256 回调验签
│   ├── seckill/
│   │   ├── service.go       核心编排: 三层防线、幂等、回补、售罄短路
│   │   ├── worker.go        下单消费侧: 落库、失败分流、死信处理
│   │   ├── payment.go       支付编排: 回调、查单补偿、关单前对账
│   │   ├── closer.go        关单执行器: 三条通道共用的幂等核心
│   │   ├── close_worker.go  关单消费侧: 到期校验、未到期续投
│   │   ├── scanner.go       ZSET 兜底扫描循环
│   │   └── sweeper.go       DB 扫表兜底: 修复登记失败的订单
│   └── api/             HTTP 接口
├── docker-compose.yml   MySQL + Redis + RocketMQ + 控制台
├── broker.conf          RocketMQ broker 配置(brokerIP1 是关键)
├── init.sql             建表 + 初始数据
└── config.yaml          配置文件
```

依赖只有四个：`go-redis`、`go-sql-driver/mysql`、`rocketmq-client-go`、`yaml.v3`。HTTP 用标准库 `net/http`，没有引入 Web 框架。

`mq` 包不 import 业务包，业务包也不 import `mq` 包——两边各自定义小接口，在 [setupAsync](cmd/server/main.go) 里被拼起来。这样消费判断逻辑可以脱离 broker 做单元测试，也是 `worker_test.go` 能在没有 RocketMQ 的机器上跑完的原因。

## 核心实现讲解

### 1. Redis 是限流阀，不是缓存

这是整个设计里最容易被误解的一点。[RedisStock](internal/store/redis_stock.go) **刻意不实现**「缓存 miss 就回源 DB 重建」的逻辑：

```lua
local stock = tonumber(redis.call('GET', stockKey))
if stock == nil then
  return -3   -- 库存未初始化, 直接拒绝
end
```

如果这里自动从 DB 重新加载库存写回，那么 key 只要被淘汰过一次，同一批库存就会被卖两轮。所以必须 **fail-close**：拒绝下单并告警，而不是自作主张地恢复。

对应地，`docker-compose.yml` 里 Redis 配置了 `maxmemory-policy noeviction`，库存 key 也不设 TTL。

### 2. 扣库存放在事务的最后一步

[CreateOrder](internal/store/order_repo.go) 的语句顺序是刻意安排的：

```
BEGIN
  INSERT INTO t_order ...          先做不涉及热点行的写入
  UPDATE t_seckill_stock ...       扣库存放最后
COMMIT
```

行锁从 `UPDATE` 开始一直持有到 `COMMIT`。放得越晚，热点行的锁持有时间越短，单行吞吐越高。`order_repo_test.go` 用 sqlmock 的顺序匹配把这个顺序**固化成了断言**——如果有人把 UPDATE 挪到前面，测试会直接失败。

### 3. 没有用 version 乐观锁

很多文章说秒杀要用 `WHERE version = ?`。对扣库存这个场景不需要：`WHERE stock >= qty` 本身就是原子的条件更新。加 version 反而会让大量本可以扣成功的请求因为版本不匹配而失败重试。version 适用于「读出来改一堆字段再写回」，不适用于单字段增减。

### 4. 幂等与回补是一对

预扣和回补都以 `requestId` 为幂等键，用一个 hash 记录请求状态：

| 状态 | 含义 | 再次预扣 | 再次回补 |
|------|------|----------|----------|
| 不存在 | 没处理过 | 正常扣减 | 不回补 |
| `D` | 已扣减 | 拒绝，返回重复请求 | 执行回补，置为 `R` |
| `R` | 已回补 | 允许重新扣减（完整回滚） | 不回补 |

**重复回补两次就是超卖**，所以回补必须幂等。这套状态流转由 `TestRefundIdempotent` 和 `TestDeductAfterRefund` 覆盖。

### 5. 区分「可重试」与「不可重试」

[Describe](internal/seckill/errors.go) 给每个错误都标了 `Retryable`：

| 错误码 | HTTP | 可重试 | 客户端应该做什么 |
|--------|------|--------|------------------|
| `SOLD_OUT` | 409 | 否 | 按钮置灰，明确告知抢完了 |
| `USER_LIMIT_EXCEEDED` | 409 | 否 | 提示限购数量 |
| `STOCK_NOT_INIT` | 503 | 否 | 服务端问题，已告警 |
| `ASYNC_DISABLED` | 503 | 否 | 未配置 RocketMQ，换同步模式 |
| `RESULT_NOT_FOUND` | 404 | 否 | 请求号不存在或结果已过 TTL |
| `PROCESSING` | 202 | 是 | 带同一请求号退避重试 |
| `ENQUEUE_FAILED` | 503 | 是 | 投递 MQ 失败，库存已回补，换新请求号重试 |
| `DEAD_LETTER` | 503 | 是 | 消费重试耗尽，库存已回补，换新请求号重试 |
| `INTERNAL_ERROR` | 500 | 是 | 退避重试 |

后两个码只出现在异步链路。注意它们标的是**可重试**，但要**换一个新请求号**——原请求号的库存已经回补，用同一个号重试会命中「已回补」状态。

带同一请求号重复提交时，服务端会把首次的结论原样返回（包括失败时的原始错误码），而不是退化成一个笼统的 500。这一点由 `TestAsyncResubmitReturnsOriginalOutcome` 覆盖：如果这里退化了，客户端就会把「已售罄」当成系统故障反复重试。

把这两类混在一起处理是线上最常见的 bug：瞬时故障就回补库存等于白让机会，确定性失败反复重试则纯属浪费。

### 6. 本地售罄标记

卖完之后如果还让请求去执行 Lua 脚本，Redis 单分片一样会被打满。[soldOutFlag](internal/seckill/soldout.go) 用一个 `atomic.Int64` 在进程内短路请求，连网络往返都省了。

标记带 TTL 而不是永久生效——库存可能被回补，标记必须能自动失效，否则「其实还有货」会被误判成售罄，变成少卖。库存回补成功时也会立即 `clear()`。

## 接口说明

| 方法 | 路径 | 说明 |
|------|------|------|
| POST | `/seckill` | 秒杀下单 |
| GET | `/result?activityId=1&requestId=xxx` | 查询异步下单结果 |
| GET | `/stats?activityId=1` | 对账报告 |
| POST | `/pay/notify` | 支付渠道回调（验签 + 幂等入账） |
| POST | `/pay/query` | 主动查单补偿，用于补回丢失的回调 |
| GET | `/healthz` | 健康检查 |
| POST | `/pay` | 模拟用户付款，`dropNotify` 可复现回调丢失（demo 专用） |
| POST | `/admin/channel` | 切换渠道可用性，复现「查不通不关单」（demo 专用） |
| POST | `/admin/preheat?activityId=1` | 预热库存（demo 专用） |
| POST | `/admin/reset?activityId=1` | 重置活动（demo 专用） |

`/pay/notify` 的响应语义与其他接口不同，这是渠道协议规定的：**只要结论已经确定，无论结论是什么都要返回成功**，让渠道停止重推。只有「我们自己没处理完」才返回失败去换一次重推。把「订单已关闭」这类业务异常返回失败，只会让渠道白白重推几十次。

同步下单：

```bash
curl -X POST http://127.0.0.1:8080/seckill \
  -H 'Content-Type: application/json' \
  -d '{"activityId":1,"userId":1001,"qty":1,"requestId":"req-1001"}'
```

```json
{ "orderNo": "1717000000000123456", "remain": 99, "status": "UNPAID", "idempotent": false }
```

同一个 `requestId` 再发一次，会返回首次生成的订单，`idempotent` 为 `true`，库存不会被重复扣。

异步下单，返回 `202` 与请求号：

```bash
curl -X POST http://127.0.0.1:8080/seckill \
  -H 'Content-Type: application/json' \
  -d '{"activityId":1,"userId":1001,"qty":1,"requestId":"req-1001","mode":"async"}'
```

```json
{ "requestId": "req-1001", "remain": 99, "status": "QUEUED", "queued": true }
```

拿请求号轮询结果，直到 `status` 变成 `SUCCESS` 或 `FAILED`：

```bash
curl -s 'http://127.0.0.1:8080/result?activityId=1&requestId=req-1001'
```

```json
{ "requestId": "req-1001", "status": "SUCCESS", "orderNo": "1717000000000123456", "updatedAt": 1754900000000 }
```

失败时会带上与同步接口一致的错误码：

```json
{ "requestId": "req-1002", "status": "FAILED", "code": "SOLD_OUT", "message": "已售罄", "updatedAt": 1754900000000 }
```

结果按 `rocketmq.resultTTL`（默认 10 分钟）过期，超过窗口再查会返回 `404 RESULT_NOT_FOUND`。

对账：

```bash
curl -s 'http://127.0.0.1:8080/stats?activityId=1'
```

```json
{
  "activityId": 1, "total": 100, "dbRemain": 0, "orderCount": 100, "soldQty": 100,
  "redisRemain": 0, "oversold": false, "drift": false, "consistent": true,
  "pendingClose": 0
}
```

三个字段对应三个必须成立的等式：

- `oversold`：已售 ≤ 总库存
- `drift`：DB 剩余 == Redis 剩余（不成立说明两侧漂移，有 bug）
- `consistent`：已售 + 剩余 == 总库存

`pendingClose` 是待关单队列的长度，它不是等式而是趋势指标：持续增长说明关单链路出了问题，有库存正被占住无法回补。

## 测试

单元测试**不需要 Docker**，直接跑：

```bash
go test ./... -v
```

Redis 的 Lua 脚本用 [miniredis](https://github.com/alicebob/miniredis)（纯 Go 的内存版 Redis，支持 Lua）真实执行，MySQL 事务用 [go-sqlmock](https://github.com/DATA-DOG/go-sqlmock) 验证语句与顺序。

最有价值的两个用例：

`TestConcurrentDeductNoOversell`——1000 个协程并发抢 100 件库存，断言**成功次数恰好等于 100**，用来证明 Lua 脚本的原子性。

```bash
go test ./internal/store/ -run TestConcurrentDeductNoOversell -v
```

`worker_test.go` 里的一组用例——把[消费失败分流表](#消费失败怎么分流)的每一行都固化成断言，尤其是「重复消费**不得**回补」和「瞬时故障重投前**不得**回补」这两条，写反了就会超卖或少卖。

```bash
go test ./internal/seckill/ -run "Worker|Async" -v
```

`closer_test.go` 覆盖关单链路，核心是那条唯一的不变式——**同一个订单的库存只能被回补一次**。最关键的三个用例：`TestCloserRefundsOnlyOnceUnderTwoChannels`（两条通道并发关同一单，库存只回补一次）、`TestCloserNeverClosesPaidOrder`（已支付订单绝不回补）、`TestCloserKeepsTaskOnFailure`（关单失败时任务必须保留）。

```bash
go test ./internal/seckill/ -run "Closer|Scanner|CloseWorker" -v
go test ./internal/seckill/ -run "Sweep" -v   # DB 扫表兜底 + 扫表锁
go test ./internal/mq/ -run Delay -v          # 18 个延迟级别的边界映射
```

支付链路里最值钱的一个用例是 `TestCloserRescuesLostNotifyBeforeClosing`：它端到端地走了一遍「用户付了钱但回调丢了」，断言这单不会被误关、库存不会被回补。另外两个是 `TestCheckBeforeCloseClosesTradeFirst`（对账放行之后，渠道必须已经收不到钱）和 `TestCloserHoldsWhenChannelUnavailable`（渠道故障期间一行数据库都不写）。

```bash
go test ./internal/payment/ -v                        # 验签 + 渠道收款与关闭的互斥
go test ./internal/store/ -run "Settle|Transit" -v    # 入账分流 + 状态机约束
go test ./internal/seckill/ -run "Notify|CheckBefore|Rescues" -v
```

`TestCheckBeforeCloseClosesTradeFirst` 是被测试**改过实现**的一个用例：最初 `Settled()` 把 `NOT_FOUND` 也算作终态，直接放行关单而不立墓碑，这个用例在「对账之后再付一次款」时失败，暴露了那个时间窗。

`sweeper_test.go` 里值得一提的是 `TestSweeperSkipsWhenLockHeld`：它**不编排任何 SQL 期望**，靠 `ExpectationsWereMet` 反过来断言「抢不到锁时一行数据库都没查」。

这些用例用 sqlmock 模拟 MySQL、miniredis 模拟 Redis，**不需要 RocketMQ**：`mq` 包与业务包互不依赖，消费逻辑接收的是 `[]byte` 和重投次数，与 broker 无关。

## 这个 demo 没有做什么

刻意砍掉了这些，避免代码被淹没：

| 缺失项 | 说明 |
|--------|------|
| **真实支付渠道** | 用 Redis 模拟渠道。验签、金额校验、幂等入账、主动查单、关单前对账都是真的，缺的是真实渠道的接入细节（证书、多渠道路由、渠道侧限流） |
| **退款与异常单处理** | 异常单只落 `t_payment` 的 `ABNORMAL` 状态并告警，没有实现退款发起、退款回调、补货工单 |
| **定时对账** | 没有拉取渠道账单文件与本地流水逐笔比对的日终对账任务 |
| **多活动关单** | 两个兜底通道都只处理 `seckill.activityID` 一个活动。真实系统要扫「进行中活动列表」，并按活动分片给多个实例 |
| **关单指标外露** | `closeUnregistered`、扫表的 `found` 都只记在内存计数器里，没有接 Prometheus，也没有配告警规则 |
| **分库分表下的扫表** | `DBSweeper` 假设订单在一张表里。分片之后要按分片并行扫，游标也得按分片各自维护 |
| **事务消息** | 异步链路里「预扣」与「投递」不在一个事务内，靠投递失败回补来兜。更严格的做法是本地消息表或 RocketMQ 事务消息，见 [distributed-consistency.md](../../distributed-consistency.md) |
| **真实 DLQ 消费者** | 重试耗尽在业务侧就做了终态处理，没有单独消费 `%DLQ%` 主题的进程 |
| **顺序消费** | 用的是并发消费。库存扣减不需要顺序，但订单状态变更类消息需要按 `orderId` 分区顺序消费 |
| **消息压缩与批量** | 单条同步发送，没有做批量投递优化 |
| **库存分桶** | `t_seckill_stock` 留了 `bucket_id` 字段但固定用 0。库存量大到单行扛不住时才需要分桶 |
| **限流与风控** | 没有网关限流、验证码、黄牛识别 |
| **对账任务** | 只有 `/stats` 接口，没有定时对账与告警 |
| **鉴权** | Redis/MySQL 密码都明文在配置里，`/admin/*` 接口无保护 |
| **RocketMQ 高可用** | 单 broker、异步刷盘、`autoCreateTopicEnable=true`，全都是 demo 取向。生产环境应当多副本 + 同步双写 + 预建主题 |

## 相关文档

| 文档 | 关系 |
|------|------|
| [电商秒杀系统设计](../../flash-sale.md) | 本 demo 的完整设计说明与异常处理清单 |
| [Redis ZSET 排行榜与延迟队列](../../redis/zset-rank-delay.md) | 关单兜底队列的租约式实现原理 |
| [Redis 热 Key 与分段库存](../../redis/hotkey.md) | 库存分桶的原理 |
| [Redis 过期与淘汰](../../redis/expire-eviction.md) | 库存 key 为什么不能被淘汰 |
| [Redis 限流](../../redis/rate-limit.md) | 本 demo 未实现的限流层 |
| [分布式数据一致性](../../distributed-consistency.md) | 本地消息表、事务消息等方案 |
