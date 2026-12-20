#!/bin/bash
# 端到端验证脚本: 在 MySQL 里做 增/改/删, 再去 ES 查, 确认数据被 binlog 同步过来
set -e

# 宿主机端口, 必须与 docker-compose.yml 里 es 的端口映射一致
ES_PORT="${ES_PORT:-19200}"
ES_URL="http://localhost:${ES_PORT}"

# 走 compose exec 进容器执行 SQL, 不依赖 MySQL 的宿主机映射端口
MYSQL="docker-compose exec -T mysql mysql -uroot -p123456 app_db -e"

# 每步操作后留给 binlog -> Kafka -> Logstash -> ES 的传播时间
PROPAGATE_WAIT=8

step() {
  printf '\n\033[36m========== %s ==========\033[0m\n' "$1"
}

# ---------------------------------------------------------------- 0. 全量快照
step "0. 全量快照结果(初始 6 条数据应已同步)"
curl -s "$ES_URL/product/_count?pretty"

# ---------------------------------------------------------------- 1. 新增
step "1. MySQL 新增一条 SKU-2001"
$MYSQL "INSERT INTO t_product (sku, name, category, price, stock, status, description)
        VALUES ('SKU-2001', '4K 摄像头', 'camera', 549.00, 60, 1, '自动对焦, 内置降噪麦克风');"
sleep $PROPAGATE_WAIT
printf '\033[33m ES 中查询 SKU-2001:\033[0m\n'
curl -s "$ES_URL/product/_search?pretty&q=sku:SKU-2001"

# ---------------------------------------------------------------- 2. 更新
step "2. MySQL 把 SKU-1001 的价格改成 359.00, 库存改成 100"
$MYSQL "UPDATE t_product SET price = 359.00, stock = 100 WHERE sku = 'SKU-1001';"
sleep $PROPAGATE_WAIT
printf '\033[33m ES 中查询 SKU-1001(price 应为 359.0):\033[0m\n'
curl -s "$ES_URL/product/_search?pretty&q=sku:SKU-1001"

# ---------------------------------------------------------------- 3. 删除
step "3. MySQL 删除 SKU-1004"
$MYSQL "DELETE FROM t_product WHERE sku = 'SKU-1004';"
sleep $PROPAGATE_WAIT
printf '\033[33m ES 中查询 SKU-1004(应查不到, hits.total = 0):\033[0m\n'
curl -s "$ES_URL/product/_search?pretty&q=sku:SKU-1004"

# ---------------------------------------------------------------- 4. 总量
step "4. 最终对账"
printf '\033[33m MySQL 行数:\033[0m\n'
$MYSQL "SELECT COUNT(*) AS mysql_rows FROM t_product;"
printf '\033[33m ES 文档数(应与 MySQL 行数一致):\033[0m\n'
curl -s "$ES_URL/product/_count?pretty"
