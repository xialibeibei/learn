# multi-cache-demo：多级缓存与层间一致性

配套文档：[多级缓存与分布式缓存](../../multi-level-cache.md)

一个可运行的「L1 进程内缓存 + L2 Redis + MySQL」三层缓存最小实现。重点不在业务，而在**层间一致性**——L1 在每个实例的进程内，没有任何天然同步机制，这才是多级缓存真正的难点。

本地缓存、并发回源合并、失效广播、墓碑全部自研，没有引入任何第三方缓存框架，目的是把这些机制里容易被忽略的细节显式写出来。

## 1. 它演示了什么

| 机制 | 实现位置 | 对应文档 |
|------|----------|----------|
| 分片 LRU + TTL 本地缓存 | [internal/localcache/cache.go](internal/localcache/cache.go) | §3.1 L1 本地缓存的实现要点 |
| 并发回源合并（自研 singleflight） | [internal/singleflight/group.go](internal/singleflight/group.go) | §3.1 回源并发合并 |
| 逐层读取与回填 | [internal/cache/multicache.go](internal/cache/multicache.go) | §3.2 / §3.3 读路径 |
| 写后失效：打墓碑 → 删两层 → 广播 | [internal/cache/multicache.go](internal/cache/multicache.go) | §3.4 写路径 |
| Redis Pub/Sub 失效广播（可换 MQ） | [internal/cache/broadcast.go](internal/cache/broadcast.go) | §4.3 手段一 / 手段二 |
| 墓碑抑制「慢回源写回旧值」 | [internal/localcache/tombstone.go](internal/localcache/tombstone.go) | §4.4 失效被回填覆盖 |
| 空值哨兵防穿透 | [internal/cache/multicache.go](internal/cache/multicache.go) | §6 工程落地清单 |
| L2 故障降级 + 回源限流 | [internal/cache/multicache.go](internal/cache/multicache.go) | §3.3 降级要限流 |
| 分层排查接口 | [internal/cache/inspect.go](internal/cache/inspect.go) | §6「按 key 查看各层当前值」 |

## 2. 分层结构

```text
HTTP 请求
   │
   ▼
L1 进程内缓存（分片 LRU + 秒级 TTL）      每个实例独立，这里是不一致的根源
   │ miss
   ▼
singleflight 合并（进程内同 key 只放行一个回源）
   │
   ▼
L2 Redis（分钟级 TTL + 随机抖动）          多实例共享
   │ miss
   ▼
MySQL                                     数据源
```

写路径：

```text
写 MySQL → 打墓碑 → 删 L1 → 删 L2 → Redis Pub/Sub 广播
                                          │
                    ┌─────────────────────┴─────────────────────┐
                    ▼                                           ▼
              实例 A 删本地 L1                            实例 B 删本地 L1
```

## 3. 快速开始

### 3.1 起依赖

```bash
cd demo/multi-cache-demo
docker compose up -d
```

端口与其他 demo 错开：MySQL `3313`、Redis `6384`。

### 3.2 起两个实例

层间一致性至少要两个实例才看得出来。需要 **Go 1.22+**（用到了 `http.ServeMux` 的方法路由与 `log/slog`）。

```bash
# 实例 1
go run ./cmd/server -config ./config.yaml

# 实例 2（换个窗口）
MC_SERVER_ADDR=:8084 MC_NODE_ID=node-2 go run ./cmd/server -config ./config.yaml
```

Windows PowerShell：

```powershell
$env:MC_SERVER_ADDR=":8084"; $env:MC_NODE_ID="node-2"; go run ./cmd/server -config ./config.yaml
```

### 3.3 冒烟

```bash
curl "http://localhost:8083/product?id=1"
curl "http://localhost:8083/cache/inspect?id=1"
curl "http://localhost:8083/stats"
```

## 4. 四个实验

下面每个实验的输出都是**真实跑出来的**，环境见 [§4.5 实验环境](#45-实验环境)，不是预期值。

### 实验一：L1 到底替 Redis 挡掉了多少

```bash
# 连续读 20 次
for i in $(seq 20); do curl -s "http://localhost:8083/product?id=1" > /dev/null; done
curl -s "http://localhost:8083/stats"
```

```text
l1Hit = 19    l2Hit = 0    dbLoad = 1    l1HitRate = 0.95
```

20 次读只有 1 次落到 DB，其余 19 次全被 L1 挡在进程内，**Redis 一次都没被访问**。

L1 TTL 是 3s，等 4s 再读一次：

```text
l1Hit = 19    l2Hit = 1    dbLoad = 1
```

L1 过期只多了一次 Redis 访问，**没有打到 DB**——这就是分层的价值：L1 的过期由 L2 承接，而不是层层击穿。

关掉 L1 做对照，再读 5 次：

```bash
curl -X POST "http://localhost:8083/switch?l1=false"
```

```text
l1Enabled = false    l1Hit = 19（不再增长）    l2Hit = 6    dbLoad = 1
```

5 次读全部变成 Redis 访问。按这个比例，L1 替 Redis 挡掉了约 95% 的 QPS——这也正是热 Key 场景引入 L1 的核心动因。

### 实验二：失效广播让另一个实例立刻收敛

```bash
# 两个实例都预热
curl -s "http://localhost:8083/product?id=1"
curl -s "http://localhost:8084/product?id=1"

# 在实例 1 上改数据
curl -X POST "http://localhost:8083/product" \
  -H 'Content-Type: application/json' \
  -d '{"id":1,"name":"机械键盘 104 键","priceCents":45900}'

# 立刻读实例 2（不做任何等待）
curl -s "http://localhost:8084/product?id=1"
curl -s "http://localhost:8084/stats"
```

```text
node-1 读到: 机械键盘 87 键
node-2 读到: 机械键盘 87 键
    ↓ 在 node-1 上写
node-2 立刻读到: 机械键盘 104 键   version=1
node-2 统计: invalidateRecv = 1    broadcastLagMs = 1
```

写完立刻读另一个实例就拿到了新值，一条失效广播的端到端延迟是 **1ms**。此时 node-2 的 `/cache/inspect` 三层完全对齐：

```json
{
  "l1": { "exists": true, "ttl": "2.965s", "value": "{...\"name\":\"机械键盘 104 键\",\"version\":1...}" },
  "l2": { "exists": true, "ttl": "10m14s", "value": "{...\"name\":\"机械键盘 104 键\",\"version\":1...}" },
  "db": { "exists": true, "value": "{...\"name\":\"机械键盘 104 键\",\"version\":1...}" },
  "tombstoneAgeMs": 44,
  "consistent": true
}
```

### 实验三：关掉广播，直接看到不一致窗口

```bash
# 把 L1 TTL 放大到 30s 重启实例 2，让窗口肉眼可见
MC_SERVER_ADDR=:8084 MC_NODE_ID=node-2 MC_L1_TTL=30s go run ./cmd/server -config ./config.yaml

curl -s "http://localhost:8084/product?id=1"          # 预热
curl -X POST "http://localhost:8083/switch?broadcast=false"

curl -X POST "http://localhost:8083/product" \
  -H 'Content-Type: application/json' \
  -d '{"id":1,"name":"关掉广播试试","priceCents":10000}'

curl -s "http://localhost:8084/cache/inspect?id=1"
```

实例 2 的分层视图（此刻正处在不一致窗口里）：

```json
{
  "l1": { "exists": true, "ttl": "29.944s", "value": "{...\"name\":\"机械键盘 87 键\",\"version\":0...}" },
  "l2": { "exists": false },
  "db": { "exists": true, "value": "{...\"name\":\"关掉广播试试\",\"version\":1...}" },
  "consistent": false,
  "note": "L1 与 DB 不一致(旧值)"
}
```

```text
node-1 读到: 关掉广播试试
node-2 读到: 机械键盘 87 键     <= 旧值，且会一直旧到 L1 TTL 到期
    ↓ 等 31s
node-2 读到: 关掉广播试试       <= 自动收敛，无需人工介入
```

注意 `l2` 已经是 `false`：**L2 被正确删掉了，脏的只有实例 2 进程内的那份 L1**。这就是「广播加速收敛、TTL 兜底」的分工——广播丢了不会留下永久脏数据，但没有广播时，不一致窗口就等于 L1 TTL。

### 实验四：慢回源、墓碑，以及墓碑窗口该设多大

这个时序在生产上偶发且极难复现，用 `MC_DB_LATENCY` 把回源放慢就能稳定造出来：

```text
T0     读 miss，从 DB 读到旧值，然后卡住 800ms 才返回
T0+200 写请求改 DB、删两层缓存、打墓碑
T0+800 读请求带着旧值回来准备回填      <- 墓碑要在这里拦住它
```

```bash
# 1) 先写一次，顺带清掉两层缓存
curl -X POST "http://localhost:8083/product" -H 'Content-Type: application/json' \
  -d '{"id":1,"name":"旧值","priceCents":10000}'

# 2) 发起一个慢读（会卡 800ms），放到后台
curl -s "http://localhost:8083/product?id=1" &

# 3) 在这 800ms 内改数据
sleep 0.2
curl -X POST "http://localhost:8083/product" -H 'Content-Type: application/json' \
  -d '{"id":1,"name":"新值","priceCents":20000}'

# 4) 等慢读返回后看统计与各层
wait
curl -s "http://localhost:8083/stats"
curl -s "http://localhost:8083/cache/inspect?id=1"
```

**A. 墓碑窗口 200ms < 回源耗时 800ms（反例）**

```bash
MC_DB_LATENCY=800ms MC_TOMBSTONE_WINDOW=200ms go run ./cmd/server -config ./config.yaml
```

```json
{
  "l1": { "exists": true, "ttl": "2.923s", "value": "{...\"name\":\"旧值\",\"version\":2...}" },
  "l2": { "exists": true, "ttl": "10m47s", "value": "{...\"name\":\"旧值\",\"version\":2...}" },
  "db": { "exists": true, "value": "{...\"name\":\"新值\",\"version\":3...}" },
  "consistent": false,
  "note": "L1 与 DB 不一致(旧值); L2 与 DB 不一致(旧值)"
}
```

`fillDropped = 0`，下一个用户读到的是**旧值**。慢回源返回时墓碑早已被当作过期清掉，旧值原封不动地写回了两层——**墓碑窗口短于回源耗时，墓碑就等于没设**。L1 里的旧值 3s 后会过期，但 L2 里那份要驻留将近 11 分钟。

**B. 墓碑窗口 2s > 回源耗时 800ms（正例）**

```bash
MC_DB_LATENCY=800ms MC_TOMBSTONE_WINDOW=2s go run ./cmd/server -config ./config.yaml
```

```json
{
  "l1": { "exists": false },
  "l2": { "exists": false },
  "db": { "exists": true, "value": "{...\"name\":\"新值\",\"version\":5...}" },
  "tombstoneAgeMs": 1453,
  "consistent": true
}
```

`fillDropped = 1`，下一个用户读到的是**新值**。慢读请求自己拿到的仍然是旧值（它在写发生之前就开始读了，这可以接受），但这个旧值被墓碑挡在了缓存之外。

**结论：`tombstoneWindow` 必须按回源耗时的 p99 来定，而不是拍一个「几百毫秒」。** 窗口开大的代价只是多几次回源，窗口开小的代价是旧值驻留一整个 L2 TTL——两者不对等，应当宁大勿小。为此启动时会做一次自检，窗口不足会直接告警：

```text
level=WARN msg="墓碑窗口不足以覆盖回源耗时, 慢回源的旧值会绕过墓碑写回缓存"
          node=node-1 tombstoneWindow=200ms dbLatency=800ms
```

### 4.5 实验环境

以上输出来自一台 Ubuntu 22.04（x86_64，Docker 20.10.17 + Compose v2.6.0）上的真实运行：MySQL 8.0.29 与 Redis 7.2 由 `docker compose` 拉起，两个实例分别监听 `:8083` 与 `:8084`，全程无 ERROR 日志。

需要注意宿主机的 Go 版本：本 demo 用到了 `log/slog`、`context.WithoutCancel` 与 `http.ServeMux` 的方法路由（`GET /product` 这种写法），**至少需要 Go 1.22**。上述服务器自带的是 Go 1.18，编译不过，实测采用的是本地交叉编译再上传二进制的方式：

```bash
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -o bin/server ./cmd/server
```

## 5. 接口

| 方法 | 路径 | 说明 |
|------|------|------|
| GET | `/product?id=1` | 读商品，走完整多级缓存读路径 |
| POST | `/product` | 更新商品，写库后失效缓存并广播 |
| GET | `/cache/inspect?id=1` | **分层排查**：三层当前值、剩余 TTL、墓碑状态、一致性判定 |
| GET | `/stats` | 分层命中率、墓碑拦截、广播收发、降级计数 |
| POST | `/cache/purge` | 清空本实例 L1，模拟实例重启 |
| POST | `/switch?l1=&broadcast=` | 运行时开关，做对照实验 |
| GET | `/healthz` | 健康检查 |

`/cache/inspect` 会绕过缓存直连 DB，生产环境必须鉴权 + 限流。

## 6. 关键实现说明

### 6.1 读路径：Get

调用链：[Get](internal/cache/multicache.go) → [loadAndFill](internal/cache/multicache.go) → [loadDegraded](internal/cache/multicache.go)（仅 L2 故障时）→ [fill](internal/cache/multicache.go)

三个容易踩的点：

| 点 | 说明 |
|----|------|
| singleflight 与 context | 合并回源时用了 `context.WithoutCancel`。否则第一个请求超时取消后，挂在它身上的其他请求会跟着一起失败 |
| 回源票据要在回源**之前**取 | 墓碑判定依赖「回源开始时刻」，取晚了就失去意义 |
| L2 故障必须限流 | L1 挡不住的流量会全部落到 DB，超出并发上限直接返回 `ErrDegradeBusy` 快速失败，而不是排队等死 |

### 6.2 写路径：Invalidate

调用链：[Service.Update](internal/product/service.go) → [Invalidate](internal/cache/multicache.go) → [Tombstone.Mark](internal/localcache/tombstone.go) → 删 L1 → 删 L2 → [Publish](internal/cache/broadcast.go)

顺序是刻意的：**先打墓碑再删缓存**。反过来的话，「删除」与「打墓碑」之间到达的回填会漏网。

### 6.3 墓碑用逻辑时钟而不是 time.Now

[Tombstone](internal/localcache/tombstone.go) 判定的是「失效」与「回源开始」的**先后**，不是真实时间。最初用 `time.Now()` 实现，结果在 Windows 上被单元测试直接抓到：该环境下 `time.Now()` 的分辨率不足以区分「失效」与「紧随其后的读」，两者落在同一时间戳上，保守判定把大量**正常回填**也拦掉了，表现为缓存莫名其妙填不进去。

换成一个单调递增的计数器后先后关系变得精确，而且比取时间还便宜。墙上时间只保留给「墓碑该留多久」这种粗粒度判断。

### 6.4 墓碑窗口必须覆盖回源耗时

墓碑只保留一个短窗口，过期即失效——否则它会变成一个只增不减的 map。但窗口一旦短于回源耗时，慢回源返回时墓碑已经被当作过期清掉，旧值照样写回缓存，墓碑等于没设。[实验四](#实验四慢回源墓碑以及墓碑窗口该设多大)把这个失败态跑了出来。

这个坑在单元测试里发现不了：测试里回源是瞬间返回的，`window` 取多少都够用。它只在「回源真的慢」的时候才会现形，而这恰恰就是墓碑唯一有用的场景。因此 [main.go](cmd/server/main.go) 在启动时会做一次自检，窗口不足以覆盖已知的回源耗时就直接告警。

### 6.5 慢回源的模拟必须注入在「读到行之后」

[ProductRepo.GetByID](internal/store/product_repo.go) 的模拟延迟放在 `QueryRow` **之后**，这个顺序不是随意的：

一条真正的慢查询是「在 T0 读到当时的数据、在 T0+N 才把结果返回给调用方」，旧值正是这样被带出生产事故的。如果把 `sleep` 放在查询之前，查询实际发生在 T0+N，读到的必然是最新数据——**那个时序坑根本造不出来**，实验会「通过」，但验证的是一个不存在的场景。最初的实现正是把 `sleep` 写在了前面，在真机上跑实验四时，慢读返回的居然是新值，才发现这个问题。

### 6.6 init.sql 必须显式 SET NAMES utf8mb4

[init.sql](init.sql) 第一行是 `SET NAMES utf8mb4;`，少了它就会踩一个很典型的编码坑：

MySQL 官方镜像的容器里没有设置 `LANG`，entrypoint 执行初始化脚本时 `mysql` 客户端会按 locale 推断出 `latin1`，于是脚本里的中文被当成 latin1 读进来、再按 utf8mb4 存下去，库里留下的是双重编码的字节（`人体工学椅` 存成 32 字节 / 15 字符，而正确的是 15 字节 / 5 字符）。

阴险的地方在于：用同一个 latin1 客户端 `SELECT` 出来看**完全正常**，只有 Go 驱动（DSN 里 `charset=utf8mb4`）读出来是乱码。排查时极易误判成应用层的序列化问题。验证方式是看存储字节而不是看显示结果：

```sql
SELECT hex(name), length(name), char_length(name) FROM products WHERE id = 2;
```

### 6.7 只删不更新

写路径只删除缓存、不更新缓存。写写并发下「写 DB」与「更新缓存」的顺序可能倒挂，用更新的方式会在缓存里留下旧值；而删除天然幂等，重复执行没有副作用。完整推演见 [数据库和缓存双写一致性](../../redis/cache-db-consistency.md)。

## 7. 配置旋钮

全部配置见 [config.yaml](config.yaml)，加载优先级：环境变量 > 配置文件 > 内置默认值。

| 旋钮 | 环境变量 | 作用 |
|------|----------|------|
| `cache.l1Enabled` | `MC_L1_ENABLED` | 关掉即退化成单层 Redis 缓存 |
| `cache.l1TTL` | `MC_L1_TTL` | 层间不一致窗口的下界，调大可肉眼观察 |
| `cache.broadcastEnabled` | `MC_BROADCAST_ENABLED` | 关掉即只靠 TTL 被动收敛 |
| `cache.tombstoneWindow` | `MC_TOMBSTONE_WINDOW` | 墓碑保留时长，**必须覆盖回源耗时的 p99**，否则形同虚设 |
| `cache.degradeMaxConcurrency` | - | L2 故障时允许直连 DB 的并发上限 |
| `demo.dbLatency` | `MC_DB_LATENCY` | 人为放慢回源，复现慢回源时序问题 |

配置校验本身就是文档结论的落地：`l1TTL >= l2TTL`、`nullTTL > l2TTL`、`l1MaxEntries <= 0`、`degradeMaxConcurrency <= 0` 都会在**启动期**直接报错，而不是等上线后变成一致性事故。

## 8. 测试

全部测试不依赖 MySQL、Redis 或 Docker：L2 用 miniredis，DB 用内存假仓储，仓储层用手写的假 `database/sql` 驱动。

```bash
go test ./...                                  # 全部（59 个用例）
go test ./internal/cache/... -run Consistency  # 层间一致性专项
go test -race ./...                            # 需要本机有 gcc
```

| 测试文件 | 覆盖 |
|----------|------|
| [internal/localcache/cache_test.go](internal/localcache/cache_test.go) | LRU 淘汰、TTL 过期、Peek 只读语义、Sweep、并发安全 |
| [internal/localcache/tombstone_test.go](internal/localcache/tombstone_test.go) | 逻辑时钟、失效与回填的先后判定、墓碑过期 |
| [internal/singleflight/group_test.go](internal/singleflight/group_test.go) | 并发合并、错误传播、Forget、panic 兜底 |
| [internal/cache/multicache_test.go](internal/cache/multicache_test.go) | 读路径各分支、空值防穿透、降级限流、参数校验、排查接口 |
| [internal/cache/consistency_test.go](internal/cache/consistency_test.go) | **跨实例广播失效、无广播时的 TTL 收敛、墓碑拦截旧值回填、墓碑窗口不足的失败态** |
| [internal/store/product_repo_test.go](internal/store/product_repo_test.go) | **模拟延迟的注入位置**、`ErrNotFound` 映射、更新影响行数为 0 的存在性复核 |
| [internal/store/initsql_test.go](internal/store/initsql_test.go) | `init.sql` 必须声明 `SET NAMES utf8mb4`（编码坑的回归防护） |
| [internal/config/config_test.go](internal/config/config_test.go) | 三层优先级、非法时长被忽略、启动期硬约束、DSN 脱敏 |
| [internal/api/handler_test.go](internal/api/handler_test.go) | httptest 起真实 HTTP 服务，跑通读写与排查全链路 |

`consistency_test.go` 里用同一个 miniredis + 同一个进程内广播器模拟两个 Pod，并用可编排的 hook 把「写失效」精确插进「慢回源」中间——这个时序在真实系统里是偶发的，不能稳定复现就没法验证墓碑是否有效。

### 8.1 两个专门防「假通过」的用例

上面标粗的两个用例针对的是同一类问题：**断言全绿，但验证的是一个不存在的场景**。这种错误比断言失败危险得多，因为它会让人相信一个假结论。

| 用例 | 它守住的东西 |
|------|--------------|
| `TestProductRepoLatencyAppliedAfterRowIsRead` | 模拟延迟必须注入在读到行**之后**。放到查询之前，实验四的目标时序就永远造不出来（[§6.5](#65-慢回源的模拟必须注入在读到行之后)）。用假驱动记录「查询真正发生的时刻」，若它晚于延迟的一半即判定失败 |
| `TestConsistencyTombstoneWindowTooShortLetsStaleFillThrough` | 墓碑窗口与回源耗时的相对关系。两个子用例只差一个窗口值（20ms / 500ms）却得出相反结果，把「窗口不足 = 墓碑形同虚设」这个失败态固定下来（[§6.4](#64-墓碑窗口必须覆盖回源耗时)） |

前者的验证方式是**反向确认**：把 `sleep` 挪回查询之前，用例会以「查询在 300.6ms 后才发生，说明模拟延迟被注入在了查询之前」失败——一个只在正确实现下才通过的断言，才算真的守住了行为。

这两个用例都带时间断言，而本 demo 已经有过一次「换个操作系统就翻车」的经历（[§6.3](#63-墓碑用逻辑时钟而不是-timenow)），所以除了 Windows 本地，整套用例也在 [§4.5](#45-实验环境) 那台 Linux 上跑过一遍（`go test -c` 交叉编译出测试二进制再上传执行），六个包全部通过。

## 9. 与生产实现的差距

| 简化 | 生产该怎么做 |
|------|--------------|
| 失效广播用 Redis Pub/Sub | 对可靠性要求高时换成 MQ 广播消费（每实例一个 consumer group）；[Broadcaster](internal/cache/broadcast.go) 已抽成接口，替换不影响上层 |
| 删缓存失败只记日志 | 投递补偿消息重试，或用 Canal 订阅 binlog 兜底 |
| 单机 Redis | Cluster 部署时注意跨 slot 限制，并开启 `shardedPubSub` 避免广播放大 |
| 没有接入层缓存 | 静态化程度高的接口可以再往上加 Nginx/OpenResty 与 CDN |
| 统计只在内存里 | 接 Prometheus，分层命中率、失效积压、L1 内存占用都要有告警 |

## 10. 相关文档

| 文档 | 关系 |
|------|------|
| [多级缓存与分布式缓存](../../multi-level-cache.md) | 本 demo 的配套设计文档 |
| [数据库和缓存双写一致性](../../redis/cache-db-consistency.md) | L2 与 DB 的更新策略推演 |
| [缓存穿透、击穿、雪崩](../../redis/cache-avalanche.md) | 空值缓存、并发回源合并、TTL 抖动的由来 |
| [热 Key 问题](../../redis/hotkey.md) | 引入 L1 最主要的动因 |
| [限流](../../redis/rate-limit.md) | 降级回源限流的完整算法 |
