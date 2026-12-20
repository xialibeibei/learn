-- 向时间线推入一条内容, 并把时间线裁剪到长度上限。
--
-- KEYS[1] 时间线 key (收件箱 feed:inbox:{uid} 或发件箱 feed:outbox:{aid})
-- ARGV[1] 视频 ID, 同时作为 member 和 score
-- ARGV[2] 保留的最大长度, <= 0 表示不裁剪
--
-- 返回: 裁剪后的时间线长度
--
-- 这个脚本刻意只操作一个 key, 原因是扩散时要给成千上万个不同用户的收件箱
-- 写入, 在 Redis Cluster 下这些 key 分布在不同 slot, 无法放进同一个脚本。
-- 单 key 脚本 + pipeline 批量 EVALSHA 才是集群下可用的写法。
--
-- ZADD 天然幂等: 同一 member 重复写只会更新 score, 因此扩散任务被重复消费、
-- 或断点续传时重跑了一批, 都不会在收件箱里产生重复内容。

local key = KEYS[1]
local videoId = ARGV[1]
local maxLen = tonumber(ARGV[2])

redis.call('ZADD', key, tonumber(videoId), videoId)

-- 裁剪必须和写入放在同一个原子操作里。
-- 分成两次网络往返的话, 高并发下会短暂出现超长 ZSET, 极端情况下就是大 Key。
if maxLen > 0 then
    redis.call('ZREMRANGEBYRANK', key, 0, -maxLen - 1)
end

return redis.call('ZCARD', key)
