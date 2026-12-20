-- multi-cache demo 建表与初始数据
--
-- 只有一张表: 本 demo 的重点不在数据模型, 而在缓存分层与层间一致性。

-- 必须显式声明连接字符集: 容器里没有设置 LANG, 官方镜像 entrypoint 执行本文件时
-- mysql 客户端会按 locale 推断出 latin1, 于是下面的中文会被当成 latin1 读进来再按
-- utf8mb4 存下去, 库里留下双重编码的字节。用同一个 latin1 客户端查回来看着是好的,
-- 而 Go 驱动(charset=utf8mb4)读出来就是乱码, 排查时极易误判成应用层的问题。
SET NAMES utf8mb4;

CREATE DATABASE IF NOT EXISTS cache_db DEFAULT CHARSET utf8mb4 COLLATE utf8mb4_unicode_ci;
USE cache_db;

DROP TABLE IF EXISTS products;

CREATE TABLE products
(
    id          BIGINT UNSIGNED NOT NULL AUTO_INCREMENT COMMENT '商品 id',
    name        VARCHAR(128)    NOT NULL COMMENT '商品名称',
    price_cents BIGINT          NOT NULL DEFAULT 0 COMMENT '价格(分)',
    -- version 让「读到的到底是第几版」一眼可见。
    -- 排查层间不一致时, 比对版本号远比比对内容直观。
    version     BIGINT          NOT NULL DEFAULT 0 COMMENT '版本号, 每次更新加一',
    updated_at  DATETIME(3)     NOT NULL DEFAULT CURRENT_TIMESTAMP(3) ON UPDATE CURRENT_TIMESTAMP(3) COMMENT '更新时间',
    PRIMARY KEY (id)
) ENGINE = InnoDB
  DEFAULT CHARSET = utf8mb4 COMMENT ='商品表';

INSERT INTO products (id, name, price_cents, version)
VALUES (1, '机械键盘 87 键', 39900, 0),
       (2, '人体工学椅', 129900, 0),
       (3, '4K 显示器 27 寸', 219900, 0),
       (4, '降噪耳机', 89900, 0),
       (5, '固态硬盘 2TB', 79900, 0);
