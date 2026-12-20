// Package gateway 是长连接网关。
//
// 对应文档 short-video-platform.md §2.2 完整时序图里的 GW 参与者, 以及
// §2.4「③ 服务端 -> 接收方」整段。更完整的长连接扩缩容讨论在另一篇
// websocket-scaling.md 里, 本包只实现私信链路用得到的那部分。
//
// 它只负责一件事: 把消息尽快送到还连着的客户端手上。注意「尽快」而不是「可靠」——
// 网关是加速层, 不是可靠性的来源。真正保证不丢的是客户端的 sync 补偿拉取,
// 所以这里所有失败路径的处理方式都一样: 记下来, 然后放弃, 交给 sync。
//
// demo 用 SSE(Server-Sent Events) 而不是 WebSocket, 理由有三个:
//   - 纯标准库就能实现, 不引入任何第三方依赖
//   - 用 curl -N 就能直接观察推送, 不需要写客户端也能做实验
//   - 私信推送本就是服务端单向下行, 上行走普通 HTTP 接口更清晰
//
// 换成 WebSocket 只需要替换 [Gateway.Serve] 里的写出方式, 其余逻辑完全不变。
package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"im-demo/internal/model"
	"im-demo/internal/store"
)

// 推送事件类型。
const (
	// EventHello 连接建立时的第一条事件, 带上服务端当前的最大 seq,
	// 客户端拿它和本地水位一比就知道自己落后了多少。
	// 这是文档 §2.5「空洞检测」在刚上线、本地水位还无从比对时的入口。
	EventHello = "hello"
	// EventMessage 一条新消息
	EventMessage = "message"
	// EventHeartbeat 心跳, 兼做路由续期的触发点
	EventHeartbeat = "heartbeat"
)

// Envelope 是推送给客户端的一条事件。
type Envelope struct {
	Type string `json:"type"`
	// Seq 是这条消息在**接收者**收件箱中的位置, 客户端靠它做空洞检测(文档 §2.5)
	Seq int64 `json:"seq,omitempty"`
	// MaxSeq 只在 hello 事件里出现, 表示服务端侧当前的最大 seq
	MaxSeq  int64          `json:"maxSeq,omitempty"`
	Message *model.Message `json:"message,omitempty"`
	SentAt  int64          `json:"sentAt"`
}

// Routes 是路由表依赖, 抽成接口便于测试时替换。
type Routes interface {
	Bind(ctx context.Context, userID int64, deviceID, instanceID string) error
	Unbind(ctx context.Context, userID int64, deviceID, instanceID string) error
	Lookup(ctx context.Context, userID int64) ([]store.Route, error)
}

// Options 是网关配置。
type Options struct {
	InstanceID        string
	HeartbeatInterval time.Duration
	SendBuffer        int
}

// Gateway 管理本机的长连接, 并通过路由表让别的实例知道谁连在这里。
type Gateway struct {
	instanceID string
	routes     Routes
	heartbeat  time.Duration
	buffer     int
	logger     *slog.Logger

	mu sync.RWMutex
	// conns 是本机连接表: userID -> deviceID -> 连接
	conns map[int64]map[string]*conn
}

// New 创建网关。
func New(routes Routes, opts Options, logger *slog.Logger) (*Gateway, error) {
	if routes == nil {
		return nil, errors.New("路由表不能为空")
	}
	if opts.InstanceID == "" {
		return nil, errors.New("网关实例 ID 不能为空")
	}
	if opts.HeartbeatInterval <= 0 {
		return nil, fmt.Errorf("心跳间隔必须大于 0, 当前 %s", opts.HeartbeatInterval)
	}
	if opts.SendBuffer <= 0 {
		return nil, fmt.Errorf("发送缓冲必须大于 0, 当前 %d", opts.SendBuffer)
	}
	if logger == nil {
		logger = slog.Default()
	}
	return &Gateway{
		instanceID: opts.InstanceID,
		routes:     routes,
		heartbeat:  opts.HeartbeatInterval,
		buffer:     opts.SendBuffer,
		logger:     logger,
		conns:      make(map[int64]map[string]*conn),
	}, nil
}

// conn 是一条本机长连接。
type conn struct {
	userID   int64
	deviceID string
	ch       chan *Envelope
	closed   chan struct{}
	once     sync.Once
}

// close 关闭连接, 可重复调用。
func (c *conn) close() {
	c.once.Do(func() { close(c.closed) })
}

// Serve 接管一条 SSE 长连接, 直到客户端断开或服务关闭才返回。
//
// 完整流程:
//  1. 在本机连接表里登记, 同一设备重连时踢掉旧连接
//  2. 在路由表里登记「这个用户的这台设备连在本实例上」
//  3. 送出 hello 事件, 把服务端当前最大 seq 告诉客户端
//  4. 循环写出推送事件, 并按心跳间隔续期路由
//  5. 退出时清理本机连接表和路由表
//
// maxSeq 由调用方查好传进来: 网关不碰数据库, 保持职责单一。
func (g *Gateway) Serve(ctx context.Context, w http.ResponseWriter, userID int64, deviceID string, maxSeq int64) error {
	if userID <= 0 || deviceID == "" {
		return fmt.Errorf("userID 与 deviceID 都不能为空")
	}

	// 步骤 1
	c := &conn{
		userID:   userID,
		deviceID: deviceID,
		ch:       make(chan *Envelope, g.buffer),
		closed:   make(chan struct{}),
	}
	g.register(c)

	// 步骤 2
	if err := g.routes.Bind(ctx, userID, deviceID, g.instanceID); err != nil {
		g.unregister(c)
		return err
	}
	defer func() {
		// 路由表的 member 是 deviceID|instanceID, 同一设备重连时新旧连接算出来的
		// 完全是同一个值。所以旧连接退出时**不能**无条件摘路由 —— 那样会把新连接
		// 刚登记的那条删掉, 之后推送全部落空, 直到下一次心跳才恢复。
		// unregister 返回自己是否还占着连接表, 只有还占着的才是该摘路由的人。
		if !g.unregister(c) {
			return
		}
		// 用独立的 context: 走到这里时请求的 ctx 多半已经取消了, 拿它去摘路由必然失败
		cleanCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if err := g.routes.Unbind(cleanCtx, userID, deviceID, g.instanceID); err != nil {
			g.logger.Warn("摘除路由失败", slog.Int64("userId", userID), slog.String("err", err.Error()))
		}
	}()

	// 步骤 3: SSE 响应头。关掉代理缓冲, 否则 nginx 之类会把事件攒着一起发
	h := w.Header()
	h.Set("Content-Type", "text/event-stream; charset=utf-8")
	h.Set("Cache-Control", "no-cache")
	h.Set("Connection", "keep-alive")
	h.Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)

	rc := http.NewResponseController(w)
	if err := writeEvent(w, rc, &Envelope{Type: EventHello, MaxSeq: maxSeq, SentAt: time.Now().UnixMilli()}); err != nil {
		return err
	}

	// 步骤 4
	ticker := time.NewTicker(g.heartbeat)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return nil
		case <-c.closed:
			// 同一设备重连, 旧连接被踢
			return nil
		case env := <-c.ch:
			if err := writeEvent(w, rc, env); err != nil {
				// 写失败说明对端已经没了。不用做任何补救: 消息还在收件箱里,
				// 未送达标记也还是 0, 对方下次上线 sync 就能拿到。
				g.logger.Info("长连接写出失败, 转由 sync 补齐",
					slog.Int64("userId", userID), slog.String("err", err.Error()))
				return nil
			}
		case <-ticker.C:
			if err := writeEvent(w, rc, &Envelope{Type: EventHeartbeat, SentAt: time.Now().UnixMilli()}); err != nil {
				return nil
			}
			// 心跳同时给路由续期。Bind 就是幂等的续期操作, 不需要单独的 refresh
			if err := g.routes.Bind(ctx, userID, deviceID, g.instanceID); err != nil {
				g.logger.Warn("路由续期失败", slog.Int64("userId", userID), slog.String("err", err.Error()))
			}
		}
	}
}

// PushResult 描述一次推送的去向, 便于在实验中看清「消息到底推没推出去」。
type PushResult struct {
	// Online 是路由表里登记的在线连接数
	Online int `json:"online"`
	// Local 是本机成功写进发送缓冲的连接数
	Local int `json:"local"`
	// Remote 是挂在其他网关实例上的连接数。
	// 生产上要按 instanceID 做一次跨机转发(RPC 或 MQ 广播), demo 只统计不转发。
	Remote int `json:"remote"`
	// Dropped 是因为发送缓冲已满而丢弃的次数
	Dropped int `json:"dropped"`
}

// Delivered 表示这次推送至少真的写出去了一条。
func (r PushResult) Delivered() bool { return r.Local > 0 }

// Push 把一条事件推给指定用户的所有在线设备。
//
// 对应文档 §2.2 时序图里的 alt 分支「在线 -> GW->>B: 推送消息」。
// 图里的 else 离线分支(走厂商推送通道)本 demo 没做, 见 README 第 8 节。
//
// 三种「推不出去」都不做任何补救, 因为它们本来就不该由推送兜底:
//   - 路由表里没有   -> 对方离线, 消息躺在收件箱里等 sync
//   - 挂在别的实例   -> demo 不做跨机转发
//   - 发送缓冲已满   -> 客户端消费太慢, 丢掉这次推送也比阻塞投递流程强
func (g *Gateway) Push(ctx context.Context, userID int64, env *Envelope) (PushResult, error) {
	var res PushResult
	if env == nil {
		return res, errors.New("推送事件不能为空")
	}

	routes, err := g.routes.Lookup(ctx, userID)
	if err != nil {
		return res, err
	}
	res.Online = len(routes)

	for _, rt := range routes {
		if rt.InstanceID != g.instanceID {
			res.Remote++
			continue
		}
		c := g.lookupLocal(userID, rt.DeviceID)
		if c == nil {
			// 路由表说连在本机, 本机却找不到 —— 典型的残留路由, 等 TTL 自己过期
			continue
		}
		select {
		case c.ch <- env:
			res.Local++
		default:
			res.Dropped++
			g.logger.Warn("发送缓冲已满, 丢弃本次推送",
				slog.Int64("userId", userID), slog.String("deviceId", rt.DeviceID))
		}
	}
	return res, nil
}

// LocalDevices 返回某个用户挂在本机的设备列表, 供调试接口使用。
func (g *Gateway) LocalDevices(userID int64) []string {
	g.mu.RLock()
	defer g.mu.RUnlock()

	devices := make([]string, 0, len(g.conns[userID]))
	for device := range g.conns[userID] {
		devices = append(devices, device)
	}
	return devices
}

// InstanceID 返回本网关实例标识。
func (g *Gateway) InstanceID() string { return g.instanceID }

// register 登记本机连接, 同一设备重连时踢掉旧的。
func (g *Gateway) register(c *conn) {
	g.mu.Lock()
	defer g.mu.Unlock()

	byDevice, ok := g.conns[c.userID]
	if !ok {
		byDevice = make(map[string]*conn)
		g.conns[c.userID] = byDevice
	}
	if old, exists := byDevice[c.deviceID]; exists {
		// 弱网下客户端经常在旧连接还没被服务端察觉时就重连了。
		// 不踢掉旧连接的话, 推送会发到那条已经没人读的连接上, 白白丢一次。
		old.close()
	}
	byDevice[c.deviceID] = c
}

// unregister 摘除本机连接, 返回摘除前这条连接是否还占着连接表。
//
// 返回值决定调用方要不要去摘路由表: 被重连顶掉的旧连接返回 false,
// 此刻占位的是新连接, 路由该留给它。
func (g *Gateway) unregister(c *conn) (owned bool) {
	g.mu.Lock()
	defer g.mu.Unlock()

	defer c.close()

	byDevice, ok := g.conns[c.userID]
	if !ok {
		return false
	}
	// 只有当前连接还是自己时才删, 否则会把重连后的新连接误删
	if cur, exists := byDevice[c.deviceID]; exists && cur == c {
		delete(byDevice, c.deviceID)
		owned = true
	}
	if len(byDevice) == 0 {
		delete(g.conns, c.userID)
	}
	return owned
}

// lookupLocal 查本机连接。
func (g *Gateway) lookupLocal(userID int64, deviceID string) *conn {
	g.mu.RLock()
	defer g.mu.RUnlock()
	return g.conns[userID][deviceID]
}

// writeEvent 按 SSE 格式写出一条事件并立即 flush。
//
// flush 不能省: net/http 默认会缓冲响应, 不刷出去的话客户端要等缓冲满了才收到,
// 「实时推送」就成了「批量推送」。
func writeEvent(w http.ResponseWriter, rc *http.ResponseController, env *Envelope) error {
	payload, err := json.Marshal(env)
	if err != nil {
		return fmt.Errorf("序列化推送事件失败: %w", err)
	}
	if _, err := fmt.Fprintf(w, "event: %s\ndata: %s\n\n", env.Type, payload); err != nil {
		return err
	}
	return rc.Flush()
}
