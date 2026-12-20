# Redis 慢查询排查与监控指标

## 1. 适用场景

| 场景 | 说明 |
|------|------|
| 接口偶发超时 | Redis 耗时尖刺，需定位慢命令 |
| 上线后 QPS 跌 / 延迟涨 | 是否出现大 Key、热 Key、全量 KEYS |
| 容量规划 | 用命中率、内存、连接数做扩容依据 |
| 故障复盘 | 用 `SLOWLOG`、`INFO`、延迟监控还原现场 |

相关问题文档：[大 Key](bigkey.md)、[热 Key](hotkey.md)、[过期与淘汰](expire-eviction.md)。

## 2. 慢查询：`SLOWLOG`

### 2.1 原理

Redis 在**命令执行完成后**统计耗时，超过 `slowlog-log-slower-than`（微秒）的记入慢日志队列。

注意：

1. 记录的是**命令执行时间**，不含网络往返 RTT
2. 客户端超时 ≠ 一定有 slowlog（可能是网络或排队）
3. 队列长度有限，旧记录会被挤掉

### 2.2 配置

```bash
# 阈值：默认 10000 微秒 = 10ms；生产常调到 1000~5000（1~5ms）按业务定
CONFIG GET slowlog-log-slower-than
CONFIG SET slowlog-log-slower-than 5000

# 最多保留条数，默认 128，建议加大便于排查
CONFIG GET slowlog-max-len
CONFIG SET slowlog-max-len 1024
```

`redis.conf`：

```conf
slowlog-log-slower-than 5000
slowlog-max-len 1024
```

### 2.3 查看：[slowlogGet](#23-查看slowlogget)

调用链：延迟告警 → [slowlogGet](#23-查看slowlogget) → 识别命令与 key → 对照大 Key / 热 Key / 写法问题

```bash
# 最近 10 条
SLOWLOG GET 10

# 慢日志条数
SLOWLOG LEN

# 清空（排障后按需）
SLOWLOG RESET
```

返回字段含义（每条为数组）：

| 位置 | 含义 |
|------|------|
| 1 | 慢日志唯一 ID |
| 2 | 发生时间（Unix 秒） |
| 3 | 执行耗时（微秒） |
| 4 | 命令参数数组 |
| 5 | 客户端 IP:端口（较新版本） |
| 6 | 客户端名（若有 `CLIENT SETNAME`） |

### 2.4 示例：一次慢查排查

现象：下单接口 P99 从 20ms 升到 200ms。

```bash
SLOWLOG GET 5
```

示例输出解读：

```text
1) 1) (integer) 105
   2) (integer) 1710000000          # 时间
   3) (integer) 152000              # 152ms
   4) 1) "HGETALL"
      2) "user:profile:bundle"      # 可疑大 Hash
   5) "10.0.0.8:53421"
```

排查步骤：

```bash
# 1) 看 value 体积
MEMORY USAGE user:profile:bundle

# 2) 看 Hash 字段数
HLEN user:profile:bundle

# 3) 确认是否误用 HGETALL 拉全量
# 改造：只 HMGET 需要的 field，或拆 key
```

另一类常见慢命令：

```bash
# 严禁生产使用
KEYS order:*
# 应改为
SCAN 0 MATCH order:* COUNT 100
```

### 2.5 常见慢命令与处理

| 命令 / 模式 | 原因 | 处理 |
|-------------|------|------|
| `KEYS` | 全库扫描 | 改 `SCAN` |
| `HGETALL` / `SMEMBERS` 大集合 | 一次返回过大 | 分页、拆 key，见 [大 Key](bigkey.md) |
| `DEL` 大 Key | 同步释放内存 | 改 `UNLINK` |
| 复杂 Lua | 脚本内循环过多 | 缩短脚本、拆批 |
| `SUNION` 等大集合运算 | CPU 重 | 离线算 / 减小集合 |
| 频繁 `MONITOR` | 拖垮性能 | 禁止长期开 |

## 3. 延迟监控：`LATENCY`

延迟监控**默认是关闭的**（`latency-monitor-threshold` 默认为 0），不先打开的话 `LATENCY LATEST` 永远返回空数组，很容易误以为「系统没有延迟问题」。

```bash
# 第一步：开启，记录耗时 >= 100ms 的事件（阈值按业务定，单位毫秒）
CONFIG SET latency-monitor-threshold 100
# 持久化到配置文件
# latency-monitor-threshold 100

# 第二步：查看
LATENCY LATEST          # 各类事件的最近一次 / 最大耗时
LATENCY HISTORY command # 某类事件的历史采样（事件名，如 command、fork、expire-cycle）
LATENCY DOCTOR          # 汇总成文本诊断建议，排障时先看这个

# 排障结束后重置采样
LATENCY RESET
```

`LATENCY LATEST` 返回四元组：事件名、最近一次发生的时间戳、最近一次耗时（毫秒）、历史最大耗时（毫秒）。

常见事件名：

| 事件 | 含义 |
|------|------|
| `command` | 命令执行慢 |
| `fork` | fork 子进程慢，见 [持久化](persistence.md) |
| `expire-cycle` | 过期删除周期耗时长，见 [过期删除](expire-eviction.md) |
| `eviction-del` / `eviction-cycle` | 淘汰导致的延迟 |
| `aof-fsync-always` | `appendfsync always` 下的 fsync 阻塞 |

> 阈值别设太小：设成 1ms 会记录大量噪声，反而淹没真正的尖刺。一般取业务能容忍的 P99 上限。

也可在客户端做：

1. 记录每个 Redis 调用的耗时直方图
2. 区分「命令耗时」与「含网络的端到端耗时」

## 4. 核心监控指标

### 4.1 内存与容量

| 指标（`INFO MEMORY`） | 含义 | 告警思路 |
|----------------------|------|----------|
| `used_memory` | 已用内存 | 接近 `maxmemory` |
| `used_memory_rss` | OS 视角常驻 | 与 used 差距过大看碎片 |
| `mem_fragmentation_ratio` | 碎片率 = rss / used | **> 1.5**：碎片多，可开 `activedefrag yes`；**< 1**：更危险，说明部分内存已被换出到 **swap**，延迟会剧烈抖动，应立刻扩容或关 swap |
| `maxmemory` | 上限 | 必须配置，见 [淘汰策略](expire-eviction.md) |
| `evicted_keys`（STATS） | 淘汰次数 | 持续上涨 → 容量不足或热点写 |

```bash
INFO MEMORY
CONFIG GET maxmemory
```

### 4.2 命中与流量

| 指标（`INFO STATS`） | 含义 | 告警思路 |
|---------------------|------|----------|
| `keyspace_hits` / `misses` | 缓存命中 | 命中率过低查 TTL、穿透 |
| `instantaneous_ops_per_sec` | 瞬时 OPS | 突刺或跌零 |
| `total_commands_processed` | 累计命令 | 算 QPS |
| `rejected_connections` | 拒绝连接 | 连接打满 |
| `expired_keys` | 过期删除数 | 突刺可能雪崩 |
| `evicted_keys` | 淘汰数 | 内存压力 |

命中率估算：

```text
hit_rate = hits / (hits + misses)
```

### 4.3 复制与持久化

| 指标 | 含义 | 告警思路 |
|------|------|----------|
| `INFO REPLICATION` → `master_link_status` | 主从链路 | down 立刻告警 |
| `master_last_io_seconds_ago` | 主从 IO 间隔 | 持续增大=延迟 |
| `rdb_last_bgsave_status` | 最近 RDB | err 需查盘 |
| `aof_rewrite_in_progress` | AOF 重写中 | 伴随延迟升高属常见，需容量预留 |
| `latest_fork_usec` | fork 耗时 | 过大影响延迟，见 [持久化](persistence.md) |

### 4.4 客户端与阻塞

| 指标（`INFO CLIENTS` 等） | 含义 |
|--------------------------|------|
| `connected_clients` | 连接数 |
| `blocked_clients` | 阻塞中的客户端（`BLPOP`、`BZPOPMIN`、`XREADGROUP ... BLOCK` 等） |
| `client_recent_max_input_buf` | 输入缓冲异常增大需排查 |

```bash
INFO CLIENTS
CLIENT LIST
```

### 4.5 Cluster

| 指标 / 命令 | 含义 |
|-------------|------|
| `CLUSTER INFO` | `cluster_state`、槽是否完整 |
| 分节点 `INFO CPU` | 是否单节点热（热 Key） |
| 分节点内存 | 是否倾斜（大 Key） |

## 5. 排查流程图

```mermaid
flowchart TD
    A[延迟升高 / 超时] --> B{SLOWLOG 有新记录?}
    B -->|有| C[看命令与 key]
    C --> D{大 Key / KEYS / 重 Lua?}
    D -->|是| E[拆 key、SCAN、UNLINK、优化脚本]
    D -->|否| F[是否热 Key 打满单节点]
    F -->|是| G[见热 Key 文档]
    B -->|无| H{网络 / 连接 / 阻塞客户端}
    H --> I[查 CLIENT LIST、网卡、连接池]
    A --> J[同时看 INFO: 内存淘汰、命中率、主从、fork]
```

### 5.1 示例：综合排障清单

```bash
# 1. 慢日志
SLOWLOG GET 20

# 2. 内存与淘汰
INFO MEMORY
INFO STATS

# 3. 复制
INFO REPLICATION

# 4. 是否有大连接 / 阻塞
INFO CLIENTS

# 5. 延迟诊断
LATENCY DOCTOR

# 6. 可疑 key
MEMORY USAGE <key>
TYPE <key>
TTL <key>
```

## 6. 工程落地清单

| 项 | 建议 |
|----|------|
| 慢日志阈值 | 按 P99 目标设置（常见 1~10ms），`max-len` ≥ 512 |
| 指标采集 | Prometheus + redis_exporter（或云监控） |
| 必告警 | 内存使用率、主从断开、`evicted_keys` 速率、P99 延迟、命中率骤降 |
| 日志关联 | 客户端 `CLIENT SETNAME app=order-svc` 便于 slowlog 定位 |
| 变更校验 | 上线前后对比 OPS、P99、slowlog、命中率 |
| 禁止 | 生产 `KEYS`、`MONITOR` 常开、无确认的 `FLUSHALL` |

## 7. 最小巡检模板

```bash
#!/bin/bash
# 例行巡检（可挂到从库）
redis-cli SLOWLOG GET 5
redis-cli INFO MEMORY | egrep "used_memory_human|maxmemory_human|mem_fragmentation_ratio"
redis-cli INFO STATS | egrep "instantaneous_ops|keyspace_hits|keyspace_misses|evicted_keys|expired_keys"
redis-cli INFO REPLICATION | egrep "role|master_link_status|master_last_io"
```

命中率可用导出指标计算；发现异常再深入 [大 Key](bigkey.md) / [热 Key](hotkey.md)。

## 相关文档

| 文档 | 关系 |
|------|------|
| [大 Key](bigkey.md) | 慢命令最常见的根因 |
| [热 Key](hotkey.md) | QPS 倾斜、单分片 CPU 打满的定位 |
| [过期删除与内存淘汰](expire-eviction.md) | `evicted_keys`、`expired_keys` 异常的解读 |
| [持久化](persistence.md) | `latest_fork_usec`、AOF/RDB 相关指标 |
| [Stream 消息队列](stream-mq.md) | `pending`、`idle`、`lag` 等队列积压指标 |
| [故障排查思路](../troubleshooting.md) | 跨组件的整体排查流程 |
