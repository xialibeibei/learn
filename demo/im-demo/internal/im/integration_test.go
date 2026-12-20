// Package im 私信端到端测试
//
// ==================== 测试说明 ====================
// 本文件把真实的长连接网关、SSE 传输、业务服务和重推 worker 串起来跑,
// 只有存储层用内存版替身, 不需要任何外部依赖。
//
// 测试覆盖内容：
// 1. 在线用户通过真实 SSE 连接收到推送, 且 seq 与服务端返回的一致
// 2. 客户端收到后回 Delivery ACK, 重推 worker 不再重复推送
// 3. 客户端不回 ACK 时, 重推 worker 会沿同一条连接再推一次
// 4. 离线期间的消息一条不丢: 重连后 hello 带出 maxSeq, sync 全部补齐
// 5. 推送丢失(客户端主动忽略)后, sync 仍能把消息补回来
//
// 运行测试：go test -v ./internal/im/ -run Integration
// ==================================================
package im

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"im-demo/internal/gateway"
	"im-demo/internal/store"
)

// memRoutes 是内存版路由表, 给真实网关用。
type memRoutes struct {
	mu     sync.Mutex
	routes map[int64][]store.Route
}

func newMemRoutes() *memRoutes {
	return &memRoutes{routes: make(map[int64][]store.Route)}
}

func (m *memRoutes) Bind(_ context.Context, userID int64, deviceID, instanceID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, r := range m.routes[userID] {
		if r.DeviceID == deviceID && r.InstanceID == instanceID {
			return nil
		}
	}
	m.routes[userID] = append(m.routes[userID], store.Route{DeviceID: deviceID, InstanceID: instanceID})
	return nil
}

func (m *memRoutes) Unbind(_ context.Context, userID int64, deviceID, instanceID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	kept := m.routes[userID][:0]
	for _, r := range m.routes[userID] {
		if r.DeviceID != deviceID || r.InstanceID != instanceID {
			kept = append(kept, r)
		}
	}
	m.routes[userID] = kept
	return nil
}

func (m *memRoutes) Lookup(_ context.Context, userID int64) ([]store.Route, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]store.Route(nil), m.routes[userID]...), nil
}

// env 是一套端到端测试环境。
type env struct {
	svc    *Service
	store  *fakeStore
	gw     *gateway.Gateway
	server *httptest.Server
}

// newEnv 组装真实网关 + 真实服务 + 内存存储, 并起一个 SSE 服务端。
func newEnv(t *testing.T) *env {
	t.Helper()

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	st := newFakeStore()

	gw, err := gateway.New(newMemRoutes(), gateway.Options{
		InstanceID:        "gw-1",
		HeartbeatInterval: time.Hour, // 测试里不需要心跳干扰断言
		SendBuffer:        16,
	}, logger)
	if err != nil {
		t.Fatalf("创建网关失败: %v", err)
	}

	svc, err := NewService(st, st, st, gw, &fakeIDs{}, Options{
		MaxContentLen: 100, SyncPageSize: 50, HistoryPageSize: 20,
	}, logger)
	if err != nil {
		t.Fatalf("创建服务失败: %v", err)
	}

	// 一个极简的 /connect: 查 maxSeq 后把连接交给网关
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		userID, err := strconv.ParseInt(r.URL.Query().Get("userId"), 10, 64)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		maxSeq, err := svc.MaxSeq(r.Context(), userID)
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		_ = gw.Serve(r.Context(), w, userID, r.URL.Query().Get("deviceId"), maxSeq)
	}))
	t.Cleanup(server.Close)

	return &env{svc: svc, store: st, gw: gw, server: server}
}

// sseClient 是一条真实的 SSE 客户端连接。
type sseClient struct {
	events chan *gateway.Envelope
	// hello 是建连时收到的第一条事件, 里面带着服务端当前的最大 seq
	hello  *gateway.Envelope
	cancel context.CancelFunc
	done   chan struct{}
}

// connect 建立 SSE 连接并把事件解析后丢进 channel。
func (e *env) connect(t *testing.T, userID int64, deviceID string) *sseClient {
	t.Helper()

	ctx, cancel := context.WithCancel(context.Background())
	url := e.server.URL + "/connect?userId=" + itoa(userID) + "&deviceId=" + deviceID
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		cancel()
		t.Fatalf("构造请求失败: %v", err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		cancel()
		t.Fatalf("建立连接失败: %v", err)
	}

	c := &sseClient{events: make(chan *gateway.Envelope, 64), cancel: cancel, done: make(chan struct{})}
	go func() {
		defer close(c.done)
		defer func() { _ = resp.Body.Close() }()
		scanner := bufio.NewScanner(resp.Body)
		for scanner.Scan() {
			payload, ok := strings.CutPrefix(scanner.Text(), "data: ")
			if !ok {
				continue
			}
			var ev gateway.Envelope
			if err := json.Unmarshal([]byte(payload), &ev); err != nil {
				continue
			}
			select {
			case c.events <- &ev:
			default:
			}
		}
	}()

	// 等 hello 到达, 确保连接已经在网关登记完毕
	hello := c.next(t)
	if hello.Type != gateway.EventHello {
		t.Fatalf("首条事件应当是 hello, 实际 %+v", hello)
	}
	c.hello = hello
	return c
}

// next 取下一条事件, 超时即失败。
func (c *sseClient) next(t *testing.T) *gateway.Envelope {
	t.Helper()
	select {
	case ev := <-c.events:
		return ev
	case <-time.After(3 * time.Second):
		t.Fatal("等待推送事件超时")
		return nil
	}
}

// expectNothing 断言在给定时间内没有新事件。
func (c *sseClient) expectNothing(t *testing.T, d time.Duration) {
	t.Helper()
	select {
	case ev := <-c.events:
		t.Fatalf("不应再收到推送, 却收到了 %+v", ev)
	case <-time.After(d):
	}
}

// close 断开连接。
func (c *sseClient) close() {
	c.cancel()
	<-c.done
}

// waitOffline 等到网关确实把这个用户的连接摘干净。
//
// 客户端那边的 close 只是断开了 TCP, 服务端要等 Serve 从阻塞中返回、跑完
// defer 里的注销逻辑, 才真的算离线。不等这一下, 后续「离线时发消息」的断言会飘。
func (e *env) waitOffline(t *testing.T, userID int64) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if len(e.gw.LocalDevices(userID)) == 0 {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("等待用户离线超时")
}

// itoa 是 strconv.FormatInt 的短写法, 只为让用例读起来清爽些。
func itoa(n int64) string { return strconv.FormatInt(n, 10) }

// TestIntegrationPushAndAckStopsRedeliver 测试推送与 ACK 的完整闭环
//
// 【功能点】验证在线用户实时收到推送, 回 ACK 之后不再被重推
// 【测试流程】
// 1. 用户 2 建立 SSE 长连接
// 2. 用户 1 发一条消息, 断言用户 2 通过长连接收到, 且 seq 与 Server ACK 一致
// 3. 用户 2 回 Delivery ACK
// 4. 跑一轮重推, 断言什么都没扫到, 长连接上也没有重复推送
func TestIntegrationPushAndAckStopsRedeliver(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()

	// 步骤 1
	c := e.connect(t, 2, "phone")
	defer c.close()

	// 步骤 2
	sent := send(t, e.svc, 1, 2, "c-1", "在吗")
	got := c.next(t)
	if got.Type != gateway.EventMessage || got.Seq != sent.ReceiverSeq {
		t.Fatalf("推送内容不对, 期望 seq=%d, 实际 %+v", sent.ReceiverSeq, got)
	}
	if got.Message.Content != "在吗" {
		t.Fatalf("消息内容不对: %+v", got.Message)
	}

	// 步骤 3
	if _, err := e.svc.AckDelivery(ctx, 2, []int64{got.Seq}); err != nil {
		t.Fatalf("ACK 失败: %v", err)
	}

	// 步骤 4
	worker := newTestRedeliver(t, e.store, pusherOf(e), 3)
	stats, err := worker.RunOnce(ctx)
	if err != nil {
		t.Fatalf("重推失败: %v", err)
	}
	if stats.Scanned != 0 {
		t.Fatalf("已 ACK 的消息不该再被扫到, 实际 %+v", stats)
	}
	c.expectNothing(t, 200*time.Millisecond)
}

// TestIntegrationRedeliverWhenAckMissing 测试没等到 ACK 时的重推
//
// 【功能点】验证客户端收到却没回 ACK 时, 服务端会沿同一条连接再推一次
// 【测试流程】
// 1. 用户 2 建立连接
// 2. 用户 1 发一条消息, 用户 2 收到但**不回 ACK**(模拟落地前崩溃)
// 3. 跑一轮重推, 断言同一条消息又被推了一次
func TestIntegrationRedeliverWhenAckMissing(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()

	// 步骤 1 & 2
	c := e.connect(t, 2, "phone")
	defer c.close()

	sent := send(t, e.svc, 1, 2, "c-1", "在吗")
	first := c.next(t)
	if first.Seq != sent.ReceiverSeq {
		t.Fatalf("首次推送 seq 不对: %+v", first)
	}

	// 步骤 3: 这一段补的正是「服务端交给了长连接, 客户端却没落地」的漏洞。
	// 用例里的 ACK 超时是 1ms, 这里等一下让首次推送越过这个窗口。
	time.Sleep(5 * time.Millisecond)
	stats, err := newTestRedeliver(t, e.store, pusherOf(e), 3).RunOnce(ctx)
	if err != nil {
		t.Fatalf("重推失败: %v", err)
	}
	if stats.Pushed != 1 {
		t.Fatalf("没等到 ACK 应当重推一次, 实际 %+v", stats)
	}
	again := c.next(t)
	if again.Seq != sent.ReceiverSeq {
		t.Fatalf("重推的应当还是同一条, 实际 %+v", again)
	}
}

// TestIntegrationOfflineMessagesRecoveredBySync 测试离线期间的消息不丢
//
// 【功能点】验证离线时收到的消息在重连后被 sync 完整补齐
// 【测试流程】
// 1. 用户 2 先连一次再断开, 模拟退出登录
// 2. 离线期间用户 1 连发三条
// 3. 用户 2 重连, 断言 hello 里的 maxSeq 反映了积压
// 4. 用户 2 从本地水位 0 发起 sync, 断言三条一条不少且有序
func TestIntegrationOfflineMessagesRecoveredBySync(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()

	// 步骤 1
	c := e.connect(t, 2, "phone")
	c.close()
	e.waitOffline(t, 2)

	// 步骤 2: 人不在线, 推送必然全部落空
	var lastSeq int64
	for i := 0; i < 3; i++ {
		res := send(t, e.svc, 1, 2, "c-"+itoa(int64(i)), "离线消息")
		if res.Push.Delivered() {
			t.Fatal("用户已离线, 不应被判为送达")
		}
		lastSeq = res.ReceiverSeq
	}

	// 步骤 3
	c2 := e.connect(t, 2, "phone")
	defer c2.close()
	if c2.hello.MaxSeq != lastSeq {
		t.Fatalf("hello 应当带出服务端最大 seq %d, 实际 %d", lastSeq, c2.hello.MaxSeq)
	}

	// 步骤 4: 这就是「不丢」的最终依据 —— 推送一次没成功, 消息照样一条不少
	page, err := e.svc.Sync(ctx, 2, 0, 50)
	if err != nil {
		t.Fatalf("同步失败: %v", err)
	}
	if len(page.Items) != 3 {
		t.Fatalf("应当补回 3 条, 实际 %d 条", len(page.Items))
	}
	for i := 1; i < len(page.Items); i++ {
		if page.Items[i].Seq <= page.Items[i-1].Seq {
			t.Fatal("补回的消息必须按 seq 升序")
		}
	}
	if page.NextSeq != lastSeq {
		t.Fatalf("同步后的水位应为 %d, 实际 %d", lastSeq, page.NextSeq)
	}
}

// TestIntegrationDroppedPushRecoveredBySync 测试推送丢失后的自愈
//
// 【功能点】验证客户端漏掉一条推送后, 靠空洞检测 + sync 能完整补回
// 【测试流程】
// 1. 用户 2 在线, 连发三条消息
// 2. 客户端只认前两条, 第三条当作弱网丢失(不消费也不 ACK)
// 3. 以「本地水位停在第一条」为前提发起 sync
// 4. 断言第二、三条都被补回
func TestIntegrationDroppedPushRecoveredBySync(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()

	// 步骤 1
	c := e.connect(t, 2, "phone")
	defer c.close()

	var seqs []int64
	for i := 0; i < 3; i++ {
		res := send(t, e.svc, 1, 2, "c-"+itoa(int64(i)), "消息")
		seqs = append(seqs, res.ReceiverSeq)
	}

	// 步骤 2: 客户端只处理了第一条, 后面两条相当于在网络上丢了
	first := c.next(t)
	if first.Seq != seqs[0] {
		t.Fatalf("第一条推送 seq 不对: %+v", first)
	}

	// 步骤 3 & 4: 客户端发现本地水位和收到的 seq 对不上就会走到这里
	page, err := e.svc.Sync(ctx, 2, seqs[0], 50)
	if err != nil {
		t.Fatalf("同步失败: %v", err)
	}
	if len(page.Items) != 2 {
		t.Fatalf("应当补回 2 条, 实际 %d 条", len(page.Items))
	}
	if page.Items[0].Seq != seqs[1] || page.Items[1].Seq != seqs[2] {
		t.Fatalf("补回的 seq 不对: %+v", page.Items)
	}
}

// pusherOf 取出环境里的真实网关当推送器。
func pusherOf(e *env) Pusher { return e.gw }
