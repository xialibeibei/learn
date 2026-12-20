#!/bin/bash
# 停止并彻底清理本 demo 的容器与数据卷
# 带 -v 是为了把 mysql/es 的 volume 一起删掉, 保证下次是全新环境,
# 否则 Debezium 会读到旧的 binlog 位点, 不再重新做全量快照。
docker-compose down -v
echo -e '\033[36m docker-compose down, done\033[0m'

docker ps -a
