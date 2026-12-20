package cache

import (
	"context"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"

	"multi-cache-demo/internal/localcache"
)

// fakeLoader 是可编排的回源数据源。
//
// hook 是本文件最关键的设计: 它在「读到值之后、返回之前」执行, 让测试可以精确地
// 把一次写失效插进一次慢回源的中间, 从而稳定复现「回填覆盖」这个时序问题 ——
// 这在真实系统里是偶发的, 不可控地复现不了就没法验证墓碑是否有效。
type fakeLoader struct {
	mu     sync.Mutex
	values map[string]string
	err    error
	delay  time.Duration
	hook   func(key string)
	calls  atomic.Int64
}

// newFakeLoader 创建回源数据源。
func newFakeLoader(values map[string]string) *fakeLoader {
	if values == nil {
		values = map[string]string{}
	}
	return &fakeLoader{values: values}
}

// Load 实现 cache.Loader。
func (l *fakeLoader) Load(ctx context.Context, key string) ([]byte, error) {
	l.calls.Add(1)

	if d := l.readDelay(); d > 0 {
		t := time.NewTimer(d)
		defer t.Stop()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-t.C:
		}
	}

	l.mu.Lock()
	err := l.err
	v, ok := l.values[key]
	hook := l.hook
	l.mu.Unlock()

	if err != nil {
		return nil, err
	}
	if hook != nil {
		hook(key)
	}
	if !ok {
		return nil, ErrNotFound
	}
	return []byte(v), nil
}

func (l *fakeLoader) readDelay() time.Duration {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.delay
}

func (l *fakeLoader) set(key, val string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.values[key] = val
}

func (l *fakeLoader) del(key string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.values, key)
}

func (l *fakeLoader) setDelay(d time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.delay = d
}

func (l *fakeLoader) setHook(fn func(key string)) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.hook = fn
}

// testEnv 是一套装配好的多级缓存测试环境。
type testEnv struct {
	mr     *miniredis.Miniredis
	rdb    *redis.Client
	l1     *localcache.Cache
	tomb   *localcache.Tombstone
	loader *fakeLoader
	bc     Broadcaster
	mc     *MultiCache
}

// envOptions 用于定制测试环境, 零值即为单实例默认配置。
type envOptions struct {
	// mr 非空时复用同一个 Redis, 用于模拟「多实例共享同一份 L2」
	mr *miniredis.Miniredis
	// bc 非空时复用同一个广播器, 用于模拟实例间的失效广播
	bc Broadcaster
	// loader 非空时复用同一份数据源, 让多个实例看到同一个 DB
	loader *fakeLoader
	nodeID string
	// tombstoneWindow 为 0 时用 500ms。调小到小于回源耗时, 可以复现
	// 「墓碑先过期、旧值照样写回」这个失败态
	tombstoneWindow time.Duration
	tune            func(*Options)
}

// newEnv 装配一套测试环境。
//
// 完整流程:
//  1. 准备 miniredis 与客户端
//  2. 创建 L1 与墓碑
//  3. 用默认参数 + 定制函数构造 Options
//  4. 组装 MultiCache, 并在有广播器时启动订阅
func newEnv(t *testing.T, eo envOptions) *testEnv {
	t.Helper()

	mr := eo.mr
	if mr == nil {
		mr = miniredis.RunT(t)
	}
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })

	l1, err := localcache.New(localcache.Options{MaxEntries: 1000, Shards: 4, DefaultTTL: 200 * time.Millisecond})
	if err != nil {
		t.Fatalf("创建本地缓存失败: %v", err)
	}
	window := eo.tombstoneWindow
	if window == 0 {
		window = 500 * time.Millisecond
	}
	tomb, err := localcache.NewTombstone(window)
	if err != nil {
		t.Fatalf("创建墓碑失败: %v", err)
	}

	loader := eo.loader
	if loader == nil {
		loader = newFakeLoader(map[string]string{"k1": "v1"})
	}

	nodeID := eo.nodeID
	if nodeID == "" {
		nodeID = "node-1"
	}

	opt := Options{
		NodeID:                nodeID,
		L1TTL:                 200 * time.Millisecond,
		L2TTL:                 5 * time.Second,
		NullTTL:               time.Second,
		LoadTimeout:           2 * time.Second,
		DegradeMaxConcurrency: 4,
		L1Enabled:             true,
		BroadcastEnabled:      eo.bc != nil,
	}
	if eo.tune != nil {
		eo.tune(&opt)
	}

	// 测试期间只关心断言失败, 把日志级别抬高避免刷屏
	logger := slog.New(slog.NewTextHandler(newDiscard(), &slog.HandlerOptions{Level: slog.LevelError}))

	mc, err := New(l1, tomb, rdb, loader, eo.bc, opt, logger)
	if err != nil {
		t.Fatalf("创建多级缓存失败: %v", err)
	}

	if eo.bc != nil {
		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)
		if err := mc.StartInvalidateSubscriber(ctx); err != nil {
			t.Fatalf("订阅失效广播失败: %v", err)
		}
	}

	return &testEnv{mr: mr, rdb: rdb, l1: l1, tomb: tomb, loader: loader, bc: eo.bc, mc: mc}
}

// discardWriter 丢弃全部日志输出。
type discardWriter struct{}

func (discardWriter) Write(p []byte) (int, error) { return len(p), nil }

func newDiscard() discardWriter { return discardWriter{} }

// mustGet 读取并断言成功。
func mustGet(t *testing.T, mc *MultiCache, key string) string {
	t.Helper()
	v, err := mc.Get(context.Background(), key)
	if err != nil {
		t.Fatalf("读取 %s 失败: %v", key, err)
	}
	return string(v)
}
