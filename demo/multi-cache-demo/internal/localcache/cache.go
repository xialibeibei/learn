// Package localcache 实现进程内 L1 本地缓存。
//
// 这里刻意不引入任何第三方缓存库, 目的是把「本地缓存必须自己处理的四件事」显式写出来:
//
//  1. 容量上限 + LRU 淘汰 —— 没有上限的进程内缓存等于内存泄漏, 而且现象滞后、极难排查
//  2. TTL 过期 —— 这是多级缓存层间不一致的**根本兜底**, 不是可选项。
//     失效广播可能丢消息, TTL 不会; 只要 TTL 在, 任何漏掉的失效都会自动收敛
//  3. 分片锁 —— 单把全局锁会让本地缓存自己变成瓶颈, 违背「加 L1 是为了更快」的初衷
//  4. 命中统计 —— 分层命中率是判断「这层 L1 值不值得存在」的唯一依据
//
// 关于 GC: 缓存的是序列化后的 []byte 而不是对象图, 这样堆上的指针数量与缓存条目数
// 无关, 可以显著降低 GC 标记阶段的扫描成本。
package localcache

import (
	"container/list"
	"context"
	"fmt"
	"hash/fnv"
	"sync"
	"sync/atomic"
	"time"
)

// Options 是本地缓存的构造参数。
type Options struct {
	// MaxEntries 是全局条目上限, 会被均分到各个分片。必须大于 0。
	MaxEntries int
	// Shards 是分片数, 会向上取整到 2 的幂, 便于用位运算取模。
	Shards int
	// DefaultTTL 是 Set 未显式指定 TTL 时使用的默认值。必须大于 0。
	DefaultTTL time.Duration
}

// Stats 是本地缓存的运行时统计。
//
// 上线本地缓存却不看这几个数, 等于把一层不一致风险白白引进系统:
// 命中率过低说明这层缓存只在浪费内存和 GC; 淘汰数持续走高说明容量给小了。
type Stats struct {
	Hits      int64   `json:"hits"`
	Misses    int64   `json:"misses"`
	Expired   int64   `json:"expired"`   // 读到但已过期的次数, 计入 Misses
	Evictions int64   `json:"evictions"` // 因容量上限被 LRU 淘汰的条目数
	Entries   int     `json:"entries"`
	HitRate   float64 `json:"hitRate"`
}

// entry 是一条缓存记录。
type entry struct {
	key      string
	value    []byte
	expireAt time.Time
}

// shard 是一个带独立锁的 LRU 分片。
type shard struct {
	mu    sync.Mutex
	items map[string]*list.Element
	lru   *list.List // 队首是最近使用的
	cap   int
}

// Cache 是分片 LRU + TTL 的进程内缓存。
type Cache struct {
	shards     []*shard
	mask       uint64
	defaultTTL time.Duration

	hits      atomic.Int64
	misses    atomic.Int64
	expired   atomic.Int64
	evictions atomic.Int64
}

// New 创建本地缓存。
//
// 完整流程:
//  1. 校验参数, 不合法直接报错而不是悄悄用默认值(配置写错时必须在启动期暴露)
//  2. 把分片数向上取整到 2 的幂
//  3. 把总容量均分到各分片, 每片至少 1 条
func New(opt Options) (*Cache, error) {
	// 步骤 1: 校验
	if opt.MaxEntries <= 0 {
		return nil, fmt.Errorf("本地缓存容量上限必须大于 0, 当前 %d; 不设上限等于内存泄漏", opt.MaxEntries)
	}
	if opt.DefaultTTL <= 0 {
		return nil, fmt.Errorf("本地缓存默认 TTL 必须大于 0, 当前 %s; TTL 是层间一致性的最后兜底", opt.DefaultTTL)
	}
	if opt.Shards <= 0 {
		opt.Shards = 16
	}

	// 步骤 2: 向上取整到 2 的幂
	n := 1
	for n < opt.Shards {
		n <<= 1
	}

	// 步骤 3: 均分容量
	perShard := opt.MaxEntries / n
	if perShard < 1 {
		perShard = 1
	}

	c := &Cache{
		shards:     make([]*shard, n),
		mask:       uint64(n - 1),
		defaultTTL: opt.DefaultTTL,
	}
	for i := 0; i < n; i++ {
		c.shards[i] = &shard{
			items: make(map[string]*list.Element, perShard),
			lru:   list.New(),
			cap:   perShard,
		}
	}
	return c, nil
}

// DefaultTTL 返回默认过期时长。
func (c *Cache) DefaultTTL() time.Duration { return c.defaultTTL }

// shardOf 用 FNV-1a 把 key 映射到分片。
func (c *Cache) shardOf(key string) *shard {
	h := fnv.New64a()
	_, _ = h.Write([]byte(key))
	return c.shards[h.Sum64()&c.mask]
}

// Get 读取缓存。
//
// 完整流程:
//  1. 定位分片并加锁
//  2. 不存在 -> 记 miss
//  3. 已过期 -> 就地删除并记 miss(惰性删除, 与 Redis 的做法一致)
//  4. 命中 -> 移到 LRU 队首并记 hit
//
// 返回的 []byte 视为**只读**: 为了避免每次读都拷贝一份, 这里直接返回内部切片,
// 调用方不得原地修改。
func (c *Cache) Get(key string) ([]byte, bool) {
	s := c.shardOf(key)
	s.mu.Lock()
	defer s.mu.Unlock()

	el, ok := s.items[key]
	if !ok {
		c.misses.Add(1)
		return nil, false
	}
	e := el.Value.(*entry)
	if time.Now().After(e.expireAt) {
		s.lru.Remove(el)
		delete(s.items, key)
		c.expired.Add(1)
		c.misses.Add(1)
		return nil, false
	}
	s.lru.MoveToFront(el)
	c.hits.Add(1)
	return e.value, true
}

// Peek 读取缓存但**不影响 LRU 顺序、不计入命中统计**, 并返回剩余 TTL。
//
// 专门给排查接口用: 排查动作本身不应该污染命中率, 也不该把冷数据顶成热数据。
func (c *Cache) Peek(key string) (value []byte, ttl time.Duration, ok bool) {
	s := c.shardOf(key)
	s.mu.Lock()
	defer s.mu.Unlock()

	el, exists := s.items[key]
	if !exists {
		return nil, 0, false
	}
	e := el.Value.(*entry)
	remain := time.Until(e.expireAt)
	if remain <= 0 {
		return nil, 0, false
	}
	return e.value, remain, true
}

// Set 写入缓存, ttl <= 0 时使用默认 TTL。
//
// 完整流程:
//  1. 计算过期时间
//  2. key 已存在则原地更新并移到队首
//  3. 新 key 则插入队首
//  4. 超出分片容量时从队尾淘汰
func (c *Cache) Set(key string, value []byte, ttl time.Duration) {
	if ttl <= 0 {
		ttl = c.defaultTTL
	}
	expireAt := time.Now().Add(ttl)

	s := c.shardOf(key)
	s.mu.Lock()
	defer s.mu.Unlock()

	if el, ok := s.items[key]; ok {
		e := el.Value.(*entry)
		e.value = value
		e.expireAt = expireAt
		s.lru.MoveToFront(el)
		return
	}

	el := s.lru.PushFront(&entry{key: key, value: value, expireAt: expireAt})
	s.items[key] = el

	for s.lru.Len() > s.cap {
		oldest := s.lru.Back()
		if oldest == nil {
			break
		}
		s.lru.Remove(oldest)
		delete(s.items, oldest.Value.(*entry).key)
		c.evictions.Add(1)
	}
}

// Del 删除一个 key, 返回是否真的删掉了。
func (c *Cache) Del(key string) bool {
	s := c.shardOf(key)
	s.mu.Lock()
	defer s.mu.Unlock()

	el, ok := s.items[key]
	if !ok {
		return false
	}
	s.lru.Remove(el)
	delete(s.items, key)
	return true
}

// Purge 清空全部分片, 用于演示「L1 全清后重新预热」。
func (c *Cache) Purge() {
	for _, s := range c.shards {
		s.mu.Lock()
		s.items = make(map[string]*list.Element, s.cap)
		s.lru.Init()
		s.mu.Unlock()
	}
}

// Len 返回当前条目数(含尚未被清理的过期条目)。
func (c *Cache) Len() int {
	n := 0
	for _, s := range c.shards {
		s.mu.Lock()
		n += s.lru.Len()
		s.mu.Unlock()
	}
	return n
}

// Sweep 主动清理过期条目, 返回清理数量。
//
// 惰性删除只在「这个 key 又被访问到」时才会触发, 冷 key 过期后会一直占着内存。
// 这与 Redis 需要「惰性删除 + 定期删除」两套机制并存是同一个道理。
func (c *Cache) Sweep() int {
	now := time.Now()
	removed := 0
	for _, s := range c.shards {
		s.mu.Lock()
		for el := s.lru.Back(); el != nil; {
			prev := el.Prev()
			e := el.Value.(*entry)
			if now.After(e.expireAt) {
				s.lru.Remove(el)
				delete(s.items, e.key)
				removed++
			}
			el = prev
		}
		s.mu.Unlock()
	}
	return removed
}

// StartJanitor 起一个后台协程定期执行 Sweep, ctx 取消时退出。
func (c *Cache) StartJanitor(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		return
	}
	go func() {
		t := time.NewTicker(interval)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				c.Sweep()
			}
		}
	}()
}

// Stats 返回运行时统计快照。
func (c *Cache) Stats() Stats {
	hits, misses := c.hits.Load(), c.misses.Load()
	rate := 0.0
	if total := hits + misses; total > 0 {
		rate = float64(hits) / float64(total)
	}
	return Stats{
		Hits:      hits,
		Misses:    misses,
		Expired:   c.expired.Load(),
		Evictions: c.evictions.Load(),
		Entries:   c.Len(),
		HitRate:   rate,
	}
}
