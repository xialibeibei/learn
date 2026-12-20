-- 秒杀预扣库存(第一层防线)
--
-- 必须用 Lua 保证原子性: 「读库存 -> 判断 -> 扣减 -> 记限购」这四步中间
-- 一旦被其他请求插入, 就会出现超卖; 而「DECR 之后发现为负再 INCR 补回」
-- 同样不安全 —— 两条命令之间进程崩掉, 库存就永久少了一个。
--
-- KEYS[1] 库存 key,         string,  如 seckill:{a:1}:stock
-- KEYS[2] 用户已购数量 hash, hash,    field = userId, value = 已购数量
-- KEYS[3] 请求状态 hash,     hash,    field = requestId, value = D(已扣减) / R(已回补)
--
-- ARGV[1] 用户 id
-- ARGV[2] 购买数量
-- ARGV[3] 每人限购数量
-- ARGV[4] 请求号(幂等键)
--
-- 返回值:
--   >= 0  扣减成功, 值为扣减后的剩余库存
--   -1    已售罄
--   -2    超过限购
--   -3    库存未初始化(key 不存在), 必须拒绝而不是当 0 处理
--   -4    重复请求, 本次未重复扣减

local stockKey  = KEYS[1]
local boughtKey = KEYS[2]
local reqKey    = KEYS[3]

local userId    = ARGV[1]
local qty       = tonumber(ARGV[2])
local limit     = tonumber(ARGV[3])
local requestId = ARGV[4]

-- 幂等: 同一个请求号只允许扣减一次。
-- 状态为 R 说明之前扣过又回补了, 属于完整回滚, 允许重新扣减。
if redis.call('HGET', reqKey, requestId) == 'D' then
  return -4
end

-- 库存 key 不存在时必须 fail-close。
-- 如果这里自动从 DB 重新加载并写回, 那么 key 被淘汰过一次,
-- 同一批库存就会被卖两轮, 这是最隐蔽的超卖来源。
local stock = tonumber(redis.call('GET', stockKey))
if stock == nil then
  return -3
end

if stock < qty then
  return -1
end

local bought = tonumber(redis.call('HGET', boughtKey, userId) or '0')
if bought + qty > limit then
  return -2
end

redis.call('DECRBY', stockKey, qty)
redis.call('HINCRBY', boughtKey, userId, qty)
redis.call('HSET', reqKey, requestId, 'D')

return stock - qty
