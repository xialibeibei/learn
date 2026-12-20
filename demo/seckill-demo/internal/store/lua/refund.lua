-- 幂等回补预扣的库存
--
-- 任何「Redis 扣减成功但最终没成单」的路径都必须调用它, 否则就是少卖。
-- 回补本身必须幂等: 重复回补两次会凭空多出库存, 直接变成超卖。
--
-- 这里用请求状态 hash 做幂等判断, 而不是单独维护一个「已回补集合」:
--   只有状态为 D(已扣减) 的请求才允许回补, 回补后置为 R。
--   既保证不会重复回补, 又允许该请求号在完整回滚后重新发起。
--
-- KEYS[1] 库存 key
-- KEYS[2] 用户已购数量 hash
-- KEYS[3] 请求状态 hash
--
-- ARGV[1] 请求号
-- ARGV[2] 用户 id
-- ARGV[3] 回补数量
--
-- 返回值:
--   1  回补成功
--   0  无需回补(没扣过, 或已经回补过), 幂等命中

local stockKey  = KEYS[1]
local boughtKey = KEYS[2]
local reqKey    = KEYS[3]

local requestId = ARGV[1]
local userId    = ARGV[2]
local qty       = tonumber(ARGV[3])

if redis.call('HGET', reqKey, requestId) ~= 'D' then
  return 0
end

redis.call('INCRBY', stockKey, qty)
redis.call('HINCRBY', boughtKey, userId, -qty)
redis.call('HSET', reqKey, requestId, 'R')

return 1
