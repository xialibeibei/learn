-- ============================================================================
-- seckill demo 初始化脚本, 容器首次启动时由 docker-entrypoint-initdb.d 自动执行
-- ============================================================================

CREATE DATABASE IF NOT EXISTS `seckill_db`
  DEFAULT CHARACTER SET utf8mb4
  DEFAULT COLLATE utf8mb4_unicode_ci;

USE `seckill_db`;

SET NAMES utf8mb4;

-- ----------------------------------------------------------------- 秒杀活动
DROP TABLE IF EXISTS `t_seckill_activity`;
CREATE TABLE `t_seckill_activity` (
  `id`             bigint      NOT NULL AUTO_INCREMENT,
  `title`          varchar(64) NOT NULL              COMMENT '活动名称',
  `sku_id`         bigint      NOT NULL              COMMENT '商品 SKU',
  `total`          int         NOT NULL              COMMENT '活动总库存',
  `limit_per_user` int         NOT NULL DEFAULT 1    COMMENT '每人限购数量',
  `price_fen`      bigint      NOT NULL              COMMENT '秒杀价, 单位分(用整数避免浮点误差)',
  `start_time`     datetime    NOT NULL,
  `end_time`       datetime    NOT NULL,
  `status`         tinyint     NOT NULL DEFAULT 1    COMMENT '0-未开始 1-进行中 2-已结束 3-已下架',
  PRIMARY KEY (`id`)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COMMENT = '秒杀活动表';

-- ----------------------------------------------------------------- 库存(账本)
-- 单独一张窄表, 只放会被高频更新的字段, 避免更新时锁住宽行。
-- bucket_id 为分桶预留, demo 固定用 0 不分桶。
DROP TABLE IF EXISTS `t_seckill_stock`;
CREATE TABLE `t_seckill_stock` (
  `activity_id` bigint   NOT NULL,
  `bucket_id`   int      NOT NULL DEFAULT 0  COMMENT '分桶号, 不分桶时固定 0',
  `stock`       int      NOT NULL            COMMENT '剩余库存',
  `updated_at`  datetime NOT NULL DEFAULT CURRENT_TIMESTAMP ON UPDATE CURRENT_TIMESTAMP,
  PRIMARY KEY (`activity_id`, `bucket_id`)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COMMENT = '秒杀库存表';

-- ----------------------------------------------------------------- 订单
DROP TABLE IF EXISTS `t_order`;
CREATE TABLE `t_order` (
  `id`          bigint      NOT NULL AUTO_INCREMENT,
  `order_no`    varchar(32) NOT NULL              COMMENT '订单号',
  `request_id`  varchar(64) NOT NULL              COMMENT '幂等请求号',
  `activity_id` bigint      NOT NULL,
  `user_id`     bigint      NOT NULL,
  `qty`         int         NOT NULL DEFAULT 1,
  `amount_fen`  bigint      NOT NULL              COMMENT '应付金额, 单位分',
  `status`      varchar(16) NOT NULL              COMMENT 'UNPAID/PAID/CLOSED/CANCELLED',
  `expire_at`   datetime    NOT NULL              COMMENT '支付截止时间',
  `closed_at`   datetime    NULL DEFAULT NULL     COMMENT '关单时间, 仅超时关单时写入',
  `paid_at`     datetime    NULL DEFAULT NULL     COMMENT '支付完成时间, 以渠道返回的时间为准',
  `created_at`  datetime    NOT NULL DEFAULT CURRENT_TIMESTAMP,
  PRIMARY KEY (`id`),
  UNIQUE KEY `uk_order_no` (`order_no`),
  -- 幂等第三层: 同一请求号只能生成一个订单, 这是唯一真正可靠的一层
  UNIQUE KEY `uk_request` (`request_id`),
  -- 限购兜底: 每人限购 1 件时用唯一索引最省事;
  -- 限购 N 件时需改成普通索引并在事务内做计数校验
  UNIQUE KEY `uk_activity_user` (`activity_id`, `user_id`),
  -- 超时关单的 DB 扫表兜底走这个索引:
  --   WHERE status = 'UNPAID' AND expire_at <= ? ORDER BY expire_at, order_no
  -- 带上 order_no 有两个作用: 翻页游标需要它做次级排序键(秒杀里大量订单
  -- 会落在同一秒), 且让 ORDER BY 走索引顺序而不产生 filesort。
  -- 多活动系统应改成 (activity_id, status, expire_at, order_no)。
  KEY `idx_expire` (`status`, `expire_at`, `order_no`)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COMMENT = '订单表';

-- ----------------------------------------------------------------- 支付流水
-- 每一笔渠道支付都在这里留一条记录, 它有三个作用:
--   1. 回调幂等: uk_order_no 保证同一订单只会被记一次账
--   2. 防重放:   uk_channel_trade 保证同一笔渠道交易不会被重复入账
--   3. 对账依据: 与渠道账单逐笔比对时, 本地这张表就是「我方账」
--
-- 为什么不把这些字段直接塞进 t_order: 一个订单在真实业务里可能有多笔
-- 支付尝试(失败重试、部分退款), 订单表记的是业务状态, 流水表记的是资金事实,
-- 两者的生命周期和写入频率都不一样。
DROP TABLE IF EXISTS `t_payment`;
CREATE TABLE `t_payment` (
  `id`               bigint      NOT NULL AUTO_INCREMENT,
  `order_no`         varchar(32) NOT NULL          COMMENT '本地订单号',
  `channel`          varchar(16) NOT NULL          COMMENT '支付渠道, 如 alipay/wechat',
  `channel_trade_no` varchar(64) NOT NULL          COMMENT '渠道侧交易号',
  `amount_fen`       bigint      NOT NULL          COMMENT '实付金额, 单位分',
  `status`           varchar(16) NOT NULL          COMMENT 'SUCCESS/ABNORMAL',
  `paid_at`          datetime    NOT NULL          COMMENT '渠道返回的支付时间',
  `notify_count`     int         NOT NULL DEFAULT 1 COMMENT '收到回调的次数, 用于观察渠道重推',
  `remark`           varchar(255) NULL DEFAULT NULL COMMENT '异常单的说明',
  `created_at`       datetime    NOT NULL DEFAULT CURRENT_TIMESTAMP,
  PRIMARY KEY (`id`),
  -- 回调幂等的第一道闸: 同一订单只能有一条支付成功流水
  UNIQUE KEY `uk_order_no` (`order_no`),
  -- 防重放: 同一笔渠道交易不能被入账两次
  UNIQUE KEY `uk_channel_trade` (`channel`, `channel_trade_no`),
  -- 对账扫描: 找出需要人工处理的异常单
  KEY `idx_status_paid` (`status`, `paid_at`)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COMMENT = '支付流水表';

-- ----------------------------------------------------------------- 初始数据
INSERT INTO `t_seckill_activity`
  (`id`, `title`, `sku_id`, `total`, `limit_per_user`, `price_fen`, `start_time`, `end_time`, `status`)
VALUES
  (1, '限量机械键盘秒杀', 1001, 100, 1, 9900, '2020-01-01 00:00:00', '2099-12-31 23:59:59', 1);

INSERT INTO `t_seckill_stock` (`activity_id`, `bucket_id`, `stock`) VALUES (1, 0, 100);

-- 授权 demo 账号(docker 环境变量已建号, 这里补齐库级权限)
GRANT ALL PRIVILEGES ON `seckill_db`.* TO 'seckill'@'%';
FLUSH PRIVILEGES;
