# 基于 binlog 的 MySQL → Elasticsearch 实时同步

用 **Debezium 监听 MySQL binlog**，把增量变更投递到 Kafka，再由 Logstash 消费并写入 Elasticsearch。

与 [demo3](../demo3/README.md) 的定时轮询方案形成对照：demo3 靠 Logstash JDBC 插件按 cron 反复查库，本 demo 是真正的 CDC（Change Data Capture）。

## 目录

- [方案对比：为什么用 binlog](#方案对比为什么用-binlog)
- [架构与数据流](#架构与数据流)
- [目录结构](#目录结构)
- [快速开始](#快速开始)
- [关键配置说明](#关键配置说明)
- [手工验证](#手工验证)
- [常见问题](#常见问题)
- [生产化待办](#生产化待办)

## 方案对比：为什么用 binlog

| 维度 | 定时轮询（[demo3](../demo3/README.md)） | binlog CDC（本 demo） |
|------|------------------------------|----------------------|
| 实时性 | 取决于 cron 周期，秒级到分钟级 | 亚秒级 |
| 数据库压力 | 每个周期都要扫表，表大时明显 | 只读 binlog，几乎不影响主库 |
| **能否感知 DELETE** | **不能**，删掉的行查不出来，ES 里会残留脏数据 | 能，`op=d` 事件带 `before` |
| 能否感知中间态 | 不能，两次轮询之间的多次修改只看到最后一次 | 能，每次变更都是一条事件 |
| 依赖 | 只要能连库 | 需要主库开 ROW 格式 binlog、给复制权限 |
| 组件复杂度 | 低（1 个 Logstash） | 高（Kafka + Connect + Logstash） |

一句话：**能接受分钟级延迟且表里的数据只增不删，用轮询就够；要实时、要能同步删除，必须走 binlog。**

## 架构与数据流

```
┌─────────┐  binlog   ┌──────────────────┐  CDC 事件  ┌─────────┐
│  MySQL  │ ────────► │ Kafka Connect    │ ─────────► │  Kafka  │
│ (ROW)   │           │ + Debezium MySQL │            │ (KRaft) │
└─────────┘           └──────────────────┘            └────┬────┘
                                                           │ 消费
                                                           ▼
                      ┌───────────────┐   bulk    ┌───────────────┐
                      │    Kibana     │ ◄──────── │ Elasticsearch │ ◄─── Logstash
                      │  (可视化查询)  │           │  index=product │
                      └───────────────┘           └───────────────┘
```

Kafka topic 命名规则是 `{topic.prefix}.{库名}.{表名}`，本例即 `dbserver1.app_db.t_product`。

> **为什么中间要过一层 Kafka？**
> Debezium 的标准形态就是 Kafka Connect 的 source connector，必须有 Kafka 承接。
> 好处是变更事件被持久化，ES 挂掉重启后 Logstash 能从 offset 继续消费，不会丢数据；
> 也方便后续再挂其他消费者（比如同时写一份到数仓）。
> 想省掉 Kafka 只能换技术栈（Flink CDC、Debezium Embedded 等），不在本 demo 范围内。

## 目录结构

| 文件 | 作用 |
|------|------|
| [docker-compose.yml](./docker-compose.yml) | 6 个服务：mysql / kafka / connect / es / kibana / logstash |
| [init.sql](./init.sql) | 建库建表 + 初始数据 + Debezium 账号授权，容器首启自动执行 |
| [connector-mysql.json](./connector-mysql.json) | Debezium MySQL connector 配置，通过 Connect REST API 注册 |
| [logstash.conf](./logstash.conf) | 消费 Kafka、拆开 Debezium 信封、写入 ES |
| [es-index-template.json](./es-index-template.json) | ES 索引模板（settings + mappings） |
| [rebuild.sh](./rebuild.sh) | 一键重建：清理 → 启动 → 建模板 → 注册 connector |
| [clear.sh](./clear.sh) | 停止容器并删除数据卷 |
| [verify.sh](./verify.sh) | 端到端验证：在 MySQL 增/改/删，再去 ES 查 |

## 快速开始

### 前置要求

- Docker 与 docker-compose，宿主机可用内存建议 ≥ 4G（6 个容器，ES 与 Kafka 都吃内存）
- 宿主机有 `curl`
- Linux 下 `vm.max_map_count >= 262144`（`rebuild.sh` 会自动设置）

### 一键启动

```bash
cd Elasticsearch/binlog-sync
sh rebuild.sh
```

脚本按顺序做四件事，**顺序不能颠倒**：

1. `docker-compose up -d` 拉起全部服务
2. 等 ES 健康后创建索引模板
3. 等 Connect 就绪后注册 Debezium connector
4. 打印 connector 状态

> 第 2 步必须在第 3 步之前：注册 connector 之前 Kafka 里没有数据，Logstash 就不会写 ES，
> 也就不会用动态映射抢先把 `product` 索引建出来。索引模板只在**索引创建那一刻**生效，
> 一旦索引先被建好，后补模板是不会追溯生效的。

### 端口

| 服务 | 宿主机端口 | 容器内端口 | 说明 |
|------|-----------|-----------|------|
| MySQL | 13308 | 3306 | `root/123456`、`app/app` |
| Kafka | 19092 | 19092（EXTERNAL listener） | 容器之间走 `kafka:9092`，不经过这个端口 |
| Kafka Connect | 18083 | 8083 | REST API |
| Elasticsearch | 19200 | 9200 | 未开鉴权 |
| Kibana | 15601 | 5601 | |
| Logstash | 19600 | 9600 | 监控 API |

宿主机端口统一放在 1xxxx 段，一是避开 demo1~demo4（它们用 3307 / 9201 / 9202 / 5602 / 5603），
二是避开这些组件的默认端口，免得和机器上别人跑的 MySQL / ES / Kafka 撞车。

> **改端口时有三处要一起改**，漏掉任何一处都会出问题：
>
> 1. [docker-compose.yml](./docker-compose.yml) 的 `ports` 映射
> 2. [rebuild.sh](./rebuild.sh) 的 `ES_PORT` / `CONNECT_PORT`、[verify.sh](./verify.sh) 的 `ES_PORT`
> 3. 本 README 的端口表与下面的示例命令
>
> 典型症状：只改了 compose，`rebuild.sh` 会卡在 `waiting for elasticsearch` 直到超时退出，
> 索引模板和 connector 都没建出来，ES 里连 `product` 索引都看不到。
>
> Kafka 稍微特殊：宿主机客户端要连 19092，必须同时有 `EXTERNAL` listener 且
> `advertised.listeners` 写宿主机可达的地址。远程机器访问时要指定服务器 IP：
> `KAFKA_ADVERTISED_HOST=10.160.22.80 docker-compose up -d`。

### 验证同步

```bash
sh verify.sh
```

也可以手工看：

```bash
# ES 文档数, 初始应为 6
curl -s 'localhost:19200/product/_count?pretty'

# 看一条完整文档
curl -s 'localhost:19200/product/_doc/1?pretty'

# 看 Kafka 里的原始 CDC 事件
docker-compose exec kafka /kafka/bin/kafka-console-consumer.sh \
  --bootstrap-server kafka:9092 \
  --topic dbserver1.app_db.t_product \
  --from-beginning
```

### 清理

```bash
sh clear.sh
```

## 关键配置说明

### 1. MySQL 必须开 ROW 格式 binlog

```yaml
command:
  - --server-id=1
  - --log-bin=mysql-bin
  - --binlog-format=ROW      # Debezium 只能解析 ROW
  - --binlog-row-image=FULL  # 保证 UPDATE/DELETE 带上全部列
```

`binlog-row-image` 若用默认的 `MINIMAL`，UPDATE 事件的 `before` 只有被改动的列，
DELETE 事件的 `before` 只有主键，下游想拿旧值做对比就没戏了。

`server-id` 与 connector 里的 `database.server.id` 是**两个不同的东西**：前者是 MySQL 主库自身的编号，
后者是 Debezium 伪装成从库时用的编号，两者不能重复，多个 Debezium 实例之间也不能重复。

### 2. Debezium 账号权限

见 [init.sql](./init.sql)，核心是 `REPLICATION SLAVE`（拉 binlog）和 `REPLICATION CLIENT`（查主库状态）：

```sql
GRANT SELECT, RELOAD, SHOW DATABASES, REPLICATION SLAVE, REPLICATION CLIENT, LOCK TABLES
  ON *.* TO 'debezium'@'%';
```

### 3. connector 里几个容易踩坑的选项

| 配置 | 取值 | 为什么这么设 |
|------|------|-------------|
| `value.converter.schemas.enable` | `false` | 不加这个，每条消息会带上一大坨 schema 描述，Logstash 侧还得再剥一层 |
| `decimal.handling.mode` | `double` | 默认 `precise` 会把 DECIMAL 编码成 **base64 字符串**，ES 里就成了乱码 |
| `time.precision.mode` | `connect` | 让 DATETIME 变成 epoch 毫秒，配合模板里的 `epoch_millis` 格式可直接被识别为 date |
| `tombstones.on.delete` | `false` | 默认删除后会额外发一条 value 为 null 的墓碑消息，Logstash 的 json codec 解析会报错 |
| `snapshot.mode` | `initial` | 首次启动先做全量快照（`op=r`），之后转增量。已有存量数据必须这么做 |

### 4. Logstash 如何拆 Debezium 信封

Debezium 的消息不是一行数据，而是一个信封：

```json
{
  "before": null,
  "after": { "id": 1, "sku": "SKU-1001", "price": 399.0, "...": "..." },
  "source": { "file": "mysql-bin.000003", "pos": 1234, "...": "..." },
  "op": "c",
  "ts_ms": 1710000000000
}
```

`op` 的四种取值决定了写 ES 的动作：

| op | 含义 | ES 动作 | 主键取自 |
|----|------|---------|---------|
| `r` | 全量快照读 | index（覆盖写） | `after.id` |
| `c` | INSERT | index | `after.id` |
| `u` | UPDATE | index | `after.id` |
| `d` | DELETE | **delete** | `before.id` |

[logstash.conf](./logstash.conf) 里用 `ruby` filter 把 `after` 摊平到文档根，
并统一用主键作为 ES 的 `_id`——这是保证幂等的关键：同一行改十次，ES 里始终只有一个文档被反复覆盖，
消息重复消费也不会写出重复数据。

### 5. 索引模板

[es-index-template.json](./es-index-template.json) 里刻意用了 `"dynamic": "strict"`：
一旦上游多出没在 mapping 里声明的字段，写入会直接报错而不是被悄悄动态映射掉。
demo 里这样更容易暴露问题；生产上如果表结构经常加列，可以换成 `false`（存 `_source` 但不索引）。

`number_of_replicas` 设为 0，因为是单节点，留着副本集群健康度会一直是 yellow。

## 手工验证

```bash
# 进 MySQL
docker-compose exec mysql mysql -uroot -p123456 app_db

# 改点东西
UPDATE t_product SET price = 299.00 WHERE sku = 'SKU-1001';
DELETE FROM t_product WHERE sku = 'SKU-1006';
INSERT INTO t_product (sku, name, category, price, stock)
VALUES ('SKU-3001', '桌面音箱', 'audio', 259.00, 30);
```

几秒后查 ES：

```bash
curl -s 'localhost:19200/product/_search?pretty' -H 'Content-Type: application/json' -d '{
  "query": { "match": { "name": "音箱" } }
}'
```

也可以直接看 Logstash 的实时输出（配置里开了 `stdout`）：

```bash
docker-compose logs -f logstash
```

## 常见问题

### 1. connector 注册成功但状态是 FAILED

```bash
curl -s localhost:18083/connectors/app-db-connector/status | python -m json.tool
```

看 `trace` 字段。最常见的两类：

| 报错关键字 | 原因 | 处理 |
|-----------|------|------|
| `Access denied` / `command denied` | Debezium 账号权限不够 | 检查 `REPLICATION SLAVE`、`REPLICATION CLIENT` 是否授予 |
| `Public Key Retrieval is not allowed` | 账号用了 `caching_sha2_password` 且连接未加密 | 本 demo 已用 `mysql_native_password` 规避；若换了 MySQL 8.4+（已移除该插件），需改用 SSL 或加 `database.allowPublicKeyRetrieval=true` |

### 2. ES 里没有 product 索引

按顺序排查：

```bash
# a. Kafka 里有没有事件
docker-compose exec kafka /kafka/bin/kafka-topics.sh --bootstrap-server kafka:9092 --list
# b. connector 状态
curl -s localhost:18083/connectors/app-db-connector/status
# c. Logstash 有没有报错
docker-compose logs --tail=100 logstash
```

如果 Kafka 里有 topic 但 ES 没数据，基本是 Logstash 的问题。最典型的一种见下面第 3 条。

### 3. Kafka 里有数据，Logstash 却一直不消费

日志里能看到 consumer 成功加入了消费组，但分区列表是空的：

```
[Consumer clientId=logstash-0, groupId=logstash-es-sync] Adding newly assigned partitions:
```

原因是 [logstash.conf](./logstash.conf) 用 `topics_pattern` 做正则订阅，
而正则订阅只在 **consumer 刷新 metadata 的那一刻**才会发现新 topic。
本 demo 的启动顺序是「先起 Logstash，后注册 connector」，
Logstash 加入消费组时 `dbserver1.app_db.t_product` 还不存在，
用插件默认的 `metadata_max_age_ms=500000` 就得等最长 8 分钟才开始消费。

配置里已经把它调成 10 秒：

```ruby
metadata_max_age_ms => "10000"
```

改成 `topics => ["dbserver1.app_db.t_product"]` 写死 topic 名也能规避，
代价是每加一张表都要改配置。

### 4. product 索引建出来了，但一条文档都没有

Logstash 日志里是清一色的 400：

```
Could not index event to Elasticsearch. {:status=>400, ...
"error"=>{"type"=>"strict_dynamic_mapping_exception",
          "reason"=>"mapping set to strict, dynamic introduction of [ts_ns] within [_doc] is not allowed"}}
```

索引模板用了 `"dynamic": "strict"`，只要文档里出现 mapping 没声明的字段就整条被拒。
Debezium **2.7 起**在信封里除了 `ts_ms` 还多了 `ts_us` / `ts_ns` 两个字段，
[logstash.conf](./logstash.conf) 的 `remove_field` 必须把三个一起删掉：

```ruby
remove_field => [
  "before", "after", "source", "op",
  "ts_ms", "ts_us", "ts_ns",
  "transaction", "@version", "event"
]
```

排查同类问题的通用手法：看报错里的字段名，要么在 `remove_field` 里删掉，
要么在 [es-index-template.json](./es-index-template.json) 里补上 mapping。
注意索引一旦建出来，改模板不会追溯生效，得 `sh rebuild.sh` 重来。

### 5. 字段写进 ES 后变成了乱码字符串

DECIMAL 类型没设 `decimal.handling.mode=double`，Debezium 默认按 `precise` 编码成 base64。
改配置后需要**删掉 connector 重新注册**（配置变更不会自动重放历史数据）：

```bash
curl -X DELETE localhost:18083/connectors/app-db-connector
sh rebuild.sh
```

### 6. 重启后没有重新做全量快照

Debezium 把 binlog 位点存在 Kafka 的 `connect_offsets` topic 里，只要位点还在就只做增量。
想强制重新全量，用 `clear.sh`（带 `-v` 删卷）彻底重来。

### 7. 删除文档时 Logstash 日志里出现 404

删除一个 ES 中本就不存在的文档会返回 404，Logstash 会打 warning。
这在「先删了 MySQL 的行、但该行从没同步到 ES」时是正常现象，不影响最终一致。

## 生产化待办

这个 demo 为了能一把跑通做了不少简化，真上生产至少还要补：

| 项 | 说明 |
|----|------|
| 鉴权 | ES 关了 `xpack.security`，Kafka 无 SASL/TLS，MySQL 密码明文写在 compose 里 |
| 高可用 | Kafka、Connect、ES 都是单节点，内部 topic 副本数为 1 |
| 表结构变更 | 本例 `include.schema.changes=false` 直接忽略了 DDL；线上加列要考虑 ES mapping 如何跟进 |
| 死信队列 | Logstash 侧未配 DLQ，写 ES 失败的消息会丢 |
| 监控 | 至少要盯 connector 状态、Kafka 消费 lag、Logstash 的 `19600` 指标接口 |
| 初始化顺序 | 生产上索引模板应该由发布流程管理，而不是靠启动脚本 curl |

## 相关文档

| 文档 | 关系 |
|------|------|
| [demo3：Logstash JDBC 定时轮询同步](../demo3/README.md) | 同一目标的轮询实现，可对照理解 |
| [深度分页问题与解决](../deep-pagination.md) | 同步进来的数据怎么高效翻页 |
| [Elasticsearch 基础概念](../README.md) | index / mapping / shard 等概念 |
| [Redis 缓存与数据库双写一致性](../../redis/cache-db-consistency.md) | 同样用到 binlog 订阅，思路可迁移 |
