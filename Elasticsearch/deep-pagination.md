# Elasticsearch 深度分页问题与解决

## 1. 什么是深度分页

业务常见写法：`from + size`（等价于「第 page 页，每页 size 条」）。

```json
GET /orders/_search
{
  "from": 10000,
  "size": 20,
  "query": { "match_all": {} },
  "sort": [{ "created_at": "desc" }, { "_id": "asc" }]
}
```

当 `from` 很大（如翻到几千页）时，就是**深度分页**。

`from + size` 的硬限制：

```text
from + size <= index.max_result_window（默认 10000）
```

超过会直接报错，例如：

```text
Result window is too large, from + size must be less than or equal to: [10000]
```

## 2. 为什么深度分页成本高

ES 查询是分布式的：每个分片先在本地取出候选，再由协调节点归并。

对 `from=10000, size=20`，大致要做：

```text
每个分片取出前 (10000 + 20) 条
→ 协调节点汇总、全局排序
→ 丢掉前 10000 条，只返回 20 条
```

| 问题 | 说明 |
|------|------|
| 算力浪费 | 分片和协调节点都要处理大量「最终用不到」的文档 |
| 内存压力 | 归并阶段占用更多堆内存 |
| 延迟随页码上升 | 页越深越慢，容易拖垮集群 |
| 有上限 | 默认 `from + size` 不能超过 10000 |

```mermaid
flowchart LR
    A[客户端 from=10000 size=20] --> B[协调节点]
    B --> C[分片1 取 10020 条]
    B --> D[分片2 取 10020 条]
    B --> E[分片N 取 10020 条]
    C --> F[全局排序归并]
    D --> F
    E --> F
    F --> G[丢弃前 10000，返回 20]
```

> 调大 `index.max_result_window` **不是解决方案**，只是推迟报错，代价更高。

## 3. 解决方案对比

| 方案 | 适用场景 | 随机跳页 | 实时性 | 资源占用 | 推荐度 |
|------|----------|----------|--------|----------|--------|
| [限制 from/size](#4-方案一限制浅分页--产品侧改造) | 列表前几页、搜索结果 TopN | 浅页可以 | 实时 | 低 | ⭐⭐⭐⭐⭐ 优先 |
| [search_after](#5-方案二search_after推荐) | App/网站「下一页」滚动 | 否（游标向后） | 实时 | 低 | ⭐⭐⭐⭐⭐ |
| [PIT + search_after](#6-方案三pit--search_after) | 翻页过程中要结果集稳定 | 否 | 快照一致 | 中 | ⭐⭐⭐⭐ |
| [Scroll](#7-方案四scroll仅适合导出) | 全量导出、离线批处理 | 否 | 快照 | 中高 | ⭐⭐⭐ 勿用于用户翻页 |
| 业务改造（时间窗/条件收窄） | 后台报表、对账 | 可设计成「筛选」代替跳页 | 视实现 | 低 | ⭐⭐⭐⭐ |

选型一句话：

1. 用户翻页 / 无限滚动 → **`search_after`**（必要时加 **PIT**）
2. 一次性导出百万级 → **Scroll** 或 **PIT + search_after** 遍历
3. 必须「跳到第 5000 页」→ 先质疑产品；可改为按时间/ID 筛选，而不是深 `from`

---

## 4. 方案一：限制浅分页 + 产品侧改造

### 4.1 做法

| 做法 | 说明 |
|------|------|
| 只允许前 N 页 | 如最多看前 50 页（`from + size ≤ 1000`） |
| 引导筛选 | 按时间范围、状态、关键词缩小结果集 |
| TopN 足够 | 搜索场景用户很少翻到很深 |

### 4.2 示例

```json
GET /orders/_search
{
  "from": 0,
  "size": 20,
  "query": {
    "bool": {
      "filter": [
        { "term": { "status": "PAID" } },
        { "range": { "created_at": { "gte": "2026-08-01", "lte": "2026-08-04" } } }
      ]
    }
  },
  "sort": [{ "created_at": "desc" }, { "_id": "asc" }]
}
```

适用：后台列表、搜索结果页。成本最低，应作为默认策略。

---

## 5. 方案二：`search_after`（推荐）

### 5.1 原理

不传深 `from`，而是带上**上一页最后一条的排序值**，从此处继续向后取。

调用链：[searchFirstPage](#52-示例searchfirstpage) → 记下最后一条 `sort` → [searchNextPage](#53-翻下一页searchnextpage) → 循环

要求：

1. `sort` **必须稳定且唯一**（建议业务字段 + `_id` / `_shard_doc`）
2. 适合「上一页 / 下一页」「无限滚动」，不适合任意跳到第 N 页

### 5.2 示例：[searchFirstPage](#52-示例searchfirstpage)

```json
GET /orders/_search
{
  "size": 20,
  "query": { "term": { "status": "PAID" } },
  "sort": [
    { "created_at": "desc" },
    { "_id": "asc" }
  ]
}
```

响应中每条命中带 `sort` 数组，例如最后一条：

```json
{
  "_id": "order-10020",
  "sort": [1722787200000, "order-10020"]
}
```

### 5.3 翻下一页：[searchNextPage](#53-翻下一页searchnextpage)

```json
GET /orders/_search
{
  "size": 20,
  "query": { "term": { "status": "PAID" } },
  "sort": [
    { "created_at": "desc" },
    { "_id": "asc" }
  ],
  "search_after": [1722787200000, "order-10020"]
}
```

客户端伪代码：

```go
func SearchOrders(es *elastic.Client, after []interface{}, size int) ([]Hit, []interface{}, error) {
    // 1) 构造 query + sort(created_at desc, _id asc)
    // 2) 若 after != nil，设置 search_after = after
    // 3) 执行搜索，取 hits
    // 4) 返回 hits 与最后一条的 sort，供下一页使用
    return hits, lastSort, nil
}
```

### 5.4 注意点

| 点 | 说明 |
|----|------|
| 不要同时用深 `from` | `search_after` 时 `from` 应为 0 或不传 |
| 排序字段变更 | 翻页过程中改 sort 规则会导致错页/漏数 |
| 数据实时变化 | 新写入可能插入「已翻过」的位置，属于实时游标的正常现象；要稳定快照用 PIT |
| 上一页 | 可反转 sort 方向再用 `search_after`，或客户端缓存已浏览页 |

---

## 6. 方案三：PIT + `search_after`

### 6.1 为什么需要 PIT

普通 `search_after` 每次查询看到的是**当前最新索引视图**。翻页过程中若有增删改，可能出现重复或遗漏。

**Point In Time（PIT）** 固定一个索引视图，在 TTL 内翻页结果集一致。

调用链：[openPit](#62-打开-pitopenpit) → 多次 [searchWithPit](#63-在-pit-内翻页searchwithpit) → [closePit](#64-关闭-pitclosepit)

### 6.2 打开 PIT：[openPit](#62-打开-pitopenpit)

```json
POST /orders/_pit?keep_alive=2m
```

响应：

```json
{ "id": "pit-id-xxxxx" }
```

### 6.3 在 PIT 内翻页：[searchWithPit](#63-在-pit-内翻页searchwithpit)

```json
GET /_search
{
  "size": 20,
  "pit": {
    "id": "pit-id-xxxxx",
    "keep_alive": "2m"
  },
  "query": { "term": { "status": "PAID" } },
  "sort": [
    { "created_at": "desc" },
    { "_shard_doc": "asc" }
  ]
}
```

下一页带上上一页最后的 `sort`：

```json
GET /_search
{
  "size": 20,
  "pit": {
    "id": "pit-id-xxxxx",
    "keep_alive": "2m"
  },
  "query": { "term": { "status": "PAID" } },
  "sort": [
    { "created_at": "desc" },
    { "_shard_doc": "asc" }
  ],
  "search_after": [1722787200000, 12345]
}
```

> 官方推荐在 PIT 场景用 `_shard_doc` 作为并列排序，保证高效且稳定。响应里的 `pit_id` 可能会更新，客户端应使用最新返回的 id。

### 6.4 关闭 PIT：[closePit](#64-关闭-pitclosepit)

```json
DELETE /_pit
{
  "id": "pit-id-xxxxx"
}
```

未关闭也会在 `keep_alive` 到期后释放，但显式关闭更干净。

### 6.5 适用场景

| 场景 | 说明 |
|------|------|
| 用户长时间翻页 | 避免中途索引变化导致乱序/重复 |
| 导出遍历 | 比 Scroll 更现代的推荐做法（ES 官方也更推荐 PIT） |

---

## 7. 方案四：Scroll（仅适合导出）

### 7.1 原理

第一次搜索打开 scroll 上下文，后续用 `scroll_id` 批量拉取，直到取完。

### 7.2 示例

```json
POST /orders/_search?scroll=1m
{
  "size": 1000,
  "query": { "match_all": {} },
  "sort": ["_doc"]
}
```

```json
POST /_search/scroll
{
  "scroll": "1m",
  "scroll_id": "DXF1ZXJ5QW5kRmV0Y2gB..."
}
```

清空：

```json
DELETE /_search/scroll
{
  "scroll_id": "DXF1ZXJ5QW5kRmV0Y2gB..."
}
```

### 7.3 注意点

| 点 | 说明 |
|----|------|
| **不要用于用户翻页** | 占用资源、有状态、与实时搜索体验不匹配 |
| `scroll` 存活时间 | 每次请求续期；过期后 `scroll_id` 失效 |
| 排序 | 纯遍历可用 `"sort": ["_doc"]` 更高效 |
| 新版本偏好 | 导出场景优先考虑 **PIT + search_after** |

---

## 8. 场景化落地建议

| 业务场景 | 推荐方案 |
|----------|----------|
| 电商搜索结果、App 信息流 | `search_after` 无限滚动；UI 不提供「跳到第 N 页」 |
| 后台订单列表（可筛时间） | 浅 `from/size` + 强制时间范围；深翻改用 `search_after` |
| 对账 / 全量同步到数仓 | PIT + `search_after`，或 Scroll |
| 必须展示总页数 | `track_total_hits` 可拿总数，但**不要**因此开放深 `from`；总数可显示「约 xxx / 10000+」 |
| 按 ID 精准定位某页附近 | 用 `search_after` 从该 ID 的 sort 值附近开始，而不是算 `from` |

总数示例（注意成本）：

```json
GET /orders/_search
{
  "size": 20,
  "track_total_hits": true,
  "query": { "term": { "status": "PAID" } },
  "sort": [{ "created_at": "desc" }, { "_id": "asc" }]
}
```

深分页时即使拿到 `hits.total`，也不要用它去算超大 `from`。

## 9. 反例与正例

### 9.1 反例

```json
// 翻到第 500 页，每页 20 → from=9980，接近上限且很慢
GET /orders/_search
{
  "from": 9980,
  "size": 20,
  "query": { "match_all": {} }
}
```

```text
// 把窗口调到 100 万 —— 更糟
PUT /orders/_settings
{ "index.max_result_window": 1000000 }
```

### 9.2 正例

```json
// 下一页：search_after
GET /orders/_search
{
  "size": 20,
  "query": { "match_all": {} },
  "sort": [{ "created_at": "desc" }, { "_id": "asc" }],
  "search_after": [1722787200000, "order-10020"]
}
```

## 10. 工程清单

| 项 | 建议 |
|----|------|
| API 设计 | 列表接口用 `search_after` / `cursor`，不要暴露随意 `page=9999` |
| 排序 | 必须含唯一键（`_id` 或 `_shard_doc`），避免同分乱序 |
| 超时与重试 | PIT/Scroll 注意 `keep_alive` 续期 |
| 监控 | 慢查询、协调节点 CPU、拒绝请求；排查是否仍有深 `from` |
| 权限与导出 | 大批量导出走异步任务 + PIT/Scroll，勿在线接口死循环拉 |

## 11. 小结

| 问题 | 答案 |
|------|------|
| 深度分页本质 | `from` 越大，分片与协调节点浪费越多 |
| 用户翻页怎么做 | **`search_after`**；要稳定视图加 **PIT** |
| 全量导出怎么做 | **PIT + search_after** 或 **Scroll** |
| 能不能加大 `max_result_window` | 能，但**不推荐**当解决方案 |

来源：Elasticsearch 官方文档（Paginate search results / Point in time / Scroll）。
