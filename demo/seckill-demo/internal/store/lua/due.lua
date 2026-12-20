-- 租约式取出到期的关单任务。
--
-- KEYS[1] 关单延迟队列 zset, member = 订单号, score = 支付截止时间(ms)
-- ARGV[1] 当前时间(ms)
-- ARGV[2] 单批最大条数
-- ARGV[3] 租约时长(ms)
--
-- 返回: 到期的订单号数组, 可能为空
--
-- 为什么取出后是「把 score 推后」而不是「直接删除」:
--
--   直接删除的话, 一旦取出后进程崩溃、或者关单过程中 DB 报错, 这个任务就彻底丢了,
--   订单永远停在未支付, 那份库存也永远回补不回来 —— 而超时关单本身就是回补库存的
--   兜底手段, 兜底手段自己丢任务是不能接受的。
--
--   推后 score 相当于给取出方一个「租约」: 租约期内其他实例扫不到它, 不会重复劳动;
--   租约到期后若任务还在队列里(说明上一次没处理成功), 会被自动重新取到。
--   处理成功的一方负责 ZREM 把它真正移除。
--
-- 之所以必须写成 Lua: 「按 score 范围取出」和「推后 score」两步之间若被其他实例插入,
-- 同一批订单就会被多个实例同时取到。ZPOPMIN 虽然是原子的, 但它不能按 score 过滤,
-- 会把尚未到期的任务也弹出来。
local due = redis.call('ZRANGEBYSCORE', KEYS[1], '-inf', ARGV[1], 'LIMIT', 0, ARGV[2])
if #due == 0 then
  return due
end

local nextAt = tonumber(ARGV[1]) + tonumber(ARGV[3])
for i = 1, #due do
  redis.call('ZADD', KEYS[1], nextAt, due[i])
end
return due
