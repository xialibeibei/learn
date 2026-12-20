-- ============================================================================
-- MySQL 初始化脚本
-- 由 docker-entrypoint-initdb.d 在容器首次启动时自动执行(以 root 身份)
-- 内容: 建库 -> 建表 -> 初始数据 -> 创建 Debezium 专用账号并授权
-- ============================================================================

CREATE DATABASE IF NOT EXISTS `app_db`
  DEFAULT CHARACTER SET utf8mb4
  DEFAULT COLLATE utf8mb4_unicode_ci;

USE `app_db`;

SET NAMES utf8mb4;

-- ----------------------------------------------------------------------------
-- 商品表
--
-- 注意 id 用的是有符号 bigint, 没有加 UNSIGNED:
--   Debezium 会把 BIGINT UNSIGNED 映射成 Decimal(可能超出 int64 范围),
--   叠加 decimal.handling.mode=double 后, id 会变成 1.0 这样的浮点数,
--   进而导致 ES 文档 _id 变成 "1.0", 与业务主键对不上。
-- ----------------------------------------------------------------------------
DROP TABLE IF EXISTS `t_product`;
CREATE TABLE `t_product` (
  `id`          bigint       NOT NULL AUTO_INCREMENT,
  `sku`         varchar(32)  NOT NULL                COMMENT '商品编码',
  `name`        varchar(128) NOT NULL                COMMENT '商品名称',
  `category`    varchar(32)  NOT NULL                COMMENT '类目',
  `price`       decimal(10,2) NOT NULL DEFAULT 0.00  COMMENT '价格(元)',
  `stock`       int          NOT NULL DEFAULT 0      COMMENT '库存',
  `status`      tinyint      NOT NULL DEFAULT 1      COMMENT '状态: 0-下架, 1-上架',
  `description` varchar(512)     NULL DEFAULT NULL   COMMENT '商品描述',
  `created_at`  datetime     NOT NULL DEFAULT CURRENT_TIMESTAMP,
  `updated_at`  datetime     NOT NULL DEFAULT CURRENT_TIMESTAMP ON UPDATE CURRENT_TIMESTAMP,
  PRIMARY KEY (`id`),
  UNIQUE KEY `uk_sku` (`sku`),
  KEY `idx_category` (`category`)
) ENGINE = InnoDB
  DEFAULT CHARSET = utf8mb4
  COLLATE = utf8mb4_unicode_ci
  COMMENT = '商品表';

-- ----------------------------------------------------------------------------
-- 初始数据: 这批数据会被 Debezium 的全量快照(snapshot)阶段读走,
--          对应 op = "r" 的事件, 最终写入 ES
-- ----------------------------------------------------------------------------
INSERT INTO `t_product` (`sku`, `name`, `category`, `price`, `stock`, `status`, `description`) VALUES
('SKU-1001', '机械键盘 87 键',    'keyboard', 399.00,  120, 1, '青轴, 白色背光, 支持热插拔'),
('SKU-1002', '人体工学鼠标',      'mouse',    159.00,  300, 1, '无线双模, 静音微动'),
('SKU-1003', '27 寸 2K 显示器',   'monitor', 1299.00,   45, 1, 'IPS 面板, 75Hz'),
('SKU-1004', 'USB-C 扩展坞',      'dock',     249.00,    0, 0, '七合一, 支持 PD 100W 快充'),
('SKU-1005', '降噪蓝牙耳机',      'audio',    699.00,   88, 1, '主动降噪, 续航 30 小时'),
('SKU-1006', '笔记本支架',        'stand',     89.00,  520, 1, '铝合金, 六档调节');

-- ----------------------------------------------------------------------------
-- Debezium 专用账号
--
-- 所需权限说明:
--   SELECT             读取表数据(全量快照阶段需要)
--   RELOAD             执行 FLUSH TABLES WITH READ LOCK, 快照时锁表用
--   SHOW DATABASES     列出库
--   REPLICATION SLAVE  以从库身份拉取 binlog(核心权限)
--   REPLICATION CLIENT 执行 SHOW MASTER STATUS 等
--   LOCK TABLES        快照阶段加表锁
--
-- 用 mysql_native_password 建号, 避免 caching_sha2_password 在非 SSL 连接下
-- 需要 allowPublicKeyRetrieval 的问题。
-- ----------------------------------------------------------------------------
CREATE USER IF NOT EXISTS 'debezium'@'%' IDENTIFIED WITH mysql_native_password BY 'dbz';
GRANT SELECT, RELOAD, SHOW DATABASES, REPLICATION SLAVE, REPLICATION CLIENT, LOCK TABLES
  ON *.* TO 'debezium'@'%';

-- 业务账号 app 由 docker 环境变量创建, 这里补一个显式授权, 方便手工造数据
GRANT ALL PRIVILEGES ON `app_db`.* TO 'app'@'%';

FLUSH PRIVILEGES;
