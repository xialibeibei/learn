// Package cache 多级缓存层间一致性测试
//
// ==================== 测试说明 ====================
// 本文件是整个 demo 的核心：验证「L1 与 L2 之间」的一致性手段是否真的有效。
// 用同一个 miniredis + 同一个进程内广播器模拟两个应用实例，
// 用可编排的 hook 稳定复现生产上偶发的时序问题。
//
// 测试覆盖内容：
// 1. 失效广播能清掉其他实例的 L1（广播加速收敛）
// 2. 关闭广播后其他实例只能等 L1 TTL 到期（TTL 兜底，但窗口大得多）
// 3. 慢回源在失效之后返回时，回填被墓碑拦下（核心用例）
// 4. 墓碑不会误杀正常回填（不能因为怕脏就把缓存关掉）
// 5. 墓碑窗口短于回源耗时时，旧值会绕过墓碑写回两层（失败态，回归防护）
// 6. 实例自己发出的广播不会被自己重复处理
//
// 运行测试：go test -race ./internal/cache/... -run Consistency
// ==================================================
package cache

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
)

// newTwoInstances 构造共享同一份 L2、同一个 DB、同一条广播链路的两个实例。
//
// 这是模拟「同一个服务的两个 Pod」最轻量的方式: 它们各自有独立的 L1,
// 这正是层间一致性问题的根源。
func newTwoInstances(t *testing.T, tune func(*Options)) (a, b *testEnv, loader *fakeLoader) {
	t.Helper()

	mr := miniredis.RunT(t)
	bc := NewLocalBroadcaster()
	t.Cleanup(func() { _ = bc.Close() })
	loader = newFakeLoader(map[string]string{"k1": "v1"})

	a = newEnv(t, envOptions{mr: mr, bc: bc, loader: loader, nodeID: "node-a", tune: tune})
	b = newEnv(t, envOptions{mr: mr, bc: bc, loader: loader, nodeID: "node-b", tune: tune})
	return a, b, loader
}

// TestConsistencyBroadcastClearsOtherInstanceL1 测试失效广播跨实例生效
//
// 【功能点】验证实例 A 的写失效能让实例 B 的本地缓存立刻失效，而不必等 TTL
// 【测试流程】
// 1. 两个实例各读一次完成预热，各自 L1 都有值
// 2. 数据源更新，实例 A 执行失效（会广播）
// 3. 校验实例 B 的 L1 已被清空
// 4. 实例 B 再读应拿到新值
func TestConsistencyBroadcastClearsOtherInstanceL1(t *testing.T) {
	a, b, loader := newTwoInstances(t, nil)

	if got := mustGet(t, a.mc, "k1"); got != "v1" {
		t.Fatalf("实例 A 预热异常: %s", got)
	}
	if got := mustGet(t, b.mc, "k1"); got != "v1" {
		t.Fatalf("实例 B 预热异常: %s", got)
	}
	if _, _, ok := b.l1.Peek("k1"); !ok {
		t.Fatal("实例 B 的 L1 应当已被回填")
	}

	loader.set("k1", "v2")
	if err := a.mc.Invalidate(context.Background(), "k1"); err != nil {
		t.Fatalf("实例 A 失效失败: %v", err)
	}

	if _, _, ok := b.l1.Peek("k1"); ok {
		t.Fatal("收到失效广播后, 实例 B 的 L1 应当被清空")
	}
	if got := mustGet(t, b.mc, "k1"); got != "v2" {
		t.Fatalf("实例 B 应读到新值 v2, 实际 %s", got)
	}
	if recv := b.mc.Stats().InvalidateRecv; recv == 0 {
		t.Fatal("实例 B 应当收到过失效广播")
	}
}

// TestConsistencyWithoutBroadcastStaleUntilTTL 测试关闭广播后的收敛方式
//
// 【功能点】验证没有广播时，其他实例只能靠 L1 TTL 被动收敛 —— 这就是为什么
// 「只靠广播不设 TTL」和「只靠 TTL 不做广播」都不是完整方案
// 【测试流程】
// 1. 用 120ms 的 L1 TTL 预热两个实例
// 2. 关闭实例 A 的广播，更新数据源并失效
// 3. 立刻读实例 B，应当仍是旧值（不一致窗口客观存在）
// 4. 等待超过 L1 TTL 后再读，应自动收敛到新值
func TestConsistencyWithoutBroadcastStaleUntilTTL(t *testing.T) {
	a, b, loader := newTwoInstances(t, func(o *Options) { o.L1TTL = 120 * time.Millisecond })

	mustGet(t, a.mc, "k1")
	mustGet(t, b.mc, "k1")

	a.mc.SetBroadcastEnabled(false)
	loader.set("k1", "v2")
	if err := a.mc.Invalidate(context.Background(), "k1"); err != nil {
		t.Fatalf("实例 A 失效失败: %v", err)
	}

	if got := mustGet(t, b.mc, "k1"); got != "v1" {
		t.Fatalf("广播已关闭, 实例 B 此刻应仍读到旧值 v1, 实际 %s", got)
	}

	time.Sleep(180 * time.Millisecond) // 等待 L1 TTL 到期

	if got := mustGet(t, b.mc, "k1"); got != "v2" {
		t.Fatalf("L1 TTL 到期后应收敛到 v2, 实际 %s", got)
	}
}

// TestConsistencyTombstoneDropsStaleFill 测试墓碑拦截慢回源的旧值回填
//
// 【功能点】验证「读请求先开始回源、期间发生写失效、回源带着旧值返回」时，
// 这次回填会被丢弃，而不是让旧值在缓存里驻留一整个 TTL
// 【测试流程】
// 1. 用 hook 在回源读到旧值之后、返回之前插入一次「更新 + 失效」
// 2. 发起读取，本次请求会拿到旧值（可接受）
// 3. 校验两层缓存都没有被写入旧值，且墓碑拦截计数加一
// 4. 再读一次，应直接拿到新值
func TestConsistencyTombstoneDropsStaleFill(t *testing.T) {
	env := newEnv(t, envOptions{})

	var once bool
	env.loader.setHook(func(key string) {
		if once || key != "k1" {
			return
		}
		once = true
		// 模拟另一个写请求: 此刻本次回源已经读到旧值 v1, 但还没返回
		env.loader.set("k1", "v2")
		if err := env.mc.Invalidate(context.Background(), "k1"); err != nil {
			t.Errorf("失效失败: %v", err)
		}
	})

	// 本次请求返回的是旧值, 这是可接受的: 它在写发生之前就开始读了
	if got := mustGet(t, env.mc, "k1"); got != "v1" {
		t.Fatalf("本次请求应返回它开始读取时的值 v1, 实际 %s", got)
	}

	if _, _, ok := env.l1.Peek("k1"); ok {
		t.Fatal("旧值不该被回填进 L1, 否则会驻留一整个 TTL")
	}
	if env.mr.Exists("k1") {
		t.Fatal("旧值不该被回填进 L2")
	}
	if dropped := env.mc.Stats().FillDropped; dropped != 1 {
		t.Fatalf("墓碑拦截计数应为 1, 实际 %d", dropped)
	}

	if got := mustGet(t, env.mc, "k1"); got != "v2" {
		t.Fatalf("下一次读取应拿到新值 v2, 实际 %s", got)
	}
}

// TestConsistencyTombstoneAllowsFreshFill 测试墓碑不会误杀正常回填
//
// 【功能点】验证失效发生在回源开始之前时，回填正常进行 —— 墓碑只拦「可能是旧的」值
// 【测试流程】
// 1. 预热后更新数据源并失效
// 2. 再读一次（回源开始时间晚于失效时间）
// 3. 校验拿到新值，两层都被正常回填，且没有触发墓碑拦截
func TestConsistencyTombstoneAllowsFreshFill(t *testing.T) {
	env := newEnv(t, envOptions{})
	mustGet(t, env.mc, "k1")

	env.loader.set("k1", "v2")
	if err := env.mc.Invalidate(context.Background(), "k1"); err != nil {
		t.Fatalf("失效失败: %v", err)
	}

	if got := mustGet(t, env.mc, "k1"); got != "v2" {
		t.Fatalf("应拿到新值 v2, 实际 %s", got)
	}
	if _, _, ok := env.l1.Peek("k1"); !ok {
		t.Fatal("新值应被正常回填进 L1, 墓碑不该误杀")
	}
	if !env.mr.Exists("k1") {
		t.Fatal("新值应被正常回填进 L2")
	}
	if dropped := env.mc.Stats().FillDropped; dropped != 0 {
		t.Fatalf("不该触发墓碑拦截, 实际 %d 次", dropped)
	}
}

// TestConsistencyTombstoneWindowTooShortLetsStaleFillThrough 测试墓碑窗口不足时的失败态
//
// 【功能点】固定「墓碑窗口短于回源耗时 => 墓碑形同虚设」这个结论。
// 墓碑不能永久保留，但窗口一旦短于回源耗时，慢回源返回时墓碑已被当作过期清掉，
// 旧值会原封不动地写回两层缓存，且 fillDropped 一次都不会涨 —— 监控上完全看不出来。
// 这也是为什么 tombstoneWindow 必须按回源耗时的 p99 来定，而不是拍一个「几百毫秒」。
//
// 【为什么这个用例值得单独写】上面几个用例里回源都是瞬间返回的，window 取多少都够用，
// 所以这个失败态在常规测试里发现不了 —— 它只在「回源真的慢」时现形，
// 而这恰恰是墓碑唯一有用的场景。
//
// 【测试流程】
// 1. 把墓碑窗口设成 20ms（远小于下面模拟的回源耗时）
// 2. 用 hook 在回源读到旧值之后插入「更新 + 失效」，再停 80ms 模拟慢回源
// 3. 校验旧值被写进了 L1 与 L2，且墓碑一次都没拦住
// 4. 校验 Inspect 能把两层的不一致都报出来（只报 L1 会让人误以为删掉 L1 就好了）
// 5. 对照：同样的时序，窗口够长时旧值会被拦住
func TestConsistencyTombstoneWindowTooShortLetsStaleFillThrough(t *testing.T) {
	const loadCost = 80 * time.Millisecond

	// staleFillThrough 跑一遍「慢回源撞上写失效」的时序, 返回旧值是否被写进了缓存
	staleFillThrough := func(t *testing.T, window time.Duration) (leaked bool, env *testEnv) {
		t.Helper()
		// 两层 TTL 都要盖过整个时序, 否则「旧值有没有被写进缓存」会被 TTL 过期干扰。
		// L1TTL 仍需显著小于 L2TTL, 这是启动期就会校验的硬约束。
		env = newEnv(t, envOptions{
			tombstoneWindow: window,
			tune: func(o *Options) {
				o.L1TTL = 3 * time.Second
				o.L2TTL = 30 * time.Second
			},
		})

		var once bool
		env.loader.setHook(func(key string) {
			if once || key != "k1" {
				return
			}
			once = true
			// 此刻本次回源已经读到旧值 v1, 但还没返回
			env.loader.set("k1", "v2")
			if err := env.mc.Invalidate(context.Background(), "k1"); err != nil {
				t.Errorf("失效失败: %v", err)
			}
			// 模拟这次回源很慢: 返回时墓碑可能已经过期
			time.Sleep(loadCost)
		})

		if got := mustGet(t, env.mc, "k1"); got != "v1" {
			t.Fatalf("本次请求应返回它开始读取时的值 v1, 实际 %s", got)
		}
		_, _, inL1 := env.l1.Peek("k1")
		return inL1, env
	}

	t.Run("窗口 20ms 不足以覆盖 80ms 的回源", func(t *testing.T) {
		leaked, env := staleFillThrough(t, 20*time.Millisecond)
		if !leaked {
			t.Fatal("窗口短于回源耗时时, 墓碑已过期, 旧值应当被写进 L1(这正是需要被固定下来的失败态)")
		}
		if !env.mr.Exists("k1") {
			t.Fatal("旧值同样应当被写进 L2 —— 它会在这里驻留一整个 L2 TTL")
		}
		if dropped := env.mc.Stats().FillDropped; dropped != 0 {
			t.Fatalf("墓碑已过期, 不会拦住任何回填, fillDropped 应为 0, 实际 %d", dropped)
		}

		// 两层都脏, Inspect 必须两层都报
		res := env.mc.Inspect(context.Background(), "k1")
		if res.Consistent {
			t.Fatal("两层都是旧值, 应判定为不一致")
		}
		for _, layer := range []string{"L1", "L2"} {
			if !strings.Contains(res.Note, layer) {
				t.Fatalf("排查说明应同时点出 %s, 实际: %s", layer, res.Note)
			}
		}
	})

	t.Run("窗口 500ms 足以覆盖 80ms 的回源", func(t *testing.T) {
		leaked, env := staleFillThrough(t, 500*time.Millisecond)
		if leaked {
			t.Fatal("窗口足够时, 旧值不该被写进 L1")
		}
		if env.mr.Exists("k1") {
			t.Fatal("窗口足够时, 旧值不该被写进 L2")
		}
		if dropped := env.mc.Stats().FillDropped; dropped != 1 {
			t.Fatalf("墓碑拦截计数应为 1, 实际 %d", dropped)
		}
		if got := mustGet(t, env.mc, "k1"); got != "v2" {
			t.Fatalf("下一次读取应拿到新值 v2, 实际 %s", got)
		}
	})
}

// TestConsistencySkipsSelfBroadcast 测试跳过自己发出的广播
//
// 【功能点】验证实例不会重复处理自己发出的失效消息（发布前本地已处理过）
// 【测试流程】
// 1. 单实例订阅自己的广播
// 2. 执行一次失效
// 3. 校验消息被收到并计数，但由于来源是自己，不再重复删除
func TestConsistencySkipsSelfBroadcast(t *testing.T) {
	bc := NewLocalBroadcaster()
	t.Cleanup(func() { _ = bc.Close() })
	env := newEnv(t, envOptions{bc: bc, nodeID: "node-self"})

	mustGet(t, env.mc, "k1")
	if err := env.mc.Invalidate(context.Background(), "k1"); err != nil {
		t.Fatalf("失效失败: %v", err)
	}

	st := env.mc.Stats()
	if st.InvalidateSent != 1 {
		t.Fatalf("应发出 1 条失效广播, 实际 %d", st.InvalidateSent)
	}
	if st.InvalidateRecv != 1 {
		t.Fatalf("应收到 1 条失效广播, 实际 %d", st.InvalidateRecv)
	}
	// 自己发的消息被跳过, 墓碑只会有失效动作本身留下的那一条
	if st.Tombstone != 1 {
		t.Fatalf("墓碑数量应为 1, 实际 %d", st.Tombstone)
	}
}
