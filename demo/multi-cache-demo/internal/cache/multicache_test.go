// Package cache 多级缓存读写路径测试
//
// ==================== 测试说明 ====================
// 本文件用 miniredis 模拟 L2，用可编排的 fakeLoader 模拟 DB，
// 覆盖多级缓存读路径与写失效的主要分支，不需要任何外部依赖。
//
// 测试覆盖内容：
// 1. 构造参数校验（两层 TTL 必须拉开数量级等）
// 2. 冷启动回源 DB 并逐层回填
// 3. L1 命中（不再访问 L2/DB）
// 4. L1 过期后由 L2 兜住（不回源 DB）
// 5. 空值哨兵防缓存穿透
// 6. singleflight 合并并发回源
// 7. L2 故障时降级直连 DB，并对回源并发限流
// 8. 失效同时清掉 L1 与 L2
// 9. 关闭 L1 后退化成单层缓存
// 10. 分层排查接口 Inspect 的一致性判定
//
// 运行测试：go test -race ./internal/cache/...
// ==================================================
package cache

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestOptionsValidate 测试缓存参数校验
//
// 【功能点】验证危险配置在启动期就被拒绝，而不是上线后才暴露成一致性问题
// 【测试流程】
// 1. L1TTL 大于等于 L2TTL 时应报错（层间窗口会被放大到 L2 的量级）
// 2. 空值 TTL 大于 L2TTL 时应报错
// 3. 降级并发上限为 0 时应报错
// 4. 合法配置应通过
func TestOptionsValidate(t *testing.T) {
	base := func() Options {
		return Options{
			NodeID: "n1", L1TTL: time.Second, L2TTL: time.Minute,
			NullTTL: 10 * time.Second, LoadTimeout: time.Second, DegradeMaxConcurrency: 1,
		}
	}

	bad := base()
	bad.L1TTL = time.Minute
	if err := bad.validate(); err == nil {
		t.Fatal("L1TTL 不小于 L2TTL 时应当报错")
	}

	bad = base()
	bad.NullTTL = 2 * time.Minute
	if err := bad.validate(); err == nil {
		t.Fatal("空值 TTL 大于 L2TTL 时应当报错")
	}

	bad = base()
	bad.DegradeMaxConcurrency = 0
	if err := bad.validate(); err == nil {
		t.Fatal("降级并发上限为 0 时应当报错")
	}

	good := base()
	if err := good.validate(); err != nil {
		t.Fatalf("合法配置不该报错: %v", err)
	}
}

// TestColdGetLoadsFromDBAndFillsBothLayers 测试冷启动回源
//
// 【功能点】验证首次读取会穿到 DB，并把结果同时回填 L2 与 L1
// 【测试流程】
// 1. 读取一个未缓存的 key
// 2. 校验返回值与回源次数
// 3. 校验 Redis 中已有该 key
// 4. 校验 L1 中已有该 key
func TestColdGetLoadsFromDBAndFillsBothLayers(t *testing.T) {
	env := newEnv(t, envOptions{})

	if got := mustGet(t, env.mc, "k1"); got != "v1" {
		t.Fatalf("期望 v1, 实际 %s", got)
	}
	if calls := env.loader.calls.Load(); calls != 1 {
		t.Fatalf("应回源 1 次, 实际 %d", calls)
	}
	if !env.mr.Exists("k1") {
		t.Fatal("L2 应当已被回填")
	}
	if _, _, ok := env.l1.Peek("k1"); !ok {
		t.Fatal("L1 应当已被回填")
	}

	st := env.mc.Stats()
	if st.DBLoad != 1 || st.L1Hit != 0 || st.L2Hit != 0 {
		t.Fatalf("分层统计异常: %+v", st)
	}
}

// TestL1HitAvoidsL2AndDB 测试 L1 命中
//
// 【功能点】验证 L1 命中后不再访问 L2 与 DB —— 这才是引入本地缓存的意义
// 【测试流程】
// 1. 先读一次完成预热
// 2. 再读 9 次
// 3. 校验回源次数仍为 1，L1 命中 9 次，L2 命中 0 次
func TestL1HitAvoidsL2AndDB(t *testing.T) {
	env := newEnv(t, envOptions{})
	mustGet(t, env.mc, "k1")

	for i := 0; i < 9; i++ {
		if got := mustGet(t, env.mc, "k1"); got != "v1" {
			t.Fatalf("第 %d 次读取异常: %s", i, got)
		}
	}

	st := env.mc.Stats()
	if st.L1Hit != 9 || st.L2Hit != 0 || st.DBLoad != 1 {
		t.Fatalf("分层统计异常: l1=%d l2=%d db=%d", st.L1Hit, st.L2Hit, st.DBLoad)
	}
	if st.L1HitRate < 0.89 {
		t.Fatalf("L1 命中率应约为 0.9, 实际 %v", st.L1HitRate)
	}
}

// TestL2CatchesExpiredL1 测试 L1 过期后由 L2 兜住
//
// 【功能点】验证 L1 的短 TTL 只会增加一次 Redis 访问，不会把请求打到 DB
// 【测试流程】
// 1. 用 50ms 的 L1 TTL 预热
// 2. 等待 L1 过期
// 3. 再读一次，应命中 L2 且回源次数不变
func TestL2CatchesExpiredL1(t *testing.T) {
	env := newEnv(t, envOptions{tune: func(o *Options) { o.L1TTL = 50 * time.Millisecond }})
	mustGet(t, env.mc, "k1")

	time.Sleep(80 * time.Millisecond)

	if got := mustGet(t, env.mc, "k1"); got != "v1" {
		t.Fatalf("期望 v1, 实际 %s", got)
	}
	st := env.mc.Stats()
	if st.L2Hit != 1 {
		t.Fatalf("应命中 L2 一次, 实际 %d", st.L2Hit)
	}
	if st.DBLoad != 1 {
		t.Fatalf("不该再次回源 DB, 实际回源 %d 次", st.DBLoad)
	}
}

// TestNullValuePreventsPenetration 测试空值缓存防穿透
//
// 【功能点】验证「查无此数据」这个事实也会被缓存住，避免每次都打到 DB
// 【测试流程】
// 1. 读取一个数据源中不存在的 key，应返回 ErrNotFound
// 2. 校验 Redis 中写入了空值哨兵
// 3. 再读两次，回源次数应保持为 1
func TestNullValuePreventsPenetration(t *testing.T) {
	env := newEnv(t, envOptions{})

	if _, err := env.mc.Get(context.Background(), "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("期望 ErrNotFound, 实际 %v", err)
	}
	got, err := env.mr.Get("missing")
	if err != nil {
		t.Fatalf("L2 中应存在空值哨兵: %v", err)
	}
	if got != string(nullValue) {
		t.Fatalf("L2 中应是空值哨兵, 实际 %q", got)
	}

	for i := 0; i < 2; i++ {
		if _, err := env.mc.Get(context.Background(), "missing"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("期望 ErrNotFound, 实际 %v", err)
		}
	}
	if calls := env.loader.calls.Load(); calls != 1 {
		t.Fatalf("空值应被缓存住, 回源次数应为 1, 实际 %d", calls)
	}
	if st := env.mc.Stats(); st.NullHit != 3 {
		t.Fatalf("空值命中次数应为 3, 实际 %d", st.NullHit)
	}
}

// TestSingleflightMergesConcurrentLoads 测试并发回源合并
//
// 【功能点】验证同一进程内同一个 key 的并发回源被合并成一次
// 【测试流程】
// 1. 给回源注入 80ms 延迟
// 2. 起 30 个协程同时读同一个冷 key
// 3. 校验回源只发生 1 次，且全部拿到正确结果
func TestSingleflightMergesConcurrentLoads(t *testing.T) {
	env := newEnv(t, envOptions{})
	env.loader.setDelay(80 * time.Millisecond)

	const n = 30
	var wg sync.WaitGroup
	var failed atomic.Int64
	start := make(chan struct{})

	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			v, err := env.mc.Get(context.Background(), "k1")
			if err != nil || string(v) != "v1" {
				failed.Add(1)
			}
		}()
	}
	close(start)
	wg.Wait()

	if failed.Load() != 0 {
		t.Fatalf("有 %d 个请求失败", failed.Load())
	}
	if calls := env.loader.calls.Load(); calls != 1 {
		t.Fatalf("并发回源应被合并成 1 次, 实际 %d 次", calls)
	}
	if merged := env.mc.Stats().SingleflightMerged; merged != n-1 {
		t.Fatalf("被合并次数应为 %d, 实际 %d", n-1, merged)
	}
}

// TestDegradeWhenL2Unavailable 测试 L2 故障降级
//
// 【功能点】验证 Redis 不可用时读请求降级直连 DB，而不是整体失败
// 【测试流程】
// 1. 让 miniredis 对所有命令返回错误
// 2. 读取，应仍能拿到数据
// 3. 校验降级计数与 L1 回填
func TestDegradeWhenL2Unavailable(t *testing.T) {
	env := newEnv(t, envOptions{})
	env.mr.SetError("MOCK REDIS DOWN")

	if got := mustGet(t, env.mc, "k1"); got != "v1" {
		t.Fatalf("降级期间仍应能读到数据, 实际 %s", got)
	}
	st := env.mc.Stats()
	if st.Degrade != 1 {
		t.Fatalf("降级次数应为 1, 实际 %d", st.Degrade)
	}
	if _, _, ok := env.l1.Peek("k1"); !ok {
		t.Fatal("降级期间仍应回填 L1, 它是此时唯一能挡住 DB 的东西")
	}
}

// TestDegradeRejectsWhenBusy 测试降级期间的回源限流
//
// 【功能点】验证 L2 故障时打到 DB 的并发有上限，超出的请求快速失败而不是排队
// 【测试流程】
// 1. 把降级并发上限设为 1，并给回源注入 150ms 延迟
// 2. 让 Redis 全部命令报错
// 3. 并发读两个不同的 key（不同 key 不会被 singleflight 合并）
// 4. 校验恰好有一个请求被 ErrDegradeBusy 拒绝
func TestDegradeRejectsWhenBusy(t *testing.T) {
	loader := newFakeLoader(map[string]string{"k1": "v1", "k2": "v2"})
	env := newEnv(t, envOptions{
		loader: loader,
		tune:   func(o *Options) { o.DegradeMaxConcurrency = 1 },
	})
	loader.setDelay(150 * time.Millisecond)
	env.mr.SetError("MOCK REDIS DOWN")

	var busy atomic.Int64
	var wg sync.WaitGroup
	start := make(chan struct{})
	for _, key := range []string{"k1", "k2"} {
		key := key
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			if _, err := env.mc.Get(context.Background(), key); errors.Is(err, ErrDegradeBusy) {
				busy.Add(1)
			}
		}()
	}
	close(start)
	wg.Wait()

	if busy.Load() != 1 {
		t.Fatalf("应恰好有 1 个请求被降级限流拒绝, 实际 %d", busy.Load())
	}
	if st := env.mc.Stats(); st.DegradeReject != 1 {
		t.Fatalf("限流拒绝计数应为 1, 实际 %d", st.DegradeReject)
	}
}

// TestInvalidateClearsBothLayers 测试写失效
//
// 【功能点】验证失效会同时清掉 L1 与 L2，并让下一次读取拿到新值
// 【测试流程】
// 1. 预热
// 2. 修改数据源中的值并调用 Invalidate
// 3. 校验两层缓存都已清空
// 4. 再读一次，应拿到新值
func TestInvalidateClearsBothLayers(t *testing.T) {
	env := newEnv(t, envOptions{})
	mustGet(t, env.mc, "k1")

	env.loader.set("k1", "v2")
	if err := env.mc.Invalidate(context.Background(), "k1"); err != nil {
		t.Fatalf("失效失败: %v", err)
	}

	if _, _, ok := env.l1.Peek("k1"); ok {
		t.Fatal("L1 应当已被清空")
	}
	if env.mr.Exists("k1") {
		t.Fatal("L2 应当已被清空")
	}
	if got := mustGet(t, env.mc, "k1"); got != "v2" {
		t.Fatalf("失效后应读到新值 v2, 实际 %s", got)
	}
}

// TestL1DisabledFallsBackToL2 测试关闭本地缓存
//
// 【功能点】验证关掉 L1 后退化成单层 Redis 缓存，用于做「有无 L1」的对照实验
// 【测试流程】
// 1. 预热后关闭 L1
// 2. 连续读 3 次
// 3. 校验每次都走 L2，L1 命中数保持为 0
func TestL1DisabledFallsBackToL2(t *testing.T) {
	env := newEnv(t, envOptions{})
	mustGet(t, env.mc, "k1")
	env.mc.SetL1Enabled(false)

	for i := 0; i < 3; i++ {
		mustGet(t, env.mc, "k1")
	}

	st := env.mc.Stats()
	if st.L1Hit != 0 {
		t.Fatalf("L1 已关闭, 不该有命中, 实际 %d", st.L1Hit)
	}
	if st.L2Hit != 3 {
		t.Fatalf("应有 3 次 L2 命中, 实际 %d", st.L2Hit)
	}
	if st.DBLoad != 1 {
		t.Fatalf("不该重复回源, 实际 %d", st.DBLoad)
	}
}

// TestInspectReportsInconsistency 测试分层排查接口
//
// 【功能点】验证 Inspect 能定位到「哪一层留了旧值」，这是排查一致性投诉的关键工具
// 【测试流程】
// 1. 预热，此时三层一致
// 2. 绕过失效直接改数据源（模拟「漏了失效」的故障）
// 3. Inspect 应判定为不一致，并指出是 L1 留了旧值
func TestInspectReportsInconsistency(t *testing.T) {
	env := newEnv(t, envOptions{})
	mustGet(t, env.mc, "k1")

	res := env.mc.Inspect(context.Background(), "k1")
	if !res.Consistent {
		t.Fatalf("预热后三层应一致, 实际: %s", res.Note)
	}
	if !res.L1.Exists || !res.L2.Exists || !res.DB.Exists {
		t.Fatalf("三层都应有值: %+v", res)
	}

	// 模拟「改了 DB 但没失效缓存」
	env.loader.set("k1", "v2")

	res = env.mc.Inspect(context.Background(), "k1")
	if res.Consistent {
		t.Fatal("改了数据源却没失效缓存, 应判定为不一致")
	}
	if res.Note == "" {
		t.Fatal("应给出不一致的具体说明")
	}
}

// TestInspectAfterDelete 测试数据被删除后的排查输出
//
// 【功能点】验证「DB 中已不存在但缓存里还有值」这种不一致也能被识别
// 【测试流程】
// 1. 预热
// 2. 从数据源删除该记录
// 3. Inspect 应判定为不一致
func TestInspectAfterDelete(t *testing.T) {
	env := newEnv(t, envOptions{})
	mustGet(t, env.mc, "k1")
	env.loader.del("k1")

	res := env.mc.Inspect(context.Background(), "k1")
	if res.Consistent {
		t.Fatal("DB 中已删除而缓存仍有值, 应判定为不一致")
	}
	if res.DB.Exists {
		t.Fatal("DB 层不该显示存在")
	}
}
