// Package gateway 长连接网关测试
//
// ==================== 测试说明 ====================
// 本文件用假路由表和 httptest 验证网关行为, 不需要任何外部依赖。
//
// 测试覆盖内容：
// 1. 在线用户能收到推送, 离线用户不会
// 2. 挂在其他实例上的连接只统计不投递(demo 不做跨机转发)
// 3. 发送缓冲满时丢弃推送而不是阻塞投递流程
// 4. 同一设备重连时旧连接被踢掉, 推送不会发到僵尸连接上
// 5. 路由表残留时("说在本机, 本机却没有")不会误判成已送达
// 6. SSE 输出格式: 建连先发 hello, 且带上服务端 maxSeq
//
// 运行测试：go test -v ./internal/gateway/
// ==================================================
package gateway

import (
	"context"
	"io"
	"log/slog"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"im-demo/internal/store"
)

// fakeRoutes 是内存版路由表, 可以直接摆出各种想要的路由状态。
type fakeRoutes struct {
	mu     sync.Mutex
	routes map[int64][]store.Route
}

func newFakeRoutes() *fakeRoutes {
	return &fakeRoutes{routes: make(map[int64][]store.Route)}
}

func (f *fakeRoutes) Bind(_ context.Context, userID int64, deviceID, instanceID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, r := range f.routes[userID] {
		if r.DeviceID == deviceID && r.InstanceID == instanceID {
			return nil
		}
	}
	f.routes[userID] = append(f.routes[userID], store.Route{DeviceID: deviceID, InstanceID: instanceID})
	return nil
}

func (f *fakeRoutes) Unbind(_ context.Context, userID int64, deviceID, instanceID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	kept := f.routes[userID][:0]
	for _, r := range f.routes[userID] {
		if r.DeviceID == deviceID && r.InstanceID == instanceID {
			continue
		}
		kept = append(kept, r)
	}
	f.routes[userID] = kept
	return nil
}

func (f *fakeRoutes) Lookup(_ context.Context, userID int64) ([]store.Route, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]store.Route(nil), f.routes[userID]...), nil
}

// newTestGateway 创建一个网关, 心跳设得很长以免干扰断言。
func newTestGateway(t *testing.T, buffer int) (*Gateway, *fakeRoutes) {
	t.Helper()

	routes := newFakeRoutes()
	gw, err := New(routes, Options{
		InstanceID:        "gw-1",
		HeartbeatInterval: time.Hour,
		SendBuffer:        buffer,
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("创建网关失败: %v", err)
	}
	return gw, routes
}

// serveInBackground 起一条后台 SSE 连接, 返回响应记录器和停止函数。
func serveInBackground(t *testing.T, gw *Gateway, userID int64, deviceID string, maxSeq int64) (*httptest.ResponseRecorder, context.CancelFunc, *sync.WaitGroup) {
	t.Helper()

	rec := httptest.NewRecorder()
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		_ = gw.Serve(ctx, rec, userID, deviceID, maxSeq)
	}()

	// 等连接登记完成, 否则后面的推送会因为「还没注册」而落空
	waitFor(t, func() bool { return len(gw.LocalDevices(userID)) > 0 })
	return rec, cancel, &wg
}

// waitFor 轮询等待条件成立, 避免用固定 sleep 让测试变慢又不稳。
func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("等待条件超时")
}

// TestPushToOnlineAndOffline 测试在线与离线两种去向
//
// 【功能点】验证在线用户能收到推送, 离线用户的推送结果为空
// 【测试流程】
// 1. 用户 2 建立连接
// 2. 推一条给用户 2, 断言 local=1
// 3. 推一条给从未连接过的用户 3, 断言全部计数为 0
func TestPushToOnlineAndOffline(t *testing.T) {
	gw, _ := newTestGateway(t, 8)
	ctx := context.Background()

	// 步骤 1
	_, cancel, wg := serveInBackground(t, gw, 2, "phone", 0)
	defer func() { cancel(); wg.Wait() }()

	// 步骤 2
	res, err := gw.Push(ctx, 2, &Envelope{Type: EventMessage, Seq: 1})
	if err != nil {
		t.Fatalf("推送失败: %v", err)
	}
	if res.Local != 1 || !res.Delivered() {
		t.Fatalf("在线用户应当收到推送, 实际 %+v", res)
	}

	// 步骤 3: 离线不是错误, 消息躺在收件箱里等 sync 就好
	res, err = gw.Push(ctx, 3, &Envelope{Type: EventMessage, Seq: 1})
	if err != nil {
		t.Fatalf("推送失败: %v", err)
	}
	if res.Online != 0 || res.Delivered() {
		t.Fatalf("离线用户不应被判为送达, 实际 %+v", res)
	}
}

// TestPushToRemoteInstance 测试跨实例连接
//
// 【功能点】验证挂在其他网关实例上的连接只统计不投递
// 【测试流程】
// 1. 直接在路由表里塞一条属于 gw-2 的路由
// 2. 推送, 断言 remote=1 且 local=0
func TestPushToRemoteInstance(t *testing.T) {
	gw, routes := newTestGateway(t, 8)
	ctx := context.Background()

	// 步骤 1
	if err := routes.Bind(ctx, 2, "phone", "gw-2"); err != nil {
		t.Fatalf("登记路由失败: %v", err)
	}

	// 步骤 2: 生产上这里要按 instanceID 做一次跨机转发, demo 只统计
	res, err := gw.Push(ctx, 2, &Envelope{Type: EventMessage, Seq: 1})
	if err != nil {
		t.Fatalf("推送失败: %v", err)
	}
	if res.Remote != 1 || res.Local != 0 || res.Delivered() {
		t.Fatalf("跨实例连接不该算本机送达, 实际 %+v", res)
	}
}

// TestPushDropsWhenBufferFull 测试发送缓冲满时的丢弃策略
//
// 【功能点】验证慢客户端不会阻塞投递流程
// 【测试流程】
// 1. 用容量为 1 的缓冲建立连接, 且不消费(用一个不 flush 的假 writer 卡住)
// 2. 连续推送直到缓冲塞满
// 3. 断言出现 dropped 而不是卡死
func TestPushDropsWhenBufferFull(t *testing.T) {
	gw, routes := newTestGateway(t, 1)
	ctx := context.Background()

	// 步骤 1: 不真的建连, 只往连接表里塞一条谁也不读的连接, 模拟卡住的慢客户端
	c := &conn{userID: 2, deviceID: "phone", ch: make(chan *Envelope, 1), closed: make(chan struct{})}
	gw.register(c)
	if err := routes.Bind(ctx, 2, "phone", "gw-1"); err != nil {
		t.Fatalf("登记路由失败: %v", err)
	}

	// 步骤 2 & 3
	var dropped int
	for i := 0; i < 5; i++ {
		res, err := gw.Push(ctx, 2, &Envelope{Type: EventMessage, Seq: int64(i)})
		if err != nil {
			t.Fatalf("推送失败: %v", err)
		}
		dropped += res.Dropped
	}
	if dropped == 0 {
		t.Fatal("缓冲塞满后应当出现丢弃, 而不是阻塞投递流程")
	}
}

// TestReconnectKicksOldConnection 测试同设备重连
//
// 【功能点】验证旧连接被踢掉, 推送不会发到已经没人读的僵尸连接上
// 【测试流程】
// 1. 用户 2 的手机建立连接
// 2. 同一设备再连一次
// 3. 断言旧连接被关闭, 本机只剩一条该设备的连接
func TestReconnectKicksOldConnection(t *testing.T) {
	gw, _ := newTestGateway(t, 8)

	// 步骤 1
	old := &conn{userID: 2, deviceID: "phone", ch: make(chan *Envelope, 1), closed: make(chan struct{})}
	gw.register(old)

	// 步骤 2: 弱网下客户端常在服务端还没察觉旧连接已死时就重连了。
	// 这里不能复用 serveInBackground 的等待条件 —— 连接表里本来就有一条,
	// 「设备数大于 0」立刻就成立, 会在新连接注册之前就放行。
	rec := httptest.NewRecorder()
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		_ = gw.Serve(ctx, rec, 2, "phone", 0)
	}()
	defer func() { cancel(); wg.Wait() }()

	// 步骤 3: 不踢掉旧连接的话, 推送会发到那条已经没人读的连接上, 白白丢一次
	waitFor(t, func() bool {
		select {
		case <-old.closed:
			return true
		default:
			return false
		}
	})
	if got := gw.LocalDevices(2); len(got) != 1 {
		t.Fatalf("同一设备只应保留一条连接, 实际 %v", got)
	}
}

// TestReconnectKeepsRouteBound 测试重连后路由仍然在册
//
// 【功能点】验证旧连接退出时的清理动作不会摘掉新连接刚登记的路由
// 【测试流程】
// 1. 建立第一条真实连接(会走完整的 Serve, 带 defer Unbind)
// 2. 同设备再建一条, 旧连接被踢, 其 Serve 返回并执行清理
// 3. 等旧连接彻底退出后, 断言路由表里依然有这台设备
// 4. 推一条消息, 断言新连接能收到
//
// 这里是踩过的坑: 路由表的 member 是 deviceID|instanceID, 新旧连接完全相同,
// 旧连接的 Unbind 会把新连接刚 Bind 的那条删掉, 之后推送全部落空。
func TestReconnectKeepsRouteBound(t *testing.T) {
	gw, routes := newTestGateway(t, 8)

	// 步骤 1
	_, cancelOld, wgOld := serveInBackground(t, gw, 2, "phone", 0)
	defer cancelOld()

	// 步骤 2
	rec := httptest.NewRecorder()
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		_ = gw.Serve(ctx, rec, 2, "phone", 0)
	}()
	defer func() { cancel(); wg.Wait() }()

	// 步骤 3: 等旧连接的 Serve 完全返回, 它的 defer 清理才算跑完
	wgOld.Wait()
	got, err := routes.Lookup(context.Background(), 2)
	if err != nil {
		t.Fatalf("查询路由失败: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("重连后路由应保留 1 条, 实际 %v", got)
	}

	// 步骤 4: 路由还在, 推送才能真正落到新连接上
	res, err := gw.Push(context.Background(), 2, &Envelope{Type: EventMessage, Seq: 1})
	if err != nil {
		t.Fatalf("推送失败: %v", err)
	}
	if !res.Delivered() {
		t.Fatalf("新连接应能收到推送, 实际 %+v", res)
	}
}

// TestStaleRouteIsNotCountedAsDelivered 测试残留路由
//
// 【功能点】验证「路由表说在本机、本机却查不到」时不会误判为已送达
// 【测试流程】
// 1. 只在路由表里登记, 不建立真实连接
// 2. 推送, 断言 online=1 但 local=0、未送达
func TestStaleRouteIsNotCountedAsDelivered(t *testing.T) {
	gw, routes := newTestGateway(t, 8)
	ctx := context.Background()

	// 步骤 1: 进程被 kill 后路由会残留到 TTL 到期, 这是常态
	if err := routes.Bind(ctx, 2, "phone", "gw-1"); err != nil {
		t.Fatalf("登记路由失败: %v", err)
	}

	// 步骤 2: 误判成已送达的话, 重推就不会发生, 消息只能干等下次 sync
	res, err := gw.Push(ctx, 2, &Envelope{Type: EventMessage, Seq: 1})
	if err != nil {
		t.Fatalf("推送失败: %v", err)
	}
	if res.Online != 1 || res.Local != 0 || res.Delivered() {
		t.Fatalf("残留路由不该算送达, 实际 %+v", res)
	}
}

// TestServeSendsHelloWithMaxSeq 测试建连时的 hello 事件
//
// 【功能点】验证 SSE 输出格式正确, 且第一条事件带上服务端 maxSeq
// 【测试流程】
// 1. 建立连接, maxSeq 传 42
// 2. 断言响应头是 text/event-stream
// 3. 断言响应体里有 hello 事件且 maxSeq 为 42
func TestServeSendsHelloWithMaxSeq(t *testing.T) {
	gw, _ := newTestGateway(t, 8)

	// 步骤 1
	rec, cancel, wg := serveInBackground(t, gw, 2, "phone", 42)
	cancel()
	wg.Wait()

	// 步骤 2
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		t.Fatalf("Content-Type 应为 text/event-stream, 实际 %q", ct)
	}

	// 步骤 3: 客户端拿 maxSeq 和本地水位一比, 就知道离线期间落后了多少
	body := rec.Body.String()
	if !strings.Contains(body, "event: hello") || !strings.Contains(body, `"maxSeq":42`) {
		t.Fatalf("首条事件应当是带 maxSeq 的 hello, 实际输出:\n%s", body)
	}
}
