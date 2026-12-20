#!/bin/bash
# 一键重建整套链路: 清理 -> 启动容器 -> 建 ES 索引模板 -> 注册 Debezium connector
#
# 注意执行顺序: 必须先建索引模板, 再注册 connector。
# 因为注册 connector 之前 Kafka 里没有数据, Logstash 不会写 ES,
# 也就不会用动态映射自动创建出一个 mapping 不符合预期的 product 索引。
set -e

COMPOSE="docker-compose"

# 宿主机端口, 必须与 docker-compose.yml 里的端口映射一致(容器内端口仍是 9200/8083)
# 换端口时改这两个变量即可, 也支持临时用环境变量覆盖:
#   ES_PORT=29200 CONNECT_PORT=28083 sh rebuild.sh
ES_PORT="${ES_PORT:-19200}"
CONNECT_PORT="${CONNECT_PORT:-18083}"

ES_URL="http://localhost:${ES_PORT}"
CONNECT_URL="http://localhost:${CONNECT_PORT}"

# ---------------------------------------------------------------- 工具函数
# 轮询等待某个 HTTP 接口就绪
# $1=地址  $2=描述  $3=最大等待秒数
wait_http() {
  local url=$1
  local desc=$2
  local timeout=${3:-180}
  local waited=0

  printf '\033[36m waiting for %s ...\033[0m\n' "$desc"
  until curl -fs "$url" >/dev/null 2>&1; do
    if [ "$waited" -ge "$timeout" ]; then
      printf '\033[31m %s not ready after %ss, check: %s logs\033[0m\n' "$desc" "$timeout" "$COMPOSE"
      exit 1
    fi
    sleep 3
    waited=$((waited + 3))
  done
  printf '\033[32m %s is ready\033[0m\n' "$desc"
}

# 轮询等待 product 索引里出现文档
#
# 不能只判断索引是否存在: 索引会在 Logstash 第一次 bulk 时就被创建出来,
# 但如果文档因为 mapping 冲突(strict_dynamic_mapping_exception)被 ES 拒掉,
# 索引依然是空的, 只看索引存在会误判成功。
# $1=最大等待秒数
wait_es_docs() {
  local timeout=${1:-180}
  local waited=0
  local count

  printf '\033[36m waiting for docs in es index product ...\033[0m\n'
  while :; do
    count=$(curl -s "$ES_URL/product/_count" | sed -n 's/.*"count"[: ]*\([0-9]*\).*/\1/p')
    if [ -n "$count" ] && [ "$count" -gt 0 ]; then
      printf '\033[32m es index product has %s docs\033[0m\n' "$count"
      return 0
    fi
    if [ "$waited" -ge "$timeout" ]; then
      printf '\033[31m es 中仍无数据, 排查: %s logs --tail=100 logstash\033[0m\n' "$COMPOSE"
      exit 1
    fi
    sleep 3
    waited=$((waited + 3))
  done
}

# ---------------------------------------------------------------- 清理旧环境
sh clear.sh

# ---------------------------------------------------------------- 系统参数
# ES 启动要求 vm.max_map_count 至少 262144
# 也可以改 /etc/sysctl.conf 加上 "vm.max_map_count=262144" 后执行 sysctl -p
#
# 先判断当前值再决定是否提权: 满足要求就不碰 sudo,
# 否则在非交互环境(比如 ssh 里直接跑本脚本)会被 sudo 的密码提示卡死。
if [ "$(uname -s)" = "Linux" ]; then
  max_map_count=$(cat /proc/sys/vm/max_map_count 2>/dev/null || echo 0)
  if [ "$max_map_count" -lt 262144 ]; then
    sudo sysctl -w vm.max_map_count=262144 ||
      printf '\033[31m 当前 vm.max_map_count=%s 且提权失败, 请手工执行: sudo sysctl -w vm.max_map_count=262144\033[0m\n' "$max_map_count"
  else
    printf '\033[32m vm.max_map_count=%s, ok\033[0m\n' "$max_map_count"
  fi
else
  printf '\033[33m 非 Linux 环境, 请自行确认 Docker 虚拟机的 vm.max_map_count >= 262144\033[0m\n'
fi

# ---------------------------------------------------------------- 启动容器
$COMPOSE up -d
printf '\033[32m %s up, done\033[0m\n' "$COMPOSE"

# ---------------------------------------------------------------- 建索引模板
wait_http "$ES_URL/_cluster/health" "elasticsearch"

curl -fs -X PUT "$ES_URL/_index_template/product-template" \
  -H 'Content-Type: application/json' \
  -d @es-index-template.json
printf '\n\033[32m es index template created\033[0m\n'

# ---------------------------------------------------------------- 注册 connector
wait_http "$CONNECT_URL/connectors" "kafka connect"

curl -fs -X POST "$CONNECT_URL/connectors" \
  -H 'Content-Type: application/json' \
  -d @connector-mysql.json
printf '\n\033[32m debezium connector registered\033[0m\n'

# ---------------------------------------------------------------- 结果
sleep 5
printf '\n\033[36m connector status:\033[0m\n'
curl -s "$CONNECT_URL/connectors/app-db-connector/status"
printf '\n\n'

# 等第一批快照数据真正落到 ES
wait_es_docs 180

printf '\n\033[36m compose services:\033[0m\n'
$COMPOSE ps
printf '\n\033[32m all done. 执行 sh verify.sh 做端到端验证\033[0m\n'
