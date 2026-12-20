-- feed demo 的表结构
--
-- 容器首次启动时由 docker-entrypoint-initdb.d 自动执行。
-- 表结构与 short-video-platform.md 第 1.9 节保持一致, 只做了 demo 化的裁剪。

SET NAMES utf8mb4;

-- ---------------------------------------------------------------- 用户
-- fans_count 是推拉分层的判定依据: 超过阈值的作者不做写扩散。
-- active_flag 表示近 30 天是否活跃, 扩散时用它过滤僵尸粉丝。
CREATE TABLE IF NOT EXISTS `t_user` (
  `id`          bigint       NOT NULL                COMMENT '用户 id',
  `nickname`    varchar(64)  NOT NULL DEFAULT ''     COMMENT '昵称',
  `fans_count`  bigint       NOT NULL DEFAULT 0      COMMENT '粉丝数, 决定是否走读扩散',
  `active_flag` tinyint      NOT NULL DEFAULT 1      COMMENT '1-近30天活跃 0-僵尸用户',
  `created_at`  datetime     NOT NULL DEFAULT CURRENT_TIMESTAMP,
  PRIMARY KEY (`id`)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COMMENT = '用户表';

-- ---------------------------------------------------------------- 视频
-- id 是雪花 ID, 同时充当时间线 ZSET 的 score, 因此天然有序。
CREATE TABLE IF NOT EXISTS `t_video` (
  `id`         bigint       NOT NULL                COMMENT '雪花 id, 同时作为时间线 score',
  `author_id`  bigint       NOT NULL                COMMENT '作者',
  `title`      varchar(200) NOT NULL DEFAULT ''     COMMENT '标题',
  `status`     tinyint      NOT NULL DEFAULT 0      COMMENT '0-待审核 1-已发布 2-审核拒绝 3-已删除',
  `visibility` tinyint      NOT NULL DEFAULT 0      COMMENT '0-公开 1-仅粉丝 2-私密',
  `created_at` datetime     NOT NULL DEFAULT CURRENT_TIMESTAMP,
  PRIMARY KEY (`id`),
  -- 作者维度倒序查询: 新关注回补、发件箱回源都走它
  KEY `idx_author` (`author_id`, `id`)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COMMENT = '视频表';

-- ---------------------------------------------------------------- 关注关系
-- 两张表是同一份关系的两种分片方式, 少写一张就会有一侧查询变成跨分片扫描:
--   t_follow 按 follower_id 分片, 回答「我关注了谁」
--   t_fan    按 followee_id 分片, 回答「谁关注了我」
CREATE TABLE IF NOT EXISTS `t_follow` (
  `follower_id` bigint   NOT NULL                COMMENT '关注者',
  `followee_id` bigint   NOT NULL                COMMENT '被关注者',
  `created_at`  datetime NOT NULL DEFAULT CURRENT_TIMESTAMP,
  PRIMARY KEY (`follower_id`, `followee_id`)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COMMENT = '关注表(按 follower_id 分片)';

CREATE TABLE IF NOT EXISTS `t_fan` (
  `followee_id` bigint   NOT NULL                COMMENT '被关注者',
  `follower_id` bigint   NOT NULL                COMMENT '粉丝',
  `active_flag` tinyint  NOT NULL DEFAULT 1      COMMENT '冗余粉丝的活跃标记, 扩散时直接过滤',
  `created_at`  datetime NOT NULL DEFAULT CURRENT_TIMESTAMP,
  -- 主键顺序就是扩散时的游标顺序:
  -- WHERE followee_id = ? AND follower_id > ? ORDER BY follower_id LIMIT 1000
  PRIMARY KEY (`followee_id`, `follower_id`),
  KEY `idx_active` (`followee_id`, `active_flag`, `follower_id`)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COMMENT = '粉丝表(按 followee_id 分片)';

-- ---------------------------------------------------------------- 扩散任务
-- cursor_id 是断点续传的关键: worker 崩溃后从这里继续, 而不是从头重来。
-- video_id 的唯一索引保证审核回调被重投时不会创建两条任务。
CREATE TABLE IF NOT EXISTS `t_fanout_task` (
  `id`         bigint   NOT NULL AUTO_INCREMENT,
  `video_id`   bigint   NOT NULL                COMMENT '待扩散的视频',
  `author_id`  bigint   NOT NULL                COMMENT '作者',
  `cursor_id`  bigint   NOT NULL DEFAULT 0      COMMENT '断点: 已扩散到的 follower_id',
  `done_count` bigint   NOT NULL DEFAULT 0      COMMENT '已写入的收件箱数量',
  `status`     tinyint  NOT NULL DEFAULT 0      COMMENT '0-待处理 1-进行中 2-完成 3-失败',
  `retry`      int      NOT NULL DEFAULT 0      COMMENT '已重试次数',
  `created_at` datetime NOT NULL DEFAULT CURRENT_TIMESTAMP,
  `updated_at` datetime NOT NULL DEFAULT CURRENT_TIMESTAMP ON UPDATE CURRENT_TIMESTAMP,
  PRIMARY KEY (`id`),
  UNIQUE KEY `uk_video` (`video_id`),
  -- worker 领取任务时的扫描路径, 同时支撑僵尸任务回收
  KEY `idx_status` (`status`, `updated_at`)
) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COMMENT = '扩散任务表(支持断点续传与重试)';
