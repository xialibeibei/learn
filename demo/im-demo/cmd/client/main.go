// Command client 是一个模拟客户端, 用来演示「消息不丢」中属于客户端的那一半。
//
// 对应文档 short-video-platform.md 里属于客户端的那几节:
//   - §2.4「① 发送方 -> 服务端」  [client.runSender] 的重发带同一个 clientMsgId
//   - §2.5 空洞检测              [receiver.onMessage] 的步骤 2
//   - §2.6 不重复与有序          [receiver.store] 按 msgId 去重
//   - §2.2 时序图「B->>B: 按 msg_id 去重, 写本地库」再回 ② Delivery ACK 的顺序
//
// 服务端做得再对, 客户端不配合也照样丢消息。这个程序实现了四件必做的事:
//
//  1. 收到推送先写本地库, 写完才回 Delivery ACK
//  2. 按 seq 做空洞检测, 发现断层立刻 sync 补齐
//  3. 按 msgId 去重 —— 推送和 sync 必然重叠, 重复是常态
//  4. 上线、重连、定时切前台都主动 sync 一次
//
// 用法:
//
//	# 接收端: 连长连接收消息
//	go run ./cmd/client -user 2 -device phone
//
//	# 故意丢弃一半推送, 观察 sync 如何把消息补回来
//	go run ./cmd/client -user 2 -device phone -drop-push 0.5
//
//	# 从不回 Delivery ACK, 观察服务端的重推
//	go run ./cmd/client -user 2 -device phone -no-ack
//
//	# 发送端: 用同一个 clientMsgId 重发三次, 观察幂等
//	go run ./cmd/client -user 1 -send-to 2 -text "在吗" -retry 3
package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"math/rand"
	"net/http"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"
)

func main() {
	var (
		server   = flag.String("server", "http://127.0.0.1:8082", "服务地址")
		userID   = flag.Int64("user", 0, "我的用户 ID")
		deviceID = flag.String("device", "phone", "设备标识, 多端登录靠它区分")

		sendTo = flag.Int64("send-to", 0, "发送模式: 目标用户 ID")
		text   = flag.String("text", "hello", "发送模式: 消息内容")
		retry  = flag.Int("retry", 1, "发送模式: 用同一个 clientMsgId 重发几次")

		dropPush     = flag.Float64("drop-push", 0, "接收模式: 按该概率丢弃推送, 模拟弱网")
		noAck        = flag.Bool("no-ack", false, "接收模式: 从不回 Delivery ACK")
		syncInterval = flag.Duration("sync-interval", 30*time.Second, "接收模式: 定时 sync 的间隔, 模拟切回前台")
	)
	flag.Parse()

	if *userID <= 0 {
		log.Fatal("必须指定 -user")
	}

	c := &client{server: strings.TrimRight(*server, "/"), userID: *userID, http: &http.Client{}}

	if *sendTo > 0 {
		if err := c.runSender(*sendTo, *text, *retry); err != nil {
			log.Fatalf("发送失败: %v", err)
		}
		return
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	r := &receiver{
		client:       c,
		deviceID:     *deviceID,
		dropPush:     *dropPush,
		noAck:        *noAck,
		syncInterval: *syncInterval,
		localDB:      make(map[int64]struct{}),
	}
	r.run(ctx)
}

// client 是一个极简的 HTTP 客户端。
type client struct {
	server string
	userID int64
	http   *http.Client
}

// ---------------------------------------------------------------- 发送端

// runSender 演示发送方的重发逻辑。
//
// 对应文档 §2.4「① 发送方 -> 服务端」那四条, 逐条对照:
// 先写本地库标「发送中」(下面第一行注释)、超时重发、**重发带同一个 clientMsgId**、
// 彻底失败不静默丢弃。demo 只把第三条做成了可观察的实验(-retry)。
//
// 要点只有一个: 重发必须带**同一个 clientMsgId**。
// 每次重发都生成新 ID 的话, 服务端会认为是几条不同的消息, 对方直接被刷屏。
// 生产上还要配指数退避和次数上限, 彻底失败后把消息留在本地标记为「发送失败」,
// 提供手动重发入口 —— 永远不要静默丢弃。
func (c *client) runSender(receiverID int64, text string, retry int) error {
	// 真实客户端这里应当先写本地库、状态标记为「发送中」, 界面立刻乐观渲染
	clientMsgID := fmt.Sprintf("c-%d-%d", c.userID, time.Now().UnixNano())
	fmt.Printf("clientMsgId = %s\n", clientMsgID)

	for i := 1; i <= retry; i++ {
		body := map[string]any{
			"senderId":    c.userID,
			"receiverId":  receiverID,
			"clientMsgId": clientMsgID,
			"content":     text,
		}
		var resp struct {
			Code string `json:"code"`
			Data struct {
				MsgID      int64 `json:"msgId"`
				SenderSeq  int64 `json:"senderSeq"`
				Duplicated bool  `json:"duplicated"`
				Push       struct {
					Online int `json:"online"`
					Local  int `json:"local"`
				} `json:"push"`
			} `json:"data"`
			Message string `json:"message"`
		}
		if err := c.postJSON("/messages", body, &resp); err != nil {
			return err
		}
		if resp.Code != "OK" {
			return fmt.Errorf("服务端返回 %s: %s", resp.Code, resp.Message)
		}

		// 收到 Server ACK 才能把本地那条从「发送中」改成「已发送」
		fmt.Printf("第 %d 次: msgId=%d senderSeq=%d duplicated=%t 推送到 %d/%d 个在线连接\n",
			i, resp.Data.MsgID, resp.Data.SenderSeq, resp.Data.Duplicated,
			resp.Data.Push.Local, resp.Data.Push.Online)
	}
	return nil
}

// ---------------------------------------------------------------- 接收端

// receiver 是接收端, 客户端侧的可靠性全在这里。
type receiver struct {
	*client
	deviceID     string
	dropPush     float64
	noAck        bool
	syncInterval time.Duration

	mu      sync.Mutex
	lastSeq int64
	// localDB 模拟客户端本地数据库, 用来按 msgId 去重
	localDB map[int64]struct{}
}

// event 是一条 SSE 事件。
type event struct {
	Type    string `json:"type"`
	Seq     int64  `json:"seq"`
	MaxSeq  int64  `json:"maxSeq"`
	Message struct {
		MsgID    int64  `json:"msgId"`
		SenderID int64  `json:"senderId"`
		Content  string `json:"content"`
		MsgType  int    `json:"msgType"`
	} `json:"message"`
}

// run 是接收端主循环: 连接 -> 收推送 -> 断线重连, 每次重连都先 sync 对齐。
func (r *receiver) run(ctx context.Context) {
	fmt.Printf("用户 %d 设备 %s 启动, 丢包率 %.0f%%, 回 ACK: %t\n",
		r.userID, r.deviceID, r.dropPush*100, !r.noAck)

	// 定时 sync, 模拟 App 切回前台。它是最后一道保险:
	// 哪怕推送全丢、重推全失败, 到点这一拉也能把消息补齐。
	go r.periodicSync(ctx)

	for ctx.Err() == nil {
		if err := r.connect(ctx); err != nil && ctx.Err() == nil {
			fmt.Printf("[连接断开] %v, 1 秒后重连\n", err)
			select {
			case <-ctx.Done():
			case <-time.After(time.Second):
			}
		}
	}
	fmt.Println("退出")
}

// connect 建立 SSE 长连接并消费事件。
func (r *receiver) connect(ctx context.Context) error {
	url := fmt.Sprintf("%s/connect?userId=%d&deviceId=%s", r.server, r.userID, r.deviceID)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	resp, err := r.http.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("连接失败, 状态码 %d", resp.StatusCode)
	}
	fmt.Println("[已连接]")

	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 0, 64*1024), 1<<20)
	for scanner.Scan() {
		line := scanner.Text()
		// SSE 的事件体在 "data: " 这一行, "event: " 行和空行直接跳过
		payload, ok := strings.CutPrefix(line, "data: ")
		if !ok {
			continue
		}
		var ev event
		if err := json.Unmarshal([]byte(payload), &ev); err != nil {
			continue
		}
		r.handle(ctx, &ev)
	}
	if err := scanner.Err(); err != nil {
		return err
	}
	return io.EOF
}

// handle 处理一条推送事件。
func (r *receiver) handle(ctx context.Context, ev *event) {
	switch ev.Type {
	case "hello":
		// 连上后第一件事: 拿服务端的 maxSeq 和本地水位比一比, 落后就补
		fmt.Printf("[hello] 服务端 maxSeq=%d, 本地 lastSeq=%d\n", ev.MaxSeq, r.snapshot())
		if ev.MaxSeq > r.snapshot() {
			r.sync(ctx, "上线对齐")
		}
	case "heartbeat":
		// 心跳只用来确认连接还活着, 不携带业务含义
	case "message":
		r.onMessage(ctx, ev)
	}
}

// onMessage 处理一条推送来的消息, 这里集中了客户端侧的三条铁律。
//
// 步骤 2 是文档 §2.5「空洞检测」那三行伪代码的直译:
//
//	本地 last_seq = 100
//	收到推送 seq = 101   -> 连续, 直接入库
//	收到推送 seq = 105   -> 中间断了! 立刻发起 sync(100), 把 101~105 全拉回来
//
// 完整流程:
//  1. 模拟弱网丢包: 丢掉的推送不做任何处理, 看它最后怎么被补回来
//  2. 空洞检测: seq 不连续说明中间漏了, 立刻 sync
//  3. 落本地库并去重, 完成后才回 Delivery ACK
func (r *receiver) onMessage(ctx context.Context, ev *event) {
	// 步骤 1
	if r.dropPush > 0 && rand.Float64() < r.dropPush {
		fmt.Printf("[丢弃推送] seq=%d (模拟弱网, 等 sync 补齐)\n", ev.Seq)
		return
	}

	// 步骤 2: 本地水位 + 1 才是期望的下一条, 对不上就是中间漏了。
	// 这个机制让「推送丢失」从永久损失变成可自愈的问题。
	last := r.snapshot()
	if ev.Seq > last+1 {
		fmt.Printf("[空洞] 本地 lastSeq=%d 却收到 seq=%d, 中间漏了 %d 条\n", last, ev.Seq, ev.Seq-last-1)
		r.sync(ctx, "空洞补齐")
		return
	}

	// 步骤 3
	r.store(ev.Seq, ev.Message.MsgID, ev.Message.SenderID, ev.Message.Content, ev.Message.MsgType, "推送")
	r.ack(ctx, []int64{ev.Seq})
}

// sync 增量拉取, 把本地水位对齐到服务端。
//
// 拉到的消息同样要走本地去重和 Delivery ACK —— 推送和 sync 必然重叠,
// 同一条消息被处理两次是常态, 不是异常。
func (r *receiver) sync(ctx context.Context, reason string) {
	for {
		last := r.snapshot()
		url := fmt.Sprintf("%s/sync?userId=%d&lastSeq=%d", r.server, r.userID, last)

		var resp struct {
			Code string `json:"code"`
			Data struct {
				Items []struct {
					Seq     int64 `json:"seq"`
					Message struct {
						MsgID    int64  `json:"msgId"`
						SenderID int64  `json:"senderId"`
						Content  string `json:"content"`
						MsgType  int    `json:"msgType"`
					} `json:"message"`
				} `json:"items"`
				NextSeq int64 `json:"nextSeq"`
				HasMore bool  `json:"hasMore"`
			} `json:"data"`
		}
		if err := r.getJSON(ctx, url, &resp); err != nil {
			fmt.Printf("[sync 失败] %v\n", err)
			return
		}
		if len(resp.Data.Items) == 0 {
			return
		}

		fmt.Printf("[sync-%s] 从 %d 补回 %d 条\n", reason, last, len(resp.Data.Items))
		seqs := make([]int64, 0, len(resp.Data.Items))
		for _, it := range resp.Data.Items {
			r.store(it.Seq, it.Message.MsgID, it.Message.SenderID, it.Message.Content, it.Message.MsgType, "sync")
			seqs = append(seqs, it.Seq)
		}
		r.ack(ctx, seqs)

		if !resp.Data.HasMore {
			return
		}
	}
}

// periodicSync 定时同步, 模拟 App 切回前台。
func (r *receiver) periodicSync(ctx context.Context) {
	ticker := time.NewTicker(r.syncInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			r.sync(ctx, "定时")
		}
	}
}

// store 把消息写进「本地库」, 按 msgId 去重, 并推进本地水位。
//
// 对应文档 §2.6 表格第二行「客户端收到重复推送 -> 按 msg_id 本地去重」,
// 括号里那句「重复是常态, 不是异常」正是下面那条 else 分支存在的理由。
func (r *receiver) store(seq, msgID, senderID int64, content string, msgType int, from string) {
	r.mu.Lock()
	defer r.mu.Unlock()

	if _, exists := r.localDB[msgID]; exists {
		// 重复不是异常。推送和 sync 的结果必然重叠, 客户端必须自己去重。
		fmt.Printf("[重复] seq=%d msgId=%d 已在本地, 忽略\n", seq, msgID)
	} else {
		r.localDB[msgID] = struct{}{}
		label := "收到"
		if msgType == 9 {
			label = "撤回"
		}
		fmt.Printf("[%s-%s] seq=%d from=%d: %s\n", label, from, seq, senderID, content)
	}
	// 水位只前进不后退
	if seq > r.lastSeq {
		r.lastSeq = seq
	}
}

// ack 上报 Delivery ACK。
//
// 必须在本地库写完之后才调 —— 顺序反了就是在告诉服务端「我收到了」,
// 而客户端其实随时可能在落地前崩掉。
func (r *receiver) ack(ctx context.Context, seqs []int64) {
	if r.noAck || len(seqs) == 0 {
		return
	}
	body := map[string]any{"userId": r.userID, "seqs": seqs}
	var resp struct {
		Code string `json:"code"`
	}
	if err := r.postJSONCtx(ctx, "/ack/delivery", body, &resp); err != nil {
		// ACK 丢了不算事故: 服务端会重推, 客户端按 msgId 去重即可
		fmt.Printf("[ACK 失败] %v\n", err)
	}
}

// snapshot 读取当前本地水位。
func (r *receiver) snapshot() int64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.lastSeq
}

// ---------------------------------------------------------------- HTTP 辅助

// postJSON 发 POST 请求。
func (c *client) postJSON(path string, body, out any) error {
	return c.postJSONCtx(context.Background(), path, body, out)
}

// postJSONCtx 发带 context 的 POST 请求。
func (c *client) postJSONCtx(ctx context.Context, path string, body, out any) error {
	payload, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.server+path, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	return json.NewDecoder(resp.Body).Decode(out)
}

// getJSON 发 GET 请求。
func (c *client) getJSON(ctx context.Context, url string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	return json.NewDecoder(resp.Body).Decode(out)
}
