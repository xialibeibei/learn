# 线上故障排查思路

面向「线上挂了 / 变慢 / 内存暴涨」时的**通用定位路径**。先止血、再定位、后复盘；不要一上来就瞎改配置或重启碰运气。

相关专题可交叉阅读：

| 方向 | 文档 |
|------|------|
| Go 内存 / GC | [go/memory.md](go/memory.md)、[go/gc.md](go/gc.md)、[go/escape_to_heap.md](go/escape_to_heap.md) |
| Go goroutine 泄漏 | [go/goroutine-leak.md](go/goroutine-leak.md) |
| Redis | [大 Key](redis/bigkey.md)、[热 Key](redis/hotkey.md)、[慢查询与监控](redis/slowlog-monitor.md)、[过期与淘汰](redis/expire-eviction.md) |
| MySQL | [explain](mysql/explain.md)、[索引](mysql/index_base.md) |
| ES | [深度分页](Elasticsearch/deep-pagination.md) |
| 一致性 | [distributed-consistency.md](distributed-consistency.md) |
| 秒杀 / 大促 | [flash-sale.md](flash-sale.md)（超卖、少卖、支付错账的定位与预案） |

---

## 1. 总原则

### 1.1 先定级，再动手

| 级别 | 表现 | 动作优先级 |
|------|------|------------|
| P0 | 核心链路不可用、资损、大面积超时 | **止血** > 定位（降级、限流、回滚、扩容） |
| P1 | 局部功能异常、错误率明显升高 | 边止血边定位 |
| P2 | 性能劣化、容量告警但业务可扛 | 系统排查，避免误操作 |

### 1.2 排查铁律

1. **先看变化**：最近发布、配置、流量、依赖、扩缩容、开关
2. **先看症状分层**：接入层 → 应用 → 中间件 → 数据库 → 机器 / 网络
3. **用数据说话**：指标、日志、链路、画像，不靠感觉
4. **一次只改一个变量**：避免「又扩容又回滚又改配置」导致无法归因
5. **保留现场**：堆转储、goroutine、慢日志、现场配置，再重启

### 1.3 标准闭环

```mermaid
flowchart TD
    A[发现故障] --> B[定级 + 止血]
    B --> C[划定爆炸半径]
    C --> D[时间线对齐：发布/流量/依赖]
    D --> E[分层定位]
    E --> F[验证假设]
    F --> G{已恢复?}
    G -->|否| E
    G -->|是| H[根因 + 复盘 + 防再发]
```

---

## 2. 通用定位框架（任何故障都适用）

### 2.1 四问

| 问题 | 目的 |
|------|------|
| **什么坏了？** | 错误率、超时、5xx、业务失败码、哪条 API |
| **从什么时候坏的？** | 对齐发布、流量尖刺、上游变更 |
| **影响多大？** | 用户比例、机房、租户、接口范围 |
| **还能不能手动复现？** | 单接口 curl、指定用户、压测流量 |

### 2.2 时间线对齐（最有效的一步）

把这些叠在同一时间轴上：

1. 应用发布 / 回滚记录
2. 配置中心、开关、DNS、证书变更
3. QPS / 错误率 / P99 延迟
4. CPU、内存、磁盘、网卡
5. DB / Redis / MQ / ES 的延迟与错误
6. 上游超时、下游熔断

多数故障在「变更后 0~30 分钟」能对上。

### 2.3 分层排查表

```text
客户端 / CDN / 网关
    ↓
负载均衡 / Ingress
    ↓
应用服务（进程、协程、连接池）
    ↓
缓存 / MQ / 搜索
    ↓
数据库
    ↓
宿主机 / 容器 / 网络 / 磁盘
```

每一层问三件事：**有没有错误？延迟有没有涨？资源有没有打满？**

---

## 3. 典型故障：接口超时 / 大面积 5xx

### 3.1 快速止血

| 手段 | 场景 |
|------|------|
| 回滚发布 | 变更后立刻炸 |
| 限流 / 降级 | 流量打满或下游扛不住 |
| 扩容 | CPU/连接数打满且确认是容量问题 |
| 熔断下游 | 某个依赖拖死线程/协程池 |
| 切换只读 / 备链路 | DB 主库或缓存挂了 |

### 3.2 定位路径

```mermaid
flowchart TD
    A[接口超时/5xx] --> B{网关是否已失败?}
    B -->|是| C[查网关/上游/证书/限流]
    B -->|否| D{应用错误率涨?}
    D -->|是| E[看应用日志 + Trace]
    D -->|否| F[可能是接入层或探活误判]
    E --> G{慢在哪一段?}
    G -->|自己算得慢| H[CPU剖析 / 锁 / GC]
    G -->|Redis慢| I[慢查询/热Key/大Key]
    G -->|DB慢| J[慢SQL/锁等待/连接打满]
    G -->|下游HTTP慢| K[下游状态/超时配置/重试风暴]
```

### 3.3 应用侧立刻看什么

| 项 | Linux / 容器常见命令或入口 |
|----|---------------------------|
| 进程是否还在 | `ps` / `kubectl get pod` |
| 端口与健康检查 | `curl localhost:port/health` |
| 最近日志 | 错误栈、超时关键字、`context deadline` |
| 链路 Trace | 哪一跳 span 变长 |
| 连接池 | DB/Redis/HTTP 池是否耗尽、等待队列是否堆高 |
| 线程/协程 | Java thread dump；Go `pprof/goroutine` |

Go 服务常用：

```bash
# 假设已暴露 pprof
curl -o cpu.pb.gz   "http://127.0.0.1:6060/debug/pprof/profile?seconds=30"
curl -o heap.pb.gz  "http://127.0.0.1:6060/debug/pprof/heap"
curl -o goroutine.txt "http://127.0.0.1:6060/debug/pprof/goroutine?debug=1"
```

详见 [go/memory.md](go/memory.md)、[go/gc.md](go/gc.md)、[go/goroutine-leak.md](go/goroutine-leak.md)。

### 3.4 依赖侧立刻看什么

| 组件 | 看什么 |
|------|--------|
| Redis | `SLOWLOG`、`INFO MEMORY`、命中率、`evicted_keys`、单节点 CPU，见 [slowlog-monitor](redis/slowlog-monitor.md) |
| MySQL | 慢查询、`SHOW PROCESSLIST`、锁等待、连接数、主从延迟 |
| ES | 慢查询、深度 `from`、堆内存、拒绝请求，见 [deep-pagination](Elasticsearch/deep-pagination.md) |
| MQ | 堆积、消费失败重试、磁盘 |

---

## 4. 典型故障：内存暴涨 / OOM

### 4.1 先分清「谁」在涨

| 对象 | 现象 | 优先方向 |
|------|------|----------|
| 应用进程 RSS/堆 | 进程内存曲线陡增、OOMKilled | 泄漏、缓存无限增长、大对象、goroutine/线程泄漏 |
| Redis | `used_memory` 涨、淘汰/写失败 | 大 Key、无 TTL、突发写入，见 [bigkey](redis/bigkey.md)、[expire-eviction](redis/expire-eviction.md) |
| MySQL | buffer pool / tmp / 连接 | 大结果集、临时表、连接泄漏 |
| 机器层面 | 多进程合计打满 | 谁 PID 最大：`ps` / `top` / cgroup |

### 4.2 应用内存暴涨排查

调用链：确认进程 RSS → 区分堆内/堆外 → dump/pprof → 定位分配点 → 修泄漏或限容

```mermaid
flowchart TD
    A[内存告警/OOM] --> B[确认 PID 与容器 limit]
    B --> C{堆内还是 RSS?}
    C -->|堆内涨| D[heap profile / MAT / pprof]
    C -->|堆内不涨 RSS 涨| E[堆外：直接缓冲/mmap/cgo/未释放的 native]
    D --> F{持续涨还是阶梯涨?}
    F -->|持续涨不回落| G[泄漏：缓存无上限、map 只增、协程泄漏]
    F -->|随流量涨、降流量回落| H[容量问题：该扩容或降缓存]
    F -->|周期性锯齿| I[看 GC；若每次抬高水位则疑似泄漏]
```

#### 常见根因清单

| 根因 | 特征 | 处理 |
|------|------|------|
| 本地缓存无上限 | 随 key 基数涨 | 加上限 + TTL（Caffeine/LRU） |
| 集合/map 只加不删 | 堆剖面同一业务对象占比极高 | 修生命周期、按请求分配勿放全局 |
| goroutine 泄漏 | goroutine 数持续升 | 查阻塞 channel、无超时的 HTTP/RPC，见 [goroutine-leak](go/goroutine-leak.md) |
| 读入超大响应/文件 | 偶发尖刺 | 限流、流式读、限制 body size |
| 查询一次性拉全表 | 伴随 DB/ES 慢 | 分页、`search_after`，见 ES/MySQL 文档 |
| 复用对象池不当 | 引用未清空导致「假泄漏」 | sync.Pool 使用规范 |

#### Go 示例动作

```bash
# 1) 看当前堆
go tool pprof -http=:8081 http://127.0.0.1:6060/debug/pprof/heap

# 2) 对比两份 heap（间隔 5~10 分钟）找持续增长类型
go tool pprof -base heap1.pb.gz heap2.pb.gz

# 3) 看是否 goroutine 泄漏
curl "http://127.0.0.1:6060/debug/pprof/goroutine?debug=1" | head -50
```

#### Java 示例动作

```bash
jmap -histo:live <pid> | head
jcmd <pid> GC.run_finalization
# 保留现场再分析
jmap -dump:format=b,file=heap.hprof <pid>
```

### 4.3 Redis 内存暴涨

| 步骤 | 动作 |
|------|------|
| 1 | `INFO MEMORY`、`CONFIG GET maxmemory*` |
| 2 | `redis-cli --bigkeys` / 热 Key 分析 |
| 3 | 查是否大量无 TTL key（`TTL` 抽查为 -1） |
| 4 | 看写入流量是否异常（被刷、任务空跑） |
| 5 | 确认淘汰策略是否生效，见 [expire-eviction](redis/expire-eviction.md) |

```bash
INFO MEMORY
INFO STATS
redis-cli --bigkeys
SLOWLOG GET 20
```

### 4.4 容器 OOMKilled 特别注意

1. 看 `kubectl describe pod` 的 `Last State: Reason: OOMKilled`
2. 区分 **limit 过小** vs **真泄漏**
3. Go 需同时看 `GOMEMLIMIT` / `GOGC` 与容器 limit 是否匹配
4. 不要只加 limit 不查根因

---

## 5. 典型故障：CPU 打满

| 可能原因 | 怎么验证 | 怎么处理 |
|----------|----------|----------|
| 热点死循环 / 正则灾难 | CPU profile 火焰图 | 修代码、加保护 |
| 流量暴增 | QPS 与 CPU 同比 | 扩容、限流 |
| 频繁 GC | GC 日志、`GC` CPU 占比高 | 降分配、修泄漏，见 [gc.md](go/gc.md) |
| 序列化/压缩过重 | profile 落在 json/压缩库 | 缓存、减字段、换协议 |
| Redis/DB 单线程热点 | 组件 CPU 单核打满 | 热 Key、慢 SQL 治理 |

```bash
top -Hp <pid>          # 看热点线程
perf top               # 或 pprof cpu
```

---

## 6. 典型故障：磁盘打满 / IO 高

| 方向 | 检查 |
|------|------|
| 日志暴增 | 错误刷屏、debug 日志上生产 |
| 临时文件 / 核心转储 | `/tmp`、`core`、未清理 dump |
| 数据库 / ES 数据目录 | 增长速率、副本数、merge |
| inode 耗尽 | `df -i`（大量小文件） |

```bash
df -h
df -i
du -xh /var/log | sort -h | tail
lsof | grep deleted    # 已删但未释放的文件句柄
```

止血：清理可删日志、扩容盘、先保证写入别把根分区写死。

---

## 7. 典型故障：网络与连接

| 现象 | 排查 |
|------|------|
| `connection reset` / timeout | 安全组、DNS、超时配置、对方重启 |
| 连接数打满 | `ss -s`、`netstat`、池最大值、泄漏未 close |
| 重试风暴 | 下游已慢，客户端无退避导致雪崩 |
| 偶发跨机房延迟 | 路由、带宽、丢包（`mtr`/`ping`） |

原则：**超时必须有；重试必须有限次 + 退避 + 幂等；池必须有上限。**

---

## 8. 按组件的「最小检查清单」

### 8.1 应用

- [ ] 最近是否发布 / 改配置
- [ ] 错误日志与 Trace 最慢 span
- [ ] CPU / 内存 / goroutine(线程) 曲线
- [ ] 连接池活跃数、等待数
- [ ] 是否有本地缓存、是否有界

### 8.2 Redis

- [ ] `PING`、主从/`CLUSTER INFO`
- [ ] `SLOWLOG`、大 Key、热 Key
- [ ] 内存与 `evicted_keys`
- [ ] 慢命令是否 `KEYS`/`HGETALL` 大对象

### 8.3 MySQL

- [ ] 连接数、慢 SQL、`PROCESSLIST`
- [ ] 锁等待、死锁日志
- [ ] 主从延迟、磁盘与 IO
- [ ] 是否突然全表扫描 / 索引失效

### 8.4 Elasticsearch

- [ ] 集群 health、拒绝请求
- [ ] 是否深度分页 `from` 很大
- [ ] 堆 GC、字段 data、写入暴增

### 8.5 机器 / K8s

- [ ] Node Ready、Pod 重启次数、OOMKilled
- [ ] CPU throttle、内存 limit
- [ ] 磁盘、inode
- [ ] 同一节点是否挤太多高负载 Pod

---

## 9. 假设验证模板（避免盲目改）

对每个怀疑写三行：

```text
假设：______________________________
若成立，应观察到：____________________
验证方法：____________________________
结果：成立 / 不成立
```

示例：

```text
假设：本次内存暴涨是本地缓存无上限导致
若成立：heap 中 com.xxx.CacheEntry 持续增长，且 key 基数与内存同比
验证：pprof/jmap 直方图 + 业务缓存监控
结果：成立 → 加最大条目与 TTL
```

---

## 10. 恢复后的复盘（必做）

| 项 | 内容 |
|----|------|
| 时间线 | 发现 → 止血 → 恢复 → 根因确认 |
| 根因 | 直接原因 + 诱发条件（流量、变更、配置） |
| 为何没更早发现 | 缺监控、缺告警、阈值不合理 |
| 动作 | 短期修复 / 长期治理 |
| 防再发 | 限流、容量水位、回归用例、演练 |

---

## 11. 速查：症状 → 优先看

| 症状 | 优先看 |
|------|--------|
| 突然全站 5xx | 发布回滚、依赖大盘、网关 |
| 单接口慢 | Trace、慢 SQL、Redis 慢日志 |
| 内存持续涨、重启后缓释再涨 | 泄漏（缓存/协程/连接） |
| 内存随高峰涨、低谷回落 | 容量与缓存策略 |
| Redis 内存满 / 写报 OOM | 大 Key、无 TTL、淘汰策略 |
| CPU 高、QPS 不高 | 死循环、锁竞争、正则、GC |
| 磁盘满 | 日志、binlog、ES、未清理 dump |
| 偶发超时 | 超时配置、GC 停顿、网络抖动、热点节点 |

---

## 12. 一页纸操作顺序（值班用）

1. **看大盘**：错误率、延迟、饱和度（RED/USE）
2. **对齐变更**：发布、配置、流量
3. **止血**：回滚 / 限流 / 降级 / 扩容（选代价最低且可逆的）
4. **定层**：网关 → 应用 → 中间件 → DB → 机器
5. **抓现场**：日志、Trace、profile、慢日志（重启前）
6. **验假设**：一次一个
7. **恢复确认**：核心链路探活 + 业务指标
8. **复盘建账**：根因、动作、防再发

> 排查的目标不是「看起来恢复了」，而是「知道为什么坏、为什么会好、下次如何自动挡住」。
