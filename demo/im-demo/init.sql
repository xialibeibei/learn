-- im demo 初始化脚本
--
-- 表结构与 short-video-platform.md 第 2.9 节保持一致, 只做了 demo 化的裁剪。
-- 四张表分别对应文档里的四个概念: 消息体(§2.8 写扩散的那"一份")、
-- 收件箱索引(§2.8 双方各一条)、用户 seq 水位(§2.3 的坑)、会话位点(§2.7)。
--
-- 建表原则只有一条: 凡是「丢了就找不回来」的东西, 都必须落在这里。
-- 消息体、收件箱索引、每个人的 seq 水位、已读位点, 全部是 MySQL。
-- Redis 在这个 demo 里只存长连接路由表, 那是一份丢了也能自愈的软状态。

SET NAMES utf8mb4;

-- ---------------------------------------------------------------- 消息体
-- 生产上按 conversation_id 分库分表, 同一会话的消息落同一分片, 便于按会话拉历史。
CREATE TABLE IF NOT EXISTS `t_im_message` (
  `msg_id`          bigint       NOT NULL                COMMENT '雪花 ID, 服务端生成, 全局唯一',
  `conversation_id` varchar(64)  NOT NULL                COMMENT '单聊: {小的uid}_{大的uid}',
  `sender_id`       bigint       NOT NULL,
  `receiver_id`     bigint       NOT NULL,
  `client_msg_id`   varchar(64)  NOT NULL                COMMENT '客户端生成的幂等键',
  `msg_type`        tinyint      NOT NULL DEFAULT 1      COMMENT '1-文本 2-图片 3-视频 4-卡片 9-撤回',
  `content`         varchar(2048) NOT NULL DEFAULT '',
  `status`          tinyint      NOT NULL DEFAULT 0      COMMENT '0-正常 1-已撤回 2-已删除',
  `created_at`      datetime(3)  NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
  PRIMARY KEY (`msg_id`),
  -- 幂等的全部依仗: 同一发送者的同一 client_msg_id 只能落一条。
  -- 客户端超时重发时靠它识别「这是同一条消息」, 而不是又发一条新的。
  UNIQUE KEY `uk_client_msg` (`sender_id`, `client_msg_id`),
  KEY `idx_conv` (`conversation_id`, `msg_id`)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COMMENT = 'IM 消息体';

-- ---------------------------------------------------------------- 用户收件箱索引
-- 对应文档 §2.8「单聊写扩散, 群聊读扩散」表格的第一行。
-- 单聊走写扩散: 消息体一份, 收发双方各写一条索引。扇出只有 2, 写扩散代价极小。
-- 生产上按 user_id 分库分表, sync(lastSeq) 的查询稳稳落在单分片。
CREATE TABLE IF NOT EXISTS `t_im_inbox` (
  `user_id`         bigint       NOT NULL,
  `seq`             bigint       NOT NULL               COMMENT '用户维度单调递增, 排序 + 空洞检测 + 增量同步游标',
  `msg_id`          bigint       NOT NULL,
  `conversation_id` varchar(64)  NOT NULL,
  `delivered`       tinyint      NOT NULL DEFAULT 0     COMMENT '0-未送达 1-已送达(收到 Delivery ACK)',
  `push_count`      int          NOT NULL DEFAULT 0     COMMENT '已推送次数, 用于限制重推',
  `last_push_at`    datetime(3)      NULL               COMMENT '最后一次推送时间, 重推 worker 据此判断超时',
  `created_at`      datetime(3)  NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
  PRIMARY KEY (`user_id`, `seq`),
  -- 同一条消息在同一个人的收件箱里只能有一行, 重复投递时靠它兜底
  UNIQUE KEY `uk_user_msg` (`user_id`, `msg_id`),
  -- 重推 worker 的扫描路径: 全局找「未送达且距上次推送已超时」的行
  KEY `idx_redeliver` (`delivered`, `last_push_at`),
  -- 按会话翻历史, 以及现算未读数的相关子查询, 都走这条索引
  KEY `idx_user_conv` (`user_id`, `conversation_id`, `seq`)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COMMENT = 'IM 用户收件箱索引';

-- ---------------------------------------------------------------- 用户 seq 水位
-- seq 在发消息的事务内自增, 行锁一直持有到提交。
-- 这样「seq 的分配顺序」和「事务的提交顺序」必然一致, sync 才不会漏消息。
-- 完整推演见 short-video-platform.md §2.3 里「最容易踩的坑」那段引用块,
-- 以及代码侧的 internal/store/send.go 中 nextSeq 方法的注释。
CREATE TABLE IF NOT EXISTS `t_im_user_seq` (
  `user_id`    bigint   NOT NULL,
  `seq`        bigint   NOT NULL DEFAULT 0 COMMENT '该用户收件箱已分配到的最大 seq',
  `updated_at` datetime NOT NULL DEFAULT CURRENT_TIMESTAMP ON UPDATE CURRENT_TIMESTAMP,
  PRIMARY KEY (`user_id`)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COMMENT = 'IM 用户 seq 水位';

-- ---------------------------------------------------------------- 会话
-- 每个会话双方各一行, 各自维护自己的已读位点。
CREATE TABLE IF NOT EXISTS `t_im_conversation` (
  `user_id`         bigint      NOT NULL               COMMENT '会话归属人',
  `conversation_id` varchar(64) NOT NULL,
  `peer_id`         bigint      NOT NULL,
  `last_msg_id`     bigint      NOT NULL DEFAULT 0,
  `last_seq`        bigint      NOT NULL DEFAULT 0     COMMENT '本会话在我收件箱中的最大 seq',
  -- 注意: 未读数**不能**用 last_seq - read_seq 相减。seq 按用户分配, 两个位点
  -- 之间还夹着其他会话的消息, 相减必然偏大。只能数 idx_user_conv 上 seq > read_seq
  -- 的行数, 详见 short-video-platform.md §2.7。
  `read_seq`        bigint      NOT NULL DEFAULT 0     COMMENT '我在本会话已读到的位点(我自己的 seq 空间)',
  `peer_read_seq`   bigint      NOT NULL DEFAULT 0     COMMENT '对方已读到我发的哪条, 换算成我的 seq 空间后存入',
  `updated_at`      datetime    NOT NULL DEFAULT CURRENT_TIMESTAMP ON UPDATE CURRENT_TIMESTAMP,
  PRIMARY KEY (`user_id`, `conversation_id`),
  KEY `idx_list` (`user_id`, `updated_at`)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COMMENT = 'IM 会话';
