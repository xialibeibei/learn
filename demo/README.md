# demo

可运行的最小实现，集中放在本目录，配套根目录设计文档。

| Demo | 配套文档 | 说明 |
|------|----------|------|
| [seckill-demo](seckill-demo/README.md) | [flash-sale.md](../flash-sale.md) | Redis Lua + MySQL 三层防线 + RocketMQ 削峰 + 超时关单 |
| [feed-demo](feed-demo/README.md) | [short-video-platform.md](../short-video-platform.md) §1 | 关注流推拉结合（写扩散 / 读扩散 / 两路归并） |
| [im-demo](im-demo/README.md) | [short-video-platform.md](../short-video-platform.md) §2 | 三个 ACK + 事务内 seq + 补偿拉取的私信 |
| [multi-cache-demo](multi-cache-demo/README.md) | [multi-level-cache.md](../multi-level-cache.md) | L1 本地缓存 + L2 Redis 的层间一致性：失效广播、墓碑、降级限流 |

端口刻意错开，四套可同时起：

| Demo | HTTP | MySQL | Redis |
|------|------|-------|-------|
| seckill-demo | 8080 | 3310 | 6381 |
| feed-demo | 8081 | 3311 | 6382 |
| im-demo | 8082 | 3312 | 6383 |
| multi-cache-demo | 8083（第二实例 8084） | 3313 | 6384 |
