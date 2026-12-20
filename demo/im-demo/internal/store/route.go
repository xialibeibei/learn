package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
)

// lookupScript 清掉过期条目后返回仍然在线的连接。
//
// 用 ZSET 而不是 HASH 存路由, 是因为 HASH 没有字段级 TTL。
// 一个用户可能同时连着手机、Pad、Web 三条连接, 它们各自的存活期不同,
// 必须能单独过期; 把 score 设成过期时间戳, 清理和查询就都变成范围操作了。
var lookupScript = redis.NewScript(`
local key = KEYS[1]
local now = tonumber(ARGV[1])
-- 先把过期的连接扫地出门, 再返回剩下的
redis.call('ZREMRANGEBYSCORE', key, '-inf', now)
return redis.call('ZRANGEBYSCORE', key, now, '+inf')
`)

// RouteTable 是长连接路由表: 记录「谁的哪台设备连在哪个网关实例上」。
//
// 对应文档 §2.4「③ 服务端 -> 接收方」的第二条:
// 「路由表(userId -> 网关实例)要有 TTL 和心跳保活, **不能相信「路由表里有就是在线」**」。
// 前半句是 [RouteTable.Bind] 里的 score = 过期时间戳 + 心跳续期,
// 后半句是 demo 里的实验六, 也是下面这段注释反复强调的那件事。
//
// 另外它落在 Redis 而不是 MySQL, 对应 §2.4「② 服务端 -> 存储」的第三条
// 反过来读: Redis 不能作唯一存储, 所以放进去的必须是丢了也无所谓的东西。
//
// 它是整个系统里唯一放在 Redis 的东西, 因为它是**软状态**:
// 丢了最坏的结果是把在线用户当成离线, 消息照样安安稳稳躺在收件箱里,
// 等对方 sync 时补齐。反过来, 消息本体绝不能放在会被淘汰的地方。
//
// 用它的时候要记住一条: **路由表里有, 不等于对方真的在线**。
// 进程被 kill、网线被拔、手机进电梯, 服务端都不会立刻知道, 路由条目会残留到
// TTL 到期。所以推送出去必须等 Delivery ACK, 等不到就重推, 再等不到就交给 sync。
type RouteTable struct {
	rdb *redis.Client
	ttl time.Duration
	// now 抽出来是为了让「过期」这件事可测。
	// 条目的过期判定发生在 Go 侧(算出 score)和 Lua 侧(和传入的 now 比较),
	// 全都基于这个时钟, 测试里换掉它就能把时间快进到 TTL 之后。
	now func() time.Time
}

// NewRouteTable 创建路由表。
func NewRouteTable(rdb *redis.Client, ttl time.Duration) (*RouteTable, error) {
	if rdb == nil {
		return nil, errors.New("Redis 客户端不能为空")
	}
	if ttl <= 0 {
		return nil, fmt.Errorf("路由表 TTL 必须大于 0, 当前 %s", ttl)
	}
	return &RouteTable{rdb: rdb, ttl: ttl, now: time.Now}, nil
}

// Route 是一条在线连接的路由信息。
type Route struct {
	DeviceID   string `json:"deviceId"`
	InstanceID string `json:"instanceId"`
}

// routeKey 返回某个用户的路由 key。
func routeKey(userID int64) string {
	return fmt.Sprintf("im:route:%d", userID)
}

// Bind 登记一条长连接, 同时也用于心跳续期。
//
// 续期和登记是同一个操作: ZADD 覆盖 score 即可, 不需要区分「新连接」和「老连接」,
// 这让心跳逻辑天然幂等, 网关重启后重新登记也不会留下脏数据。
func (r *RouteTable) Bind(ctx context.Context, userID int64, deviceID, instanceID string) error {
	if deviceID == "" || instanceID == "" {
		return fmt.Errorf("deviceID 与 instanceID 都不能为空")
	}

	key := routeKey(userID)
	expireAt := r.now().Add(r.ttl).UnixMilli()

	pipe := r.rdb.Pipeline()
	pipe.ZAdd(ctx, key, redis.Z{Score: float64(expireAt), Member: encodeRoute(deviceID, instanceID)})
	// key 本身的 TTL 比条目宽松一些, 避免整个 key 先于条目消失;
	// 没有它的话, 用户所有设备都下线后这个 key 会永远留在 Redis 里。
	pipe.Expire(ctx, key, r.ttl*2)
	if _, err := pipe.Exec(ctx); err != nil {
		return fmt.Errorf("登记用户 %d 的路由失败: %w", userID, err)
	}
	return nil
}

// Unbind 摘除一条长连接。
//
// 连接正常关闭时主动摘除, 可以让对方的「在线」状态立刻变准, 不用干等 TTL。
// 但绝不能依赖它 —— 进程被 kill 时这行代码根本不会执行, TTL 才是兜底。
func (r *RouteTable) Unbind(ctx context.Context, userID int64, deviceID, instanceID string) error {
	if err := r.rdb.ZRem(ctx, routeKey(userID), encodeRoute(deviceID, instanceID)).Err(); err != nil {
		return fmt.Errorf("摘除用户 %d 的路由失败: %w", userID, err)
	}
	return nil
}

// Lookup 查询某个用户当前在线的连接。
func (r *RouteTable) Lookup(ctx context.Context, userID int64) ([]Route, error) {
	now := r.now().UnixMilli()
	res, err := lookupScript.Run(ctx, r.rdb, []string{routeKey(userID)}, now).StringSlice()
	if err != nil {
		return nil, fmt.Errorf("查询用户 %d 的路由失败: %w", userID, err)
	}

	routes := make([]Route, 0, len(res))
	for _, raw := range res {
		device, instance, ok := decodeRoute(raw)
		if !ok {
			continue
		}
		routes = append(routes, Route{DeviceID: device, InstanceID: instance})
	}
	return routes, nil
}

// encodeRoute 把设备与实例编码成 ZSET member。
func encodeRoute(deviceID, instanceID string) string {
	return deviceID + "|" + instanceID
}

// decodeRoute 解析 ZSET member。
func decodeRoute(raw string) (deviceID, instanceID string, ok bool) {
	return strings.Cut(raw, "|")
}
