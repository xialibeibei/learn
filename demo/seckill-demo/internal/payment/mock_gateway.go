package payment

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync/atomic"
	"time"

	"github.com/redis/go-redis/v9"
)

// mockChannelKey 返回模拟渠道存放交易记录的 key。
func mockChannelKey(orderNo string) string {
	return fmt.Sprintf("seckill:mockchannel:%s", orderNo)
}

// mockRecord 是模拟渠道里的一笔交易。
type mockRecord struct {
	Status         ChannelStatus `json:"status"`
	ChannelTradeNo string        `json:"channelTradeNo"`
	AmountFen      int64         `json:"amountFen"`
	PaidAtMilli    int64         `json:"paidAtMilli"`
}

// MockGateway 是用 Redis 模拟的支付渠道, 仅供 demo 演示。
//
// 它存在的意义是能构造出真实渠道下很难复现、但线上一定会遇到的场景:
//
//	渠道已收款而本地仍是未支付  ->  回调丢了, 靠主动查单补偿
//	渠道查不通                  ->  关单必须暂停, 不能误关已付款订单
//
// 用 Redis 而不是进程内 map, 是为了让「渠道」独立于服务进程存在:
// 重启服务后那笔交易还在, 更接近真实渠道的行为。
type MockGateway struct {
	cli *redis.Client
	ttl time.Duration

	// unavailable 用于模拟渠道故障, 通过管理接口切换
	unavailable atomic.Bool
}

// NewMockGateway 创建模拟支付渠道。
func NewMockGateway(cli *redis.Client, ttl time.Duration) (*MockGateway, error) {
	if cli == nil {
		return nil, errors.New("redis 客户端不能为空")
	}
	if ttl <= 0 {
		return nil, fmt.Errorf("交易保留时长必须大于 0, 当前 %s", ttl)
	}
	return &MockGateway{cli: cli, ttl: ttl}, nil
}

// Name 返回渠道标识。
func (g *MockGateway) Name() string { return "mock" }

// SetUnavailable 切换渠道可用性, 用于演示「查不通时不能关单」。
func (g *MockGateway) SetUnavailable(down bool) { g.unavailable.Store(down) }

// Unavailable 返回渠道当前是否被置为不可用。
func (g *MockGateway) Unavailable() bool { return g.unavailable.Load() }

// ErrTradeClosed 交易已被渠道关闭, 不能再支付。
var ErrTradeClosed = errors.New("渠道交易已关闭, 无法支付")

// payScript 模拟渠道收款: 已关闭的交易拒绝支付, 其余情况写入成功记录。
//
// 用 Lua 而不是「先 GET 再 SET」, 是为了让「关闭」与「支付」这对互斥操作
// 在渠道侧真正原子化 —— 真实渠道内部也必然有这样一把锁,
// 否则关单和付款并发时会两边都成功, 那本地做什么校验都救不回来。
var payScript = redis.NewScript(`
local raw = redis.call('GET', KEYS[1])
if raw then
  local rec = cjson.decode(raw)
  if rec.status == 'CLOSED' then
    return 'CLOSED'
  end
  if rec.status == 'SUCCESS' then
    -- 重复支付直接返回已有记录, 模拟渠道自身的幂等
    return raw
  end
end
redis.call('SET', KEYS[1], ARGV[1], 'PX', ARGV[2])
return ARGV[1]
`)

// closeScript 模拟渠道关单: 已支付的交易拒绝关闭。
var closeScript = redis.NewScript(`
local raw = redis.call('GET', KEYS[1])
if raw then
  local rec = cjson.decode(raw)
  if rec.status == 'SUCCESS' then
    return 'PAID'
  end
end
redis.call('SET', KEYS[1], ARGV[1], 'PX', ARGV[2])
return 'OK'
`)

// Pay 在渠道侧把一笔订单标记为已支付。
//
// 注意它**只改渠道状态, 不通知本地**。这正是用来模拟「回调丢失」的:
// 渠道认为钱收到了, 本地却毫不知情, 只有主动查单才能发现。
//
// 若交易已被 CloseTrade 关闭, 返回 ErrTradeClosed —— 这条规则是整个关单
// 流程的地基: 只有渠道保证关闭后收不到钱, 本地回补库存才是安全的。
func (g *MockGateway) Pay(ctx context.Context, orderNo string, amountFen int64) (*QueryResult, error) {
	if orderNo == "" {
		return nil, errors.New("订单号不能为空")
	}
	if amountFen <= 0 {
		return nil, fmt.Errorf("支付金额必须大于 0, 当前 %d", amountFen)
	}

	now := time.Now()
	rec := mockRecord{
		Status:         ChannelSuccess,
		ChannelTradeNo: fmt.Sprintf("MOCK%d", now.UnixNano()),
		AmountFen:      amountFen,
		PaidAtMilli:    now.UnixMilli(),
	}
	body, err := json.Marshal(rec)
	if err != nil {
		return nil, fmt.Errorf("序列化模拟渠道记录失败: %w", err)
	}

	out, err := payScript.Run(ctx, g.cli,
		[]string{mockChannelKey(orderNo)}, body, g.ttl.Milliseconds()).Text()
	if err != nil {
		return nil, fmt.Errorf("写入模拟渠道记录失败: %w", err)
	}
	if out == "CLOSED" {
		return nil, fmt.Errorf("%w: 订单 %s", ErrTradeClosed, orderNo)
	}

	var saved mockRecord
	if err := json.Unmarshal([]byte(out), &saved); err != nil {
		return nil, fmt.Errorf("解析模拟渠道记录失败: %w", err)
	}
	return saved.toResult(orderNo), nil
}

// CloseTrade 在渠道侧关闭一笔交易, 关闭成功即代表此后不会再收款。
//
// 已支付时返回 ErrTradeAlreadyPaid, 调用方应改走「已支付」分支。
func (g *MockGateway) CloseTrade(ctx context.Context, orderNo string) error {
	if orderNo == "" {
		return errors.New("订单号不能为空")
	}
	if g.unavailable.Load() {
		return fmt.Errorf("%w: 模拟渠道已被置为不可用", ErrChannelUnavailable)
	}

	body, err := json.Marshal(mockRecord{Status: ChannelClosed})
	if err != nil {
		return fmt.Errorf("序列化模拟渠道记录失败: %w", err)
	}

	out, err := closeScript.Run(ctx, g.cli,
		[]string{mockChannelKey(orderNo)}, body, g.ttl.Milliseconds()).Text()
	if err != nil {
		return fmt.Errorf("%w: %v", ErrChannelUnavailable, err)
	}
	if out == "PAID" {
		return fmt.Errorf("%w: 订单 %s", ErrTradeAlreadyPaid, orderNo)
	}
	return nil
}

// Query 查询渠道侧状态。
func (g *MockGateway) Query(ctx context.Context, orderNo string) (*QueryResult, error) {
	if orderNo == "" {
		return nil, errors.New("订单号不能为空")
	}
	if g.unavailable.Load() {
		return nil, fmt.Errorf("%w: 模拟渠道已被置为不可用", ErrChannelUnavailable)
	}

	raw, err := g.cli.Get(ctx, mockChannelKey(orderNo)).Bytes()
	if errors.Is(err, redis.Nil) {
		// 渠道查无此单: 用户从未发起支付, 可以安全关单
		return &QueryResult{OrderNo: orderNo, Status: ChannelNotFound}, nil
	}
	if err != nil {
		// Redis 抖动等同于渠道查不通, 必须包装成 ErrChannelUnavailable,
		// 否则上层会把「不知道」当成「没付」而误关订单
		return nil, fmt.Errorf("%w: %v", ErrChannelUnavailable, err)
	}

	var rec mockRecord
	if err := json.Unmarshal(raw, &rec); err != nil {
		return nil, fmt.Errorf("解析模拟渠道记录失败: %w", err)
	}
	return rec.toResult(orderNo), nil
}

// toResult 把存储记录转成查询结果。
func (r mockRecord) toResult(orderNo string) *QueryResult {
	res := &QueryResult{
		OrderNo:        orderNo,
		Status:         r.Status,
		ChannelTradeNo: r.ChannelTradeNo,
		AmountFen:      r.AmountFen,
	}
	if r.PaidAtMilli > 0 {
		res.PaidAt = time.UnixMilli(r.PaidAtMilli)
	}
	return res
}
