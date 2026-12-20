package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/redis/go-redis/v9"
)

// ErrResultNotFound 查不到该请求号的处理结果。
//
// 两种可能: 请求号根本不存在, 或者结果已经过了 TTL 被清掉了。
// 客户端应当在下单后的 TTL 窗口内完成轮询。
var ErrResultNotFound = errors.New("处理结果不存在或已过期")

// ResultStatus 是异步下单的处理状态。
type ResultStatus string

const (
	// ResultQueued 已入队, 等待消费者落库。
	ResultQueued ResultStatus = "QUEUED"
	// ResultSuccess 下单成功。
	ResultSuccess ResultStatus = "SUCCESS"
	// ResultFailed 确定性失败(售罄、超限购、重试耗尽等), 不会再变。
	ResultFailed ResultStatus = "FAILED"
)

// Result 是一次异步下单请求的处理结果, 供客户端轮询。
type Result struct {
	RequestID string       `json:"requestId"`
	Status    ResultStatus `json:"status"`
	OrderNo   string       `json:"orderNo,omitempty"`
	// Code 是失败时的业务错误码, 与同步接口保持一致
	Code string `json:"code,omitempty"`
	// Message 是给人看的失败原因
	Message   string `json:"message,omitempty"`
	UpdatedAt int64  `json:"updatedAt"`
}

// Settled 返回该结果是否已经是终态。
func (r *Result) Settled() bool {
	return r.Status == ResultSuccess || r.Status == ResultFailed
}

// ResultStore 保存异步下单的处理结果。
//
// 之所以用「一个请求号一个 key + 各自 TTL」而不是「一个大 hash」:
// 秒杀期间请求量可能是库存量的上千倍, 塞进同一个 hash 会迅速长成大 Key,
// 不仅命令变慢, 整体删除时还会阻塞主线程。独立 key 能各自过期, 自动收敛。
type ResultStore struct {
	cli *redis.Client
	ttl time.Duration
}

// NewResultStore 创建结果存储。
func NewResultStore(cli *redis.Client, ttl time.Duration) (*ResultStore, error) {
	if cli == nil {
		return nil, errors.New("redis 客户端不能为空")
	}
	if ttl <= 0 {
		return nil, fmt.Errorf("结果 TTL 必须大于 0, 当前 %s", ttl)
	}
	return &ResultStore{cli: cli, ttl: ttl}, nil
}

// resultKey 返回某个请求号的结果 key。
//
// 仍然带 {a:活动ID} 的 hash tag, 保证与库存 key 落在同一 slot,
// 这样后续若要把「写结果」和其他库存操作合进同一个 Lua 或事务也不会跨槽。
func resultKey(activityID int64, requestID string) string {
	return fmt.Sprintf("seckill:{a:%d}:result:%s", activityID, requestID)
}

// Save 写入处理结果并刷新 TTL。
func (s *ResultStore) Save(ctx context.Context, activityID int64, r Result) error {
	if activityID <= 0 {
		return fmt.Errorf("活动 id 非法: %d", activityID)
	}
	if r.RequestID == "" {
		return errors.New("请求号不能为空")
	}
	r.UpdatedAt = time.Now().UnixMilli()

	payload, err := json.Marshal(r)
	if err != nil {
		return fmt.Errorf("序列化处理结果失败: %w", err)
	}
	if err := s.cli.Set(ctx, resultKey(activityID, r.RequestID), payload, s.ttl).Err(); err != nil {
		return fmt.Errorf("写入处理结果失败: %w", err)
	}
	return nil
}

// Get 查询处理结果, 不存在时返回 ErrResultNotFound。
func (s *ResultStore) Get(ctx context.Context, activityID int64, requestID string) (*Result, error) {
	if requestID == "" {
		return nil, errors.New("请求号不能为空")
	}

	payload, err := s.cli.Get(ctx, resultKey(activityID, requestID)).Bytes()
	if errors.Is(err, redis.Nil) {
		return nil, ErrResultNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("查询处理结果失败: %w", err)
	}

	var r Result
	if err := json.Unmarshal(payload, &r); err != nil {
		return nil, fmt.Errorf("反序列化处理结果失败: %w", err)
	}
	return &r, nil
}

// TTL 返回结果的保留时长。
func (s *ResultStore) TTL() time.Duration { return s.ttl }
