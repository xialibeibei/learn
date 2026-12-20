// Package store 长连接路由表测试
//
// ==================== 测试说明 ====================
// 本文件用 miniredis 起内存 Redis, 执行的是真实的 Lua 脚本, 不需要外部依赖。
//
// 测试覆盖内容：
// 1. 登记后能查到, 摘除后查不到
// 2. 多端登录: 同一用户的多台设备各自独立
// 3. 条目按 TTL 自动过期, 过期后不再算在线
// 4. 心跳续期(重复 Bind)能把已经临近过期的条目救回来
// 5. 同一设备换实例重连时的路由更新
//
// 运行测试：go test -v ./internal/store/ -run Route
// ==================================================
package store

import (
	"context"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

// testClock 是一个手动推进的时钟, 让「条目过期」变成可控的事件而不用真的 sleep。
type testClock struct {
	mu  sync.Mutex
	now time.Time
	mr  *miniredis.Miniredis
}

// Now 返回当前时刻。
func (c *testClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

// advance 同时推进本地时钟和 miniredis 的内部时钟。
// 两边都要推: 条目过期看的是 ZSET score 里的时间戳, key 过期看的是 Redis 的 TTL。
func (c *testClock) advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
	c.mr.FastForward(d)
}

// newTestRoutes 起一个内存 Redis 并返回路由表与配套的可控时钟。
func newTestRoutes(t *testing.T, ttl time.Duration) (*RouteTable, *testClock) {
	t.Helper()

	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })

	rt, err := NewRouteTable(rdb, ttl)
	if err != nil {
		t.Fatalf("创建路由表失败: %v", err)
	}

	clock := &testClock{now: time.Now(), mr: mr}
	rt.now = clock.Now
	return rt, clock
}

// deviceNames 抽出路由结果里的设备名并排序, 便于稳定断言。
func deviceNames(routes []Route) []string {
	names := make([]string, 0, len(routes))
	for _, r := range routes {
		names = append(names, r.DeviceID)
	}
	sort.Strings(names)
	return names
}

// TestRouteBindAndUnbind 测试路由的登记与摘除
//
// 【功能点】验证基本的登记、查询、摘除闭环
// 【测试流程】
// 1. 登记一台设备, 断言能查到且实例 ID 正确
// 2. 摘除它, 断言查不到
func TestRouteBindAndUnbind(t *testing.T) {
	rt, _ := newTestRoutes(t, time.Minute)
	ctx := context.Background()

	// 步骤 1
	if err := rt.Bind(ctx, 2, "phone", "gw-1"); err != nil {
		t.Fatalf("登记失败: %v", err)
	}
	routes, err := rt.Lookup(ctx, 2)
	if err != nil {
		t.Fatalf("查询失败: %v", err)
	}
	if len(routes) != 1 || routes[0].DeviceID != "phone" || routes[0].InstanceID != "gw-1" {
		t.Fatalf("路由内容不对: %+v", routes)
	}

	// 步骤 2: 正常关闭时主动摘除, 对方的在线状态立刻变准, 不用干等 TTL
	if err := rt.Unbind(ctx, 2, "phone", "gw-1"); err != nil {
		t.Fatalf("摘除失败: %v", err)
	}
	routes, err = rt.Lookup(ctx, 2)
	if err != nil {
		t.Fatalf("查询失败: %v", err)
	}
	if len(routes) != 0 {
		t.Fatalf("摘除后不应还有路由: %+v", routes)
	}
}

// TestRouteMultiDevice 测试多端登录
//
// 【功能点】验证同一用户的多台设备各自独立, 摘一台不影响另一台
// 【测试流程】
// 1. 同一用户登记手机、Pad、网页三台设备
// 2. 断言三条路由都在
// 3. 只摘掉 Pad, 断言另外两条不受影响
func TestRouteMultiDevice(t *testing.T) {
	rt, _ := newTestRoutes(t, time.Minute)
	ctx := context.Background()

	// 步骤 1
	for _, d := range []string{"phone", "pad", "web"} {
		if err := rt.Bind(ctx, 2, d, "gw-1"); err != nil {
			t.Fatalf("登记 %s 失败: %v", d, err)
		}
	}

	// 步骤 2
	routes, err := rt.Lookup(ctx, 2)
	if err != nil {
		t.Fatalf("查询失败: %v", err)
	}
	if got := deviceNames(routes); len(got) != 3 {
		t.Fatalf("应当有 3 台设备在线, 实际 %v", got)
	}

	// 步骤 3
	if err := rt.Unbind(ctx, 2, "pad", "gw-1"); err != nil {
		t.Fatalf("摘除失败: %v", err)
	}
	routes, err = rt.Lookup(ctx, 2)
	if err != nil {
		t.Fatalf("查询失败: %v", err)
	}
	got := deviceNames(routes)
	if len(got) != 2 || got[0] != "phone" || got[1] != "web" {
		t.Fatalf("摘一台不该影响其余设备, 实际 %v", got)
	}
}

// TestRouteExpiresWithoutHeartbeat 测试路由过期
//
// 【功能点】验证没有心跳续期的条目会自动过期, 不会永远残留成「假在线」
// 【测试流程】
// 1. 用很短的 TTL 登记两台设备
// 2. 把时间推进到超过 TTL
// 3. 断言两条路由都查不到了
func TestRouteExpiresWithoutHeartbeat(t *testing.T) {
	rt, clock := newTestRoutes(t, 10*time.Second)
	ctx := context.Background()

	// 步骤 1
	for _, d := range []string{"phone", "web"} {
		if err := rt.Bind(ctx, 2, d, "gw-1"); err != nil {
			t.Fatalf("登记失败: %v", err)
		}
	}

	// 步骤 2: 进程被 kill 时不会走摘除逻辑, 只能靠 TTL 兜底
	clock.advance(11 * time.Second)

	// 步骤 3
	routes, err := rt.Lookup(ctx, 2)
	if err != nil {
		t.Fatalf("查询失败: %v", err)
	}
	if len(routes) != 0 {
		t.Fatalf("超过 TTL 后不应还算在线, 实际 %+v", routes)
	}
}

// TestRouteHeartbeatRenews 测试心跳续期
//
// 【功能点】验证重复 Bind 就是续期, 心跳正常的连接不会被误判离线
// 【测试流程】
// 1. 登记一台设备, TTL 10 秒
// 2. 推进 6 秒后发一次心跳(再 Bind 一次)
// 3. 再推进 6 秒, 断言它依然在线(累计 12 秒 > TTL, 靠续期活下来)
func TestRouteHeartbeatRenews(t *testing.T) {
	rt, clock := newTestRoutes(t, 10*time.Second)
	ctx := context.Background()

	// 步骤 1
	if err := rt.Bind(ctx, 2, "phone", "gw-1"); err != nil {
		t.Fatalf("登记失败: %v", err)
	}

	// 步骤 2: Bind 天然幂等, 心跳不需要单独的续期接口
	clock.advance(6 * time.Second)
	if err := rt.Bind(ctx, 2, "phone", "gw-1"); err != nil {
		t.Fatalf("续期失败: %v", err)
	}

	// 步骤 3
	clock.advance(6 * time.Second)
	routes, err := rt.Lookup(ctx, 2)
	if err != nil {
		t.Fatalf("查询失败: %v", err)
	}
	if len(routes) != 1 {
		t.Fatalf("心跳续期过的连接应当仍然在线, 实际 %+v", routes)
	}
}

// TestRouteRebindToAnotherInstance 测试换实例重连
//
// 【功能点】验证同一设备连到新实例后, 旧实例的残留路由会随 TTL 消失
// 【测试流程】
// 1. 设备连在 gw-1 上
// 2. 设备改连 gw-2(旧连接没来得及摘除, 模拟 gw-1 进程被 kill)
// 3. 断言此刻两条路由并存 —— 这正是「路由表里有不等于真的在线」的由来
// 4. 推进时间越过 gw-1 那条的 TTL, 断言只剩 gw-2
func TestRouteRebindToAnotherInstance(t *testing.T) {
	rt, clock := newTestRoutes(t, 10*time.Second)
	ctx := context.Background()

	// 步骤 1 & 2
	if err := rt.Bind(ctx, 2, "phone", "gw-1"); err != nil {
		t.Fatalf("登记失败: %v", err)
	}
	clock.advance(6 * time.Second)
	if err := rt.Bind(ctx, 2, "phone", "gw-2"); err != nil {
		t.Fatalf("登记失败: %v", err)
	}

	// 步骤 3: 服务端会同时往两个实例推, 其中一次注定是白推 —— 所以才需要
	// Delivery ACK 来确认「到底哪一次真的送到了」
	routes, err := rt.Lookup(ctx, 2)
	if err != nil {
		t.Fatalf("查询失败: %v", err)
	}
	if len(routes) != 2 {
		t.Fatalf("残留路由应当与新路由并存, 实际 %+v", routes)
	}

	// 步骤 4
	clock.advance(5 * time.Second)
	routes, err = rt.Lookup(ctx, 2)
	if err != nil {
		t.Fatalf("查询失败: %v", err)
	}
	if len(routes) != 1 || routes[0].InstanceID != "gw-2" {
		t.Fatalf("残留路由过期后应只剩新实例, 实际 %+v", routes)
	}
}
