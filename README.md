# xialibeibei 的后端与工程学习笔记

这是我的后端开发与工程实践学习仓库，用于整理阅读笔记、问题分析、算法练习和可运行示例。

## 学习方向

- 后端基础与工程实践
- Go 与 Node.js
- Redis、MySQL、Elasticsearch
- 算法与数据结构
- 分布式系统与高并发场景
- AI、MCP 与应用开发

## 内容导航

| 专题 | 内容 |
| --- | --- |
| [Node.js](node/README.md) | 事件循环、异步编程、多进程与多线程、Stream、内存管理、性能排查、安全、Egg 与 NestJS |
| [Redis](redis/README.md) | 数据类型、持久化、缓存问题、分布式锁、限流、大 Key 与热 Key |
| [MySQL](mysql/README.md) | 索引、MVCC、redo/undo log、执行计划、分布式事务与读写分离 |
| [Go](go/README.md) | GMP 调度、GC、逃逸分析、channel、内存模型、goroutine 泄漏排查与静态检查 |
| [算法](algorithm/README.md) | 排序、树、链表和常见数据结构题目 |
| [Elasticsearch](Elasticsearch/README.md) | 深分页、binlog 同步、集群与分片实践 |
| [AI / MCP](ai/mcp/README.md) | MCP 示例与相关应用实践 |

## 设计与问题分析

- [线上故障排查思路](troubleshooting.md)
- [分布式数据一致性](distributed-consistency.md)
- [电商秒杀系统设计](flash-sale.md)
- [短视频平台设计](short-video-platform.md)
- [WebSocket 长连接网关扩缩容](websocket-scaling.md)
- [多级缓存与分布式缓存](multi-level-cache.md)

## 可运行 Demo

示例代码集中在 [demo/](demo/README.md)，包括：

- [秒杀系统](demo/seckill-demo/README.md)
- [关注 Feed 流](demo/feed-demo/README.md)
- [即时通信](demo/im-demo/README.md)
- [多级缓存](demo/multi-cache-demo/README.md)

## 使用说明

每个专题目录通常包含独立的说明文档和示例代码。运行 Demo 前，请先阅读对应目录中的 README，并根据本机环境准备 Go、Node.js、Docker、MySQL、Redis 或 Elasticsearch。
