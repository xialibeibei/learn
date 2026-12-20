// Package localcache L1 本地缓存测试
//
// ==================== 测试说明 ====================
// 本文件覆盖进程内 L1 本地缓存的核心行为，不依赖任何外部组件。
//
// 测试覆盖内容：
// 1. 构造参数校验（容量上限、默认 TTL 必填）
// 2. 基础读写与命中统计
// 3. TTL 过期（惰性删除）
// 4. LRU 容量淘汰
// 5. Peek 不影响 LRU 顺序与命中统计
// 6. Sweep 主动清理过期条目
// 7. 分片并发读写的安全性
//
// 运行测试：go test -race ./internal/localcache/...
// ==================================================
package localcache

import (
	"sync"
	"testing"
	"time"
)

// newTestCache 构造一个单分片缓存，让 LRU 顺序完全可预测。
func newTestCache(t *testing.T, maxEntries int, ttl time.Duration) *Cache {
	t.Helper()
	c, err := New(Options{MaxEntries: maxEntries, Shards: 1, DefaultTTL: ttl})
	if err != nil {
		t.Fatalf("创建本地缓存失败: %v", err)
	}
	return c
}

// TestNewValidation 测试构造参数校验
//
// 【功能点】验证「不设容量上限」「不设 TTL」这两类危险配置会在启动期被拒绝
// 【测试流程】
// 1. 容量上限为 0 时应报错
// 2. 默认 TTL 为 0 时应报错
// 3. 分片数非 2 的幂时应向上取整而不是报错
func TestNewValidation(t *testing.T) {
	if _, err := New(Options{MaxEntries: 0, DefaultTTL: time.Second}); err == nil {
		t.Fatal("容量上限为 0 时应当报错: 不设上限的进程内缓存等于内存泄漏")
	}
	if _, err := New(Options{MaxEntries: 10, DefaultTTL: 0}); err == nil {
		t.Fatal("默认 TTL 为 0 时应当报错: TTL 是层间一致性的最后兜底")
	}

	c, err := New(Options{MaxEntries: 100, Shards: 5, DefaultTTL: time.Second})
	if err != nil {
		t.Fatalf("创建失败: %v", err)
	}
	if len(c.shards) != 8 {
		t.Fatalf("分片数应向上取整到 8, 实际 %d", len(c.shards))
	}
}

// TestSetGet 测试基础读写与命中统计
//
// 【功能点】验证写入后可读出，且 hits/misses 统计正确
// 【测试流程】
// 1. 读一个不存在的 key，应 miss
// 2. 写入后再读，应命中且值一致
// 3. 校验统计中的命中率
func TestSetGet(t *testing.T) {
	c := newTestCache(t, 10, time.Minute)

	if _, ok := c.Get("k1"); ok {
		t.Fatal("空缓存不该命中")
	}
	c.Set("k1", []byte("v1"), 0)

	got, ok := c.Get("k1")
	if !ok || string(got) != "v1" {
		t.Fatalf("期望读到 v1, 实际 %q ok=%v", got, ok)
	}

	st := c.Stats()
	if st.Hits != 1 || st.Misses != 1 {
		t.Fatalf("统计不对: hits=%d misses=%d", st.Hits, st.Misses)
	}
	if st.HitRate != 0.5 {
		t.Fatalf("命中率应为 0.5, 实际 %v", st.HitRate)
	}
}

// TestTTLExpire 测试 TTL 过期
//
// 【功能点】验证过期条目在下次访问时被惰性删除，并计入 expired 统计
// 【测试流程】
// 1. 写入一个 30ms TTL 的 key
// 2. 立刻读，应命中
// 3. 等待超过 TTL 后再读，应 miss 且 expired 计数加一
func TestTTLExpire(t *testing.T) {
	c := newTestCache(t, 10, time.Minute)
	c.Set("k1", []byte("v1"), 30*time.Millisecond)

	if _, ok := c.Get("k1"); !ok {
		t.Fatal("刚写入就应该命中")
	}
	time.Sleep(60 * time.Millisecond)

	if _, ok := c.Get("k1"); ok {
		t.Fatal("超过 TTL 后不该命中")
	}
	if st := c.Stats(); st.Expired != 1 {
		t.Fatalf("expired 应为 1, 实际 %d", st.Expired)
	}
}

// TestLRUEviction 测试容量上限与 LRU 淘汰
//
// 【功能点】验证超出容量时淘汰最久未使用的条目，而不是任意条目
// 【测试流程】
// 1. 容量为 3 的缓存写入 k1/k2/k3
// 2. 访问 k1 让它变成最近使用
// 3. 写入 k4，应淘汰 k2（当前最久未使用）
// 4. 校验 evictions 统计
func TestLRUEviction(t *testing.T) {
	c := newTestCache(t, 3, time.Minute)
	c.Set("k1", []byte("v1"), 0)
	c.Set("k2", []byte("v2"), 0)
	c.Set("k3", []byte("v3"), 0)

	if _, ok := c.Get("k1"); !ok {
		t.Fatal("k1 应当还在")
	}
	c.Set("k4", []byte("v4"), 0)

	if _, ok := c.Get("k2"); ok {
		t.Fatal("k2 是最久未使用的, 应当被淘汰")
	}
	for _, k := range []string{"k1", "k3", "k4"} {
		if _, ok := c.Get(k); !ok {
			t.Fatalf("%s 不该被淘汰", k)
		}
	}
	if st := c.Stats(); st.Evictions != 1 {
		t.Fatalf("evictions 应为 1, 实际 %d", st.Evictions)
	}
}

// TestPeekDoesNotAffectLRUAndStats 测试 Peek 的只读语义
//
// 【功能点】验证排查用的 Peek 既不改变 LRU 顺序，也不污染命中率统计
// 【测试流程】
// 1. 写入 k1/k2/k3（容量 3）
// 2. Peek k1 并校验返回值与剩余 TTL
// 3. 写入 k4，k1 仍应作为最久未使用被淘汰（说明 Peek 没有提升它的热度）
// 4. 校验 hits/misses 均未变化
func TestPeekDoesNotAffectLRUAndStats(t *testing.T) {
	c := newTestCache(t, 3, time.Minute)
	c.Set("k1", []byte("v1"), time.Minute)
	c.Set("k2", []byte("v2"), 0)
	c.Set("k3", []byte("v3"), 0)

	v, ttl, ok := c.Peek("k1")
	if !ok || string(v) != "v1" {
		t.Fatalf("Peek 应读到 v1, 实际 %q ok=%v", v, ok)
	}
	if ttl <= 0 || ttl > time.Minute {
		t.Fatalf("剩余 TTL 不合理: %s", ttl)
	}

	c.Set("k4", []byte("v4"), 0)
	if _, _, ok := c.Peek("k1"); ok {
		t.Fatal("Peek 不应提升热度, k1 应当被淘汰")
	}

	st := c.Stats()
	if st.Hits != 0 || st.Misses != 0 {
		t.Fatalf("Peek 不该计入命中统计: hits=%d misses=%d", st.Hits, st.Misses)
	}
}

// TestSweep 测试主动清理过期条目
//
// 【功能点】验证冷 key 过期后能被定期清理回收，而不是一直占着内存
// 【测试流程】
// 1. 写入两个短 TTL 与一个长 TTL 的 key
// 2. 等待短 TTL 过期
// 3. 执行 Sweep，应清理 2 条并保留长 TTL 的那条
func TestSweep(t *testing.T) {
	c := newTestCache(t, 10, time.Minute)
	c.Set("short1", []byte("v"), 20*time.Millisecond)
	c.Set("short2", []byte("v"), 20*time.Millisecond)
	c.Set("long", []byte("v"), time.Minute)

	time.Sleep(50 * time.Millisecond)

	if n := c.Sweep(); n != 2 {
		t.Fatalf("应清理 2 条, 实际 %d", n)
	}
	if c.Len() != 1 {
		t.Fatalf("清理后应剩 1 条, 实际 %d", c.Len())
	}
	if _, ok := c.Get("long"); !ok {
		t.Fatal("未过期的 key 不该被清理")
	}
}

// TestConcurrentAccess 测试并发读写安全
//
// 【功能点】验证分片锁下的并发读写不会 data race，也不会超出容量上限
// 【测试流程】
// 1. 起 32 个协程并发读写 200 个 key
// 2. 等待全部结束
// 3. 校验条目数不超过容量上限
func TestConcurrentAccess(t *testing.T) {
	c, err := New(Options{MaxEntries: 128, Shards: 16, DefaultTTL: time.Minute})
	if err != nil {
		t.Fatalf("创建失败: %v", err)
	}

	var wg sync.WaitGroup
	for g := 0; g < 32; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < 200; i++ {
				key := string(rune('a'+i%26)) + string(rune('0'+g%10))
				c.Set(key, []byte("v"), 0)
				c.Get(key)
				c.Peek(key)
			}
		}(g)
	}
	wg.Wait()

	if c.Len() > 128 {
		t.Fatalf("条目数不该超过容量上限, 实际 %d", c.Len())
	}
}
