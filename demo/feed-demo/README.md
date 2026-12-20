# feed-demo：关注流推拉结合的最小可运行实现

配套文档：[短视频平台三题](../../short-video-platform.md) 第 1 节。

这个 demo 只解决一件事：**用户发布新视频，怎么及时送到订阅者眼前**。它把推拉结合从概念落成可以跑、可以改参数做对照实验的代码。

核心取舍一句话说完：

> 粉丝数少的作者走**写扩散**，发布时把视频 ID 写进每个粉丝的收件箱；
> 粉丝数多的大 V **不扩散**，只写自己的发件箱，由读取方在拉取时归并。

---

## 1. 它演示了什么

| 能力 | 代码位置 | 说明 |
|------|----------|------|
| 推拉分层 | [`Service.Approve`](internal/feed/service.go) | 按粉丝数决定建不建扩散任务，阈值可配置 |
| 两路归并读取 | [`Service.Timeline`](internal/feed/service.go) | 收件箱 + 大 V 发件箱归并、去重、倒序 |
| 游标翻页 | [`Timeline.RangeInbox`](internal/store/timeline.go) | ZSET 开区间游标，不用 offset |
| 分批扩散 | [`Fanout.spread`](internal/feed/fanout.go) | 主键游标翻页拉粉丝，pipeline 批量写 |
| 断点续传 | [`TaskRepo.SaveProgress`](internal/store/task_repo.go) | 每批落库断点，崩溃后从断点继续 |
| 僵尸粉丝过滤 | [`RelationRepo.ListFansPage`](internal/store/relation_repo.go) | 只扩散给活跃粉丝，可开关对照 |
| 防大 Key | [push.lua](internal/store/lua/push.lua) | 写入与裁剪在同一个原子脚本里 |
| 扩散限速 | [`FanoutOptions.BatchInterval`](internal/feed/fanout.go) | 批与批之间留间隔，避免打满 Redis |
| 关注回补 | [`Service.Follow`](internal/feed/service.go) | 关注瞬间塞入对方最近内容 |
| 读时过滤 | [`Service.hydrate`](internal/feed/service.go) | 下架内容靠读时过滤，不回头改收件箱 |
| 僵尸任务回收 | [`TaskRepo.Claim`](internal/store/task_repo.go) | `FOR UPDATE SKIP LOCKED` + 租约超时 |
| 大 V 列表缓存 | [`CachedRelation.ListBigVFollowees`](internal/store/bigv_cache.go) | 读路径唯一的 DB 访问，含空值缓存防穿透 |
| 已读去重 | [`SeenStore`](internal/store/seen.go) | ZSET 滑窗记录曝光，下拉刷新不重复 |
| 收件箱现场重建 | [`Service.RebuildInbox`](internal/feed/service.go) | 不活跃用户回归、收件箱被淘汰后临时切拉模型 |

发布一条视频的完整调用链：
[`Handler.publish`](internal/api/handler.go) → [`Service.Publish`](internal/feed/service.go) → [`VideoRepo.Create`](internal/store/video_repo.go)，此时**只落库不分发**。

审核通过触发分发的调用链：
[`Handler.approve`](internal/api/handler.go) → [`Service.Approve`](internal/feed/service.go) → [`VideoRepo.Approve`](internal/store/video_repo.go) → [`Timeline.PushOutbox`](internal/store/timeline.go) → [`TaskRepo.Create`](internal/store/task_repo.go)，随后由 [`Fanout.RunOnce`](internal/feed/fanout.go) → [`Fanout.spread`](internal/feed/fanout.go) → [`Timeline.PushInboxBatch`](internal/store/timeline.go) 异步完成扩散。

读关注流的调用链：
[`Handler.timeline`](internal/api/handler.go) → [`Service.Timeline`](internal/feed/service.go) → [`Timeline.RangeInbox`](internal/store/timeline.go) + [`CachedRelation.ListBigVFollowees`](internal/store/bigv_cache.go) + [`Timeline.RangeOutboxBatch`](internal/store/timeline.go) → [`mergeCandidates`](internal/feed/service.go) → [`Service.filterSeen`](internal/feed/service.go) → [`Service.hydrate`](internal/feed/service.go) → [`Service.markSeen`](internal/feed/service.go)。

收件箱重建的调用链：
[`Handler.rebuildInbox`](internal/api/handler.go) → [`Service.RebuildInbox`](internal/feed/service.go) → [`RelationRepo.ListNormalFollowees`](internal/store/relation_repo.go) → [`Timeline.RangeOutboxBatch`](internal/store/timeline.go) → [`Timeline.PushInboxMulti`](internal/store/timeline.go)。

---

## 2. 快速开始

### 2.1 起依赖

```bash
docker compose up -d
```

MySQL 映射到 `3311`，Redis 映射到 `6382`，都避开了默认端口和 `seckill-demo` 占用的端口，两套 demo 可以同时跑。

MySQL 必须是 8.x：领取扩散任务用到了 `SELECT ... FOR UPDATE SKIP LOCKED`。

### 2.2 造实验数据

```bash
go run ./cmd/seed -config ./config.yaml -fans 5000 -active-ratio 0.6
```

造出来的数据：

| ID | 角色 | 说明 |
|----|------|------|
| `1` | 观众 | 关注了下面两个作者，用它来看关注流 |
| `1001` | 普通作者 | 真实粉丝 5001 个，低于阈值，**走写扩散** |
| `2001` | 大 V | 粉丝数被写成 2000 万，远超阈值，**走读扩散** |
| `100001` 起 | 粉丝 | 前 60% 标记为活跃，其余是僵尸粉丝 |

大 V 的 `fans_count` 和真实粉丝行数刻意不一致——判定大 V 只看计数字段，没必要真造两千万行。

### 2.3 起服务

```bash
go run ./cmd/server -config ./config.yaml
```

---

## 3. 验证：四个对照实验

### 实验一：普通作者走推，大 V 走拉

```bash
# 普通作者发布 -> 审核通过
curl -s -X POST localhost:8081/videos -d '{"authorId":1001,"title":"普通作者的视频"}'
curl -s -X POST localhost:8081/videos/approve -d '{"videoId":<上一步返回的 id>}'
```

响应里 `bigV: false`、`fanoutTaskCreated: true`，说明创建了扩散任务。查进度：

```bash
curl -s "localhost:8081/fanout/progress?videoId=<视频 id>"
```

`doneCount` 会涨到 3001（5000 个粉丝里 60% 活跃 = 3000，加上观众）。

换大 V 再来一次：

```bash
curl -s -X POST localhost:8081/videos -d '{"authorId":2001,"title":"大V的视频"}'
curl -s -X POST localhost:8081/videos/approve -d '{"videoId":<id>}'
```

这次 `bigV: true`、`fanoutTaskCreated: false`，查扩散进度会返回 404——**它压根没有扩散任务**。这就是大 V 不被写扩散拖垮的原因。

### 实验二：读取时两路归并

```bash
curl -s "localhost:8081/feed?userId=1&limit=10"
```

响应里的 `fromInbox` 和 `fromBigV` 直接告诉你两路各贡献了多少条，每个 item 的 `source` 字段标明它来自哪一路。普通作者的内容是发布时就推进收件箱的，大 V 的内容是这次请求现拉的。

### 实验三：退化成纯推 / 纯拉

改阈值就能让同一套代码在两个极端之间切换：

```bash
# 纯推: 所有人都写扩散, 大 V 也不例外
FEED_BIGV_THRESHOLD=999999999 go run ./cmd/server -config ./config.yaml

# 纯拉: 谁都不写扩散, 全靠读时归并
FEED_BIGV_THRESHOLD=0 go run ./cmd/server -config ./config.yaml
```

纯推模式下给大 V 发一条视频，看 `doneCount` 涨的速度和 `/fanout/progress` 的耗时——把 `-fans` 调到几十万就能直观感受到写扩散在大扇出下的代价。

### 实验四：僵尸粉丝到底浪费了多少

把 `config.yaml` 里的 `fanout.onlyActiveFans` 改成 `false` 重启，再发一条视频，`doneCount` 会从 3001 涨到 5001。多出来的 2000 次写入全部落在半年不登录的用户身上，纯属浪费——这些用户回归时用拉模型现场回补即可，见实验六。

### 实验五：下拉刷新会不会反复刷到同一批

连着请求两次同一页：

```bash
curl -s "localhost:8081/feed?userId=1&limit=10"
curl -s "localhost:8081/feed?userId=1&limit=10"
```

第二次的 `items` 是空的，`seenFiltered` 等于第一次返回的条数——内容已经曝光过，不再重复出现。想再看一遍就清掉曝光记录：

```bash
curl -s -X POST localhost:8081/admin/clear-seen -d '{"userId":1}'
```

把 `feed.seenFilterEnabled` 改成 `false` 重启，同样的两次请求会返回一模一样的内容，这就是去重要解决的问题。

### 实验六：不活跃用户回归

僵尸粉丝在扩散时被跳过了，收件箱是空的。挑一个非活跃粉丝（`seed` 里 60% 之后的 ID）直接读：

```bash
curl -s "localhost:8081/feed?userId=104999&limit=10"
```

普通作者的内容一条都没有。触发一次重建，再读：

```bash
curl -s -X POST localhost:8081/inbox/rebuild -d '{"userId":104999}'
curl -s "localhost:8081/feed?userId=104999&limit=10"
```

响应里的 `authors` 是回源了几个作者的发件箱，`videos` 是写回收件箱的条数。重建只归并**普通作者**的发件箱——大 V 本来就走读时归并，重建它纯属做无用功。

---

## 4. 接口一览

| 方法 | 路径 | 说明 |
|------|------|------|
| POST | `/videos` | 发布视频，**只落库不分发** |
| POST | `/videos/approve` | 审核通过，触发分发；响应里的 `bigV` 表明走了哪条路 |
| POST | `/videos/takedown` | 下架，只改元数据，不动收件箱 |
| GET | `/feed?userId=&cursor=&limit=` | 拉关注流，`cursor` 传上一页的 `nextCursor` |
| POST | `/follow` | 关注并回补历史内容 |
| POST | `/unfollow` | 取关，不清理收件箱 |
| GET | `/fanout/progress?videoId=` | 查扩散进度与断点 |
| POST | `/inbox/rebuild` | 现场重建收件箱，用于不活跃用户回归 |
| POST | `/admin/reset` | 清空全部时间线，便于反复实验 |
| POST | `/admin/clear-seen` | 清空某人的曝光记录，便于反复实验 |
| GET | `/healthz` | 健康检查 |

---

## 5. 几个刻意为之的设计

**扩散挂在审核通过上，不是发布上。** 审核未过的内容一旦扩散到几千万个收件箱，撤回的代价远大于晚推几秒。

**删除、下架、取关都靠读时过滤。** 回头去几千万个收件箱里逐条删除，成本高到不可接受，而且删不干净。[`Service.hydrate`](internal/feed/service.go) 在批量回查元数据时统一过滤。

**游标在过滤之前确定。** 这是个容易翻车的细节：如果先过滤再拿最后一条当游标，被过滤掉的内容会被永久跳过，用户下拉时会莫名其妙漏掉一段。测试 `TestTimelineFilterDeleted` 专门盯这个。

**批量写入不能用 `redis.Script.Run`。** 它的「EVALSHA 失败就回退 EVAL」是在拿到响应后判断的，而 pipeline 里的命令要等 `Exec` 才有响应，那时已经没有回退机会。所以 [`Timeline.pushPipeline`](internal/store/timeline.go) 自己管理脚本缓存，并在 `NOSCRIPT` 时重载重试一次。

**已读去重放在过滤之后、游标之前。** 曝光记录只影响「这一页展示什么」，不影响「下一页从哪开始」。反过来做的话，被去重挡掉的内容会把游标带偏，用户翻着翻着就漏内容了。另外 [`Service.markSeen`](internal/feed/service.go) 只记录**真正返回给用户**的条目，被下架过滤掉的不算曝光——否则内容恢复上架后用户永远看不到它。

**去重失败要能降级。** 曝光记录是锦上添花，Redis 抖一下不该让整个关注流 500。[`Service.filterSeen`](internal/feed/service.go) 出错时直接放行全部候选，最坏结果只是用户刷到重复内容。

**大 V 列表缓存要缓存空值。** 大部分用户一个大 V 都没关注，如果只在有结果时才回填缓存，这些用户每次读时间线都会穿透到 DB——恰恰是量最大的那批人打最多的库。[`CachedRelation`](internal/store/bigv_cache.go) 用一个哨兵成员把「确实没有」也缓存下来，并在关注/取关时主动失效。

**收件箱被淘汰怎么办。** Redis 配的是 `allkeys-lru`——时间线本就是可重建的缓存型数据，收件箱丢了可以靠发件箱加数据库回源重建，不像秒杀库存那样一丢就资损。这和 [seckill-demo](../seckill-demo/README.md) 里刻意用 `noeviction` 的选择正好相反，取舍依据是**数据丢了会不会造成不可逆后果**。

**扩散任务用任务表而不是 MQ。** 生产环境通常是「本地消息表 + MQ + 消费者」，这里用「任务表 + 轮询 worker」把同一套语义（幂等、重试、断点、死信）压缩成最小可运行形态，省掉一个中间件依赖。语义是一致的，换成 MQ 只是把 [`TaskRepo.Claim`](internal/store/task_repo.go) 换成消费回调。

---

## 6. 目录结构

```text
feed-demo/
├── cmd/
│   ├── server/        HTTP 服务装配与优雅关闭
│   └── seed/          造实验数据
├── internal/
│   ├── api/           HTTP 接口层(很薄, 只做参数解析与错误翻译)
│   ├── config/        分层配置: 环境变量 > 文件 > 默认值
│   ├── feed/          业务编排: 推拉分层、归并读取、扩散 worker
│   ├── idgen/         雪花 ID(压缩到 52 位, 保证 ZSET score 不丢精度)
│   ├── model/         跨层共享的领域实体
│   └── store/         存储层: Redis 时间线 + MySQL 关系链/视频/任务
├── config.yaml
├── docker-compose.yml
└── init.sql
```

### 6.1 文档章节 ↔ 代码对照

拿着[设计文档](../../short-video-platform.md)找实现时用这张表。反过来，每个文件的注释开头也标了它对应文档的哪一节，两个方向都能走通。

| 文档章节 | 讲的是什么 | 对应实现 |
|----------|-----------|----------|
| [§1.1 三种模型的本质区别](../../short-video-platform.md#11-三种模型的本质区别) | 推 / 拉 / 推拉结合 | [`Service.IsBigV`](internal/feed/service.go) 的阈值就是分界线 |
| [§1.2 为什么必须是推拉结合](../../short-video-platform.md#12-为什么必须是推拉结合) | 纯推死在大 V，纯拉死在读放大 | [`internal/feed`](internal/feed/service.go) 包注释；实验二、实验三可实测 |
| [§1.3 数据结构](../../short-video-platform.md#13-数据结构) | 收件箱与发件箱两个 ZSET | [`Timeline`](internal/store/timeline.go) |
| [§1.4 容量](../../short-video-platform.md#14-容量收件箱是最贵的一块) | 收件箱定长，翻深了回源 | [`Timeline`](internal/store/timeline.go) 的 `inboxMaxLen` + [`push.lua`](internal/store/lua/push.lua) 裁剪 |
| [§1.5 发布链路](../../short-video-platform.md#15-发布链路怎么保证扩散任务不丢) | 任务表、分批游标、断点、限速、幂等 | [`Service.Approve`](internal/feed/service.go)、[`Fanout`](internal/feed/fanout.go)、[`TaskRepo`](internal/store/task_repo.go)、[`RelationRepo.ListFansPage`](internal/store/relation_repo.go) |
| [§1.6 读取链路：两路归并](../../short-video-platform.md#16-读取链路两路归并) | 时序图全过程、游标翻页、已读去重 | [`Service.Timeline`](internal/feed/service.go)、[`CachedRelation`](internal/store/bigv_cache.go)、[`SeenStore`](internal/store/seen.go) |
| [§1.7 「及时」怎么保证](../../short-video-platform.md#17-及时到底怎么保证) | 数据可见 vs 用户被通知 | [`Service.FanoutProgress`](internal/feed/service.go) 可观测扩散耗时；长连接推红点未做 |
| [§1.8 容易翻车的边界情况](../../short-video-platform.md#18-容易翻车的边界情况) | 下架靠读时过滤、新关注要回补 | [`Service.TakeDown`](internal/feed/service.go)、[`Service.Follow`](internal/feed/service.go)、`TaskRepo.Fail` |
| [§1.9 表结构](../../short-video-platform.md#19-表结构) | 关注 / 粉丝 / 视频 / 任务四张表 | [`init.sql`](init.sql) |

---

## 7. 测试

```bash
go test ./...
```

不需要任何外部依赖：

- `internal/store` 用 [miniredis](https://github.com/alicebob/miniredis) 起内存 Redis，执行的是**真实的 Lua 脚本**
- `internal/feed` 用内存版假存储验证编排逻辑，并借它注入失败来测断点续传与重试耗尽

---

## 8. 这个 demo 没做的事

这些在 [short-video-platform.md](../../short-video-platform.md) 里有讨论，但为了控制篇幅没有实现：

| 缺失项 | 生产上怎么做 |
|--------|--------------|
| 长连接推红点 | WebSocket 网关推轻量信号，客户端再走拉取接口 |
| 收件箱分层存储 | Redis 存最近 100 条，更深的翻页走 KV / DB |
| 定时发布 | 延迟队列到点再触发扩散 |
| 关系链分库分表 | `t_follow` 与 `t_fan` 按各自的分片键拆开 |
| `fans_count` 热点行 | 拆独立计数表或 Redis 计数 + 定时回写 |
