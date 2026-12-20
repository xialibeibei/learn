// Command bench 是秒杀压测客户端, 用来实际验证「不超卖」。
//
// 它做四件事:
//  1. 重置活动到初始状态
//  2. 用 -c 个并发发出 -n 个请求(每个请求一个独立用户, 模拟真实抢购)
//  3. 异步模式下轮询各请求的最终结果
//  4. 拉取对账报告, 判断是否超卖、两侧库存是否漂移
//
// 用法:
//
//	go run ./cmd/bench -n 10000 -c 200                # 同步正确实现, 不超卖
//	go run ./cmd/bench -n 10000 -c 200 -mode async    # MQ 削峰, 不超卖
//	go run ./cmd/bench -n 2000  -c 200 -mode naive    # 错误实现, 会真的超卖
package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"sync"
	"sync/atomic"
	"time"
)

// options 压测参数。
type options struct {
	baseURL      string
	total        int
	concurrent   int
	activityID   int64
	mode         string
	timeout      time.Duration
	skipReset    bool
	settleWait   time.Duration
	pollInterval time.Duration
}

// result 统计各类结果的次数。
type result struct {
	success      atomic.Int64 // 同步模式下单成功
	queued       atomic.Int64 // 异步模式入队成功
	soldOut      atomic.Int64
	userLimit    atomic.Int64
	processing   atomic.Int64
	stockNotInit atomic.Int64
	asyncOff     atomic.Int64
	other        atomic.Int64
	transport    atomic.Int64

	// 异步模式下轮询到的最终状态
	settledSuccess atomic.Int64
	settledFailed  atomic.Int64
	unsettled      atomic.Int64

	// 入队成功的请求号, 供轮询阶段使用
	mu         sync.Mutex
	queuedReqs []string
}

// addQueued 记录一个已入队的请求号。
func (r *result) addQueued(requestID string) {
	r.mu.Lock()
	r.queuedReqs = append(r.queuedReqs, requestID)
	r.mu.Unlock()
}

// report 与服务端 /stats 的响应结构对应。
type report struct {
	ActivityID  int64 `json:"activityId"`
	Total       int64 `json:"total"`
	DBRemain    int64 `json:"dbRemain"`
	OrderCount  int64 `json:"orderCount"`
	SoldQty     int64 `json:"soldQty"`
	RedisRemain int64 `json:"redisRemain"`
	Oversold    bool  `json:"oversold"`
	Drift       bool  `json:"drift"`
	Consistent  bool  `json:"consistent"`
	// PendingClose 是待关单队列长度。压测刚结束时它应当等于订单数
	// (所有订单都还没付款), 等过 payExpire 之后应当归零
	PendingClose int64 `json:"pendingClose"`
}

// pollResult 与服务端 /result 的响应结构对应。
type pollResult struct {
	RequestID string `json:"requestId"`
	Status    string `json:"status"`
	OrderNo   string `json:"orderNo"`
	Code      string `json:"code"`
}

func main() {
	opts := parseFlags()

	client := &http.Client{
		Timeout: opts.timeout,
		Transport: &http.Transport{
			MaxIdleConns:        opts.concurrent * 2,
			MaxIdleConnsPerHost: opts.concurrent * 2,
			MaxConnsPerHost:     opts.concurrent * 2,
		},
	}

	if !opts.skipReset {
		if err := resetActivity(client, opts); err != nil {
			fmt.Fprintf(os.Stderr, "重置活动失败: %v\n", err)
			os.Exit(1)
		}
		fmt.Printf("活动 %d 已重置\n", opts.activityID)
	}

	before, err := fetchStats(client, opts)
	if err != nil {
		fmt.Fprintf(os.Stderr, "获取压测前对账数据失败: %v\n", err)
		os.Exit(1)
	}
	fmt.Printf("压测前: 总库存=%d, DB 剩余=%d, Redis 剩余=%d\n\n",
		before.Total, before.DBRemain, before.RedisRemain)

	res := runBench(client, opts)

	// 异步模式下请求只是入队, 必须等消费者把队列消化完才能对账
	if opts.mode == "async" {
		waitSettled(client, opts, res)
	} else {
		time.Sleep(500 * time.Millisecond)
	}

	after, err := fetchStats(client, opts)
	if err != nil {
		fmt.Fprintf(os.Stderr, "获取压测后对账数据失败: %v\n", err)
		os.Exit(1)
	}

	printSummary(opts, res, after)

	// 超卖或库存对不上时以非 0 退出, 方便接进 CI
	if after.Oversold || !after.Consistent {
		os.Exit(1)
	}
}

// parseFlags 解析并校验命令行参数。
func parseFlags() options {
	var opts options
	flag.StringVar(&opts.baseURL, "url", "http://127.0.0.1:8080", "秒杀服务地址")
	flag.IntVar(&opts.total, "n", 10000, "总请求数")
	flag.IntVar(&opts.concurrent, "c", 200, "并发数")
	flag.Int64Var(&opts.activityID, "activity", 1, "活动 id")
	flag.StringVar(&opts.mode, "mode", "safe",
		"下单模式: safe(同步正确实现) / async(MQ 削峰) / naive(错误实现, 会超卖)")
	flag.DurationVar(&opts.timeout, "timeout", 10*time.Second, "单个请求超时")
	flag.BoolVar(&opts.skipReset, "skip-reset", false, "跳过压测前的活动重置")
	flag.DurationVar(&opts.settleWait, "settle-wait", 60*time.Second, "异步模式下等待队列消化完的最长时间")
	flag.DurationVar(&opts.pollInterval, "poll-interval", 500*time.Millisecond, "异步模式下轮询结果的间隔")
	flag.Parse()

	if opts.total <= 0 || opts.concurrent <= 0 {
		fmt.Fprintln(os.Stderr, "-n 与 -c 必须大于 0")
		os.Exit(2)
	}
	if opts.concurrent > opts.total {
		opts.concurrent = opts.total
	}
	switch opts.mode {
	case "safe", "async", "naive":
	default:
		fmt.Fprintln(os.Stderr, "-mode 只能是 safe、async 或 naive")
		os.Exit(2)
	}
	return opts
}

// runBench 用固定并发发出全部请求。
//
// 每个请求使用**独立的 userId**: 秒杀活动限购 1 件, 若所有请求共用一个用户,
// 唯一索引会把它们全部挡掉, 就测不出库存竞争了。
func runBench(client *http.Client, opts options) *result {
	res := &result{}
	tasks := make(chan int, opts.concurrent)

	var wg sync.WaitGroup
	wg.Add(opts.concurrent)
	for i := 0; i < opts.concurrent; i++ {
		go func() {
			defer wg.Done()
			for seq := range tasks {
				doOne(client, opts, seq, res)
			}
		}()
	}

	start := time.Now()
	for i := 1; i <= opts.total; i++ {
		tasks <- i
	}
	close(tasks)
	wg.Wait()
	elapsed := time.Since(start)

	fmt.Printf("发出 %d 个请求, 并发 %d, 耗时 %s, 约 %.0f QPS\n",
		opts.total, opts.concurrent, elapsed.Round(time.Millisecond),
		float64(opts.total)/elapsed.Seconds())
	if opts.mode == "async" {
		fmt.Printf("异步模式: 接口只负责入队, 上面的耗时是**入队**耗时, 不含落库\n")
	}
	fmt.Println()
	return res
}

// requestIDOf 生成确定性的请求号, 便于轮询阶段复用。
func requestIDOf(opts options, seq int) string {
	return fmt.Sprintf("bench-%d-%d", opts.activityID, seq)
}

// doOne 发出单个秒杀请求并归类结果。
func doOne(client *http.Client, opts options, seq int, res *result) {
	requestID := requestIDOf(opts, seq)
	body, err := json.Marshal(map[string]any{
		"activityId": opts.activityID,
		"userId":     seq,
		"qty":        1,
		"requestId":  requestID,
		"mode":       opts.mode,
	})
	if err != nil {
		res.transport.Add(1)
		return
	}

	resp, err := client.Post(opts.baseURL+"/seckill", "application/json", bytes.NewReader(body))
	if err != nil {
		res.transport.Add(1)
		return
	}
	defer func() { _ = resp.Body.Close() }()

	payload, err := io.ReadAll(resp.Body)
	if err != nil {
		res.transport.Add(1)
		return
	}

	switch resp.StatusCode {
	case http.StatusOK:
		res.success.Add(1)
		return
	case http.StatusAccepted:
		// 202 有两种含义: 异步入队成功, 或同步模式下的「处理中」
		var ok struct {
			Queued bool `json:"queued"`
		}
		_ = json.Unmarshal(payload, &ok)
		if ok.Queued {
			res.queued.Add(1)
			res.addQueued(requestID)
		} else {
			res.processing.Add(1)
		}
		return
	}

	var e struct {
		Code string `json:"code"`
	}
	_ = json.Unmarshal(payload, &e)
	switch e.Code {
	case "SOLD_OUT":
		res.soldOut.Add(1)
	case "USER_LIMIT_EXCEEDED":
		res.userLimit.Add(1)
	case "PROCESSING":
		res.processing.Add(1)
	case "STOCK_NOT_INIT":
		res.stockNotInit.Add(1)
	case "ASYNC_DISABLED":
		res.asyncOff.Add(1)
	default:
		res.other.Add(1)
	}
}

// waitSettled 轮询所有已入队请求的最终结果。
//
// 这一步模拟真实前端的行为: 拿到「排队中」之后带退避地轮询, 直到拿到确定结论。
func waitSettled(client *http.Client, opts options, res *result) {
	res.mu.Lock()
	pending := append([]string(nil), res.queuedReqs...)
	res.mu.Unlock()

	if len(pending) == 0 {
		return
	}
	fmt.Printf("等待 %d 个排队请求出结果(最长 %s)...\n", len(pending), opts.settleWait)

	deadline := time.Now().Add(opts.settleWait)
	for len(pending) > 0 && time.Now().Before(deadline) {
		time.Sleep(opts.pollInterval)

		var stillPending []string
		var mu sync.Mutex

		// 用固定并发查询, 避免一次性打出成千上万个请求
		tasks := make(chan string, opts.concurrent)
		var wg sync.WaitGroup
		wg.Add(opts.concurrent)
		for i := 0; i < opts.concurrent; i++ {
			go func() {
				defer wg.Done()
				for requestID := range tasks {
					status := pollOne(client, opts, requestID)
					switch status {
					case "SUCCESS":
						res.settledSuccess.Add(1)
					case "FAILED":
						res.settledFailed.Add(1)
					default:
						mu.Lock()
						stillPending = append(stillPending, requestID)
						mu.Unlock()
					}
				}
			}()
		}
		for _, requestID := range pending {
			tasks <- requestID
		}
		close(tasks)
		wg.Wait()

		pending = stillPending
		fmt.Printf("  剩余排队中: %d\n", len(pending))
	}

	res.unsettled.Store(int64(len(pending)))
	fmt.Println()
}

// pollOne 查询单个请求的处理结果, 返回状态字符串。
func pollOne(client *http.Client, opts options, requestID string) string {
	url := fmt.Sprintf("%s/result?activityId=%d&requestId=%s", opts.baseURL, opts.activityID, requestID)
	resp, err := client.Get(url)
	if err != nil {
		return "QUEUED"
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return "QUEUED"
	}

	var r pollResult
	if err := json.NewDecoder(resp.Body).Decode(&r); err != nil {
		return "QUEUED"
	}
	return r.Status
}

// resetActivity 调用管理接口把活动恢复到初始状态。
func resetActivity(client *http.Client, opts options) error {
	url := fmt.Sprintf("%s/admin/reset?activityId=%d", opts.baseURL, opts.activityID)
	resp, err := client.Post(url, "application/json", nil)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		payload, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("状态码 %d: %s", resp.StatusCode, payload)
	}
	return nil
}

// fetchStats 拉取对账报告。
func fetchStats(client *http.Client, opts options) (*report, error) {
	url := fmt.Sprintf("%s/stats?activityId=%d", opts.baseURL, opts.activityID)
	resp, err := client.Get(url)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		payload, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("状态码 %d: %s", resp.StatusCode, payload)
	}

	var r report
	if err := json.NewDecoder(resp.Body).Decode(&r); err != nil {
		return nil, err
	}
	return &r, nil
}

// printSummary 打印请求结果分布与对账结论。
func printSummary(opts options, res *result, after *report) {
	fmt.Println("请求结果分布")
	fmt.Println("------------------------------------------")
	if opts.mode == "async" {
		fmt.Printf("  入队成功        : %d\n", res.queued.Load())
	} else {
		fmt.Printf("  下单成功        : %d\n", res.success.Load())
	}
	fmt.Printf("  已售罄          : %d\n", res.soldOut.Load())
	fmt.Printf("  超过限购        : %d\n", res.userLimit.Load())
	fmt.Printf("  处理中          : %d\n", res.processing.Load())
	fmt.Printf("  库存未初始化    : %d\n", res.stockNotInit.Load())
	if n := res.asyncOff.Load(); n > 0 {
		fmt.Printf("  异步未启用      : %d  <- 请把 config.yaml 的 rocketmq.enabled 设为 true\n", n)
	}
	fmt.Printf("  其他业务错误    : %d\n", res.other.Load())
	fmt.Printf("  网络/传输错误   : %d\n", res.transport.Load())

	if opts.mode == "async" {
		fmt.Println("\n异步结果轮询")
		fmt.Println("------------------------------------------")
		fmt.Printf("  最终成功        : %d\n", res.settledSuccess.Load())
		fmt.Printf("  最终失败        : %d\n", res.settledFailed.Load())
		fmt.Printf("  超时仍在排队    : %d\n", res.unsettled.Load())
	}

	fmt.Println("\n对账结果")
	fmt.Println("------------------------------------------")
	fmt.Printf("  模式            : %s\n", opts.mode)
	fmt.Printf("  活动总库存      : %d\n", after.Total)
	fmt.Printf("  订单数          : %d\n", after.OrderCount)
	fmt.Printf("  已售数量        : %d\n", after.SoldQty)
	fmt.Printf("  DB 剩余库存     : %d\n", after.DBRemain)
	fmt.Printf("  Redis 剩余库存  : %d\n", after.RedisRemain)
	fmt.Printf("  待关单任务      : %d\n", after.PendingClose)

	fmt.Println("\n结论")
	fmt.Println("------------------------------------------")
	fmt.Printf("  是否超卖        : %s\n", verdict(after.Oversold, "是(严重事故)", "否"))
	fmt.Printf("  两侧库存漂移    : %s\n", verdict(after.Drift, "是(需要排查)", "否"))
	fmt.Printf("  已售+剩余=总量  : %s\n", verdict(!after.Consistent, "否(库存对不上)", "是"))
}

// verdict 按条件返回对应文案。
func verdict(bad bool, whenBad, whenGood string) string {
	if bad {
		return whenBad
	}
	return whenGood
}
