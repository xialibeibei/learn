// Package product 把商品业务与多级缓存拼在一起。
//
// 分层职责刻意划分清楚:
//   - store  只管数据库, 不知道缓存的存在
//   - cache  只管分层读写与失效, 不知道业务对象长什么样
//   - product 负责 key 的命名、序列化, 以及「写库 -> 失效」的顺序
package product

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"

	"multi-cache-demo/internal/cache"
	"multi-cache-demo/internal/model"
	"multi-cache-demo/internal/store"
)

// keyPrefix 是商品缓存的 key 前缀。
//
// 前缀里带上业务与对象名, 是为了在 Redis 里能按前缀统计内存与命中率;
// 若部署在 Cluster 上且需要与同一商品的其他 key 做原子操作, 还要考虑 hash tag。
const keyPrefix = "mc:product:"

// CacheKey 返回商品的缓存 key。
func CacheKey(id int64) string { return keyPrefix + strconv.FormatInt(id, 10) }

// ParseKey 从缓存 key 反解出商品 id。
func ParseKey(key string) (int64, error) {
	if !strings.HasPrefix(key, keyPrefix) {
		return 0, fmt.Errorf("非法的商品缓存 key: %s", key)
	}
	return strconv.ParseInt(strings.TrimPrefix(key, keyPrefix), 10, 64)
}

// Repo 是商品仓储的抽象, 便于测试替换。
type Repo interface {
	GetByID(ctx context.Context, id int64) (*model.Product, error)
	Update(ctx context.Context, id int64, name string, priceCents int64) error
}

// Loader 把商品仓储适配成缓存的回源数据源。
type Loader struct {
	repo Repo
}

// NewLoader 创建回源数据源。
func NewLoader(repo Repo) (*Loader, error) {
	if repo == nil {
		return nil, errors.New("商品仓储不能为空")
	}
	return &Loader{repo: repo}, nil
}

// Load 按缓存 key 回源。
//
// 数据不存在时必须返回 cache.ErrNotFound, 上层据此写入空值哨兵防穿透。
func (l *Loader) Load(ctx context.Context, key string) ([]byte, error) {
	id, err := ParseKey(key)
	if err != nil {
		return nil, err
	}
	p, err := l.repo.GetByID(ctx, id)
	if errors.Is(err, store.ErrNotFound) {
		return nil, cache.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return json.Marshal(p)
}

// Service 是商品业务服务。
type Service struct {
	repo   Repo
	mc     *cache.MultiCache
	logger *slog.Logger
}

// NewService 创建商品服务。
func NewService(repo Repo, mc *cache.MultiCache, logger *slog.Logger) (*Service, error) {
	if repo == nil {
		return nil, errors.New("商品仓储不能为空")
	}
	if mc == nil {
		return nil, errors.New("多级缓存不能为空")
	}
	if logger == nil {
		logger = slog.Default()
	}
	return &Service{repo: repo, mc: mc, logger: logger}, nil
}

// Get 读取商品, 走完整的多级缓存读路径。
func (s *Service) Get(ctx context.Context, id int64) (*model.Product, error) {
	if id <= 0 {
		return nil, fmt.Errorf("商品 id 非法: %d", id)
	}
	raw, err := s.mc.Get(ctx, CacheKey(id))
	if err != nil {
		return nil, err
	}
	var p model.Product
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, fmt.Errorf("缓存值反序列化失败: %w", err)
	}
	return &p, nil
}

// Update 更新商品并失效缓存。
//
// 完整流程:
//  1. 先写数据库(Cache Aside 的写路径, 顺序不能反)
//  2. 再失效缓存: 打墓碑 -> 删 L1 -> 删 L2 -> 广播
//
// 为什么是「先写库再删缓存」而不是「先删缓存再写库」: 后者的脏数据窗口是
// 「删缓存 -> 写库完成」整段时间, 期间任何一个读请求都会把旧值回填进来;
// 前者只有在「读到旧值后、回填缓存前」被写请求整段插入时才会出问题, 窗口窄得多。
//
// 缓存删除失败时这里只记日志并继续: 真实系统应当投递一条补偿消息重试删除,
// 或者依赖 binlog 订阅兜底, 但无论如何都不能因为删缓存失败就回滚已提交的业务写入。
func (s *Service) Update(ctx context.Context, id int64, name string, priceCents int64) error {
	// 步骤 1
	if err := s.repo.Update(ctx, id, name, priceCents); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return cache.ErrNotFound
		}
		return err
	}

	// 步骤 2
	if err := s.mc.Invalidate(ctx, CacheKey(id)); err != nil {
		s.logger.Error("失效缓存失败, 需要补偿重试(生产环境应投递补偿消息)",
			slog.Int64("id", id), slog.String("err", err.Error()))
	}
	return nil
}
