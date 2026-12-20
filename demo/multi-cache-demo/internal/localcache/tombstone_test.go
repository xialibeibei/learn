// Package localcache 墓碑（失效标记）测试
//
// ==================== 测试说明 ====================
// 墓碑用于抑制「慢回源在失效之后把旧值写回缓存」这个时序问题，
// 本文件验证它的判定规则与生命周期。
//
// 判定用的是单调递增的逻辑时钟而不是 time.Now：
// 墙上时钟在 Windows 与部分容器环境下分辨率可能只有毫秒级，
// 「失效」与「紧随其后的读」会落在同一个时间戳上，导致大量正常回填被误杀。
//
// 测试覆盖内容：
// 1. 构造参数校验
// 2. 逻辑时钟单调递增
// 3. 无墓碑时正常回填
// 4. 失效发生在回源开始之后 —— 丢弃回填（核心用例）
// 5. 失效发生在回源开始之前 —— 允许回填（不能误杀新值）
// 6. 连续失效与回填交错时的判定
// 7. 墓碑超出保留窗口后自动失去约束力
// 8. Sweep 清理与 MarkedAt 查询
//
// 运行测试：go test ./internal/localcache/... -run Tombstone
// ==================================================
package localcache

import (
	"testing"
	"time"
)

// TestNewTombstoneValidation 测试墓碑构造参数校验
//
// 【功能点】验证保留窗口必须为正数
// 【测试流程】
// 1. 窗口为 0 时应报错
// 2. 正常窗口应创建成功且 Window 可读
func TestNewTombstoneValidation(t *testing.T) {
	if _, err := NewTombstone(0); err == nil {
		t.Fatal("保留窗口为 0 时应当报错")
	}
	tomb, err := NewTombstone(300 * time.Millisecond)
	if err != nil {
		t.Fatalf("创建墓碑失败: %v", err)
	}
	if tomb.Window() != 300*time.Millisecond {
		t.Fatalf("窗口应为 300ms, 实际 %s", tomb.Window())
	}
}

// TestTombstoneLogicalClock 测试逻辑时钟
//
// 【功能点】验证每次失效都会让逻辑时钟严格递增，Ticket 能读到当前值
// 【测试流程】
// 1. 初始时钟应为 0
// 2. 连续三次 Mark，返回值应为 1、2、3
// 3. Ticket 应等于最后一次 Mark 的返回值
func TestTombstoneLogicalClock(t *testing.T) {
	tomb, _ := NewTombstone(time.Second)

	if got := tomb.Ticket(); got != 0 {
		t.Fatalf("初始逻辑时钟应为 0, 实际 %d", got)
	}
	for want := uint64(1); want <= 3; want++ {
		if got := tomb.Mark("k1"); got != want {
			t.Fatalf("第 %d 次失效的逻辑时钟应为 %d, 实际 %d", want, want, got)
		}
	}
	if got := tomb.Ticket(); got != 3 {
		t.Fatalf("Ticket 应为 3, 实际 %d", got)
	}
}

// TestTombstoneWithoutMark 测试无墓碑时的回填
//
// 【功能点】验证没有发生过失效时，回填不受任何影响
// 【测试流程】
// 1. 新建墓碑记录器并取票据
// 2. 判定一个从未失效过的 key，应允许回填
func TestTombstoneWithoutMark(t *testing.T) {
	tomb, _ := NewTombstone(time.Second)
	if tomb.ShouldDropFill("k1", tomb.Ticket()) {
		t.Fatal("没有墓碑时不该丢弃回填")
	}
}

// TestTombstoneDropsFillAfterInvalidate 测试失效晚于回源开始的场景
//
// 【功能点】验证核心时序：读请求先开始回源，期间发生写失效，回源返回的旧值必须被丢弃
// 【测试流程】
// 1. 读请求取票据（此时逻辑时钟为 0）
// 2. 写请求失效该 key（逻辑时钟变为 1）
// 3. 回源返回时判定，应当丢弃这次回填
func TestTombstoneDropsFillAfterInvalidate(t *testing.T) {
	tomb, _ := NewTombstone(time.Second)

	ticket := tomb.Ticket()
	tomb.Mark("k1")

	if !tomb.ShouldDropFill("k1", ticket) {
		t.Fatal("失效发生在回源开始之后, 手里的值可能是旧的, 必须丢弃回填")
	}
}

// TestTombstoneAllowsFillAfterRead 测试失效早于回源开始的场景
//
// 【功能点】验证不会误杀新值：失效发生在回源开始之前时，回源拿到的一定是最新值
// 【测试流程】
// 1. 先失效
// 2. 之后才取票据发起回源
// 3. 判定应允许回填
func TestTombstoneAllowsFillAfterRead(t *testing.T) {
	tomb, _ := NewTombstone(time.Second)

	tomb.Mark("k1")
	ticket := tomb.Ticket()

	if tomb.ShouldDropFill("k1", ticket) {
		t.Fatal("失效发生在回源开始之前, 回源结果是新值, 不该被丢弃")
	}
}

// TestTombstoneInterleaved 测试连续失效与回填交错
//
// 【功能点】验证多次失效时，每个回填只与「它开始之后发生的失效」比较
// 【测试流程】
// 1. 读 A 取票据（时钟 0）
// 2. 失效一次（时钟 1）
// 3. 读 B 取票据（时钟 1）
// 4. 读 A 的回填应被丢弃，读 B 的回填应被放行
// 5. 再失效一次后，读 B 的回填也应被丢弃
func TestTombstoneInterleaved(t *testing.T) {
	tomb, _ := NewTombstone(time.Second)

	ticketA := tomb.Ticket()
	tomb.Mark("k1")
	ticketB := tomb.Ticket()

	if !tomb.ShouldDropFill("k1", ticketA) {
		t.Fatal("读 A 在失效之前开始, 回填应被丢弃")
	}
	if tomb.ShouldDropFill("k1", ticketB) {
		t.Fatal("读 B 在失效之后开始, 回填应被放行")
	}

	tomb.Mark("k1")
	if !tomb.ShouldDropFill("k1", ticketB) {
		t.Fatal("又发生一次失效后, 读 B 的回填也应被丢弃")
	}
}

// TestTombstoneExpires 测试墓碑到期后失去约束力
//
// 【功能点】验证墓碑只保留一个短窗口，不会永久阻止回填
// 【测试流程】
// 1. 用 30ms 的窗口打一个墓碑
// 2. 等待超过窗口
// 3. 用失效之前的票据判定，应允许回填
// 4. 墓碑应已被顺手清理
func TestTombstoneExpires(t *testing.T) {
	tomb, _ := NewTombstone(30 * time.Millisecond)

	ticket := tomb.Ticket()
	tomb.Mark("k1")
	time.Sleep(60 * time.Millisecond)

	if tomb.ShouldDropFill("k1", ticket) {
		t.Fatal("墓碑已超出保留窗口, 不该继续阻止回填")
	}
	if tomb.Len() != 0 {
		t.Fatalf("过期墓碑应被顺手清理, 当前剩余 %d", tomb.Len())
	}
}

// TestTombstoneMarkedAtAndSweep 测试墓碑查询与清理
//
// 【功能点】验证 MarkedAt 只返回窗口内的墓碑，Sweep 能回收过期墓碑
// 【测试流程】
// 1. 打两个墓碑
// 2. 窗口内 MarkedAt 应可查到
// 3. 等待过期后 MarkedAt 应查不到
// 4. Sweep 应回收 2 条
func TestTombstoneMarkedAtAndSweep(t *testing.T) {
	tomb, _ := NewTombstone(30 * time.Millisecond)
	tomb.Mark("k1")
	tomb.Mark("k2")

	if _, ok := tomb.MarkedAt("k1"); !ok {
		t.Fatal("窗口内应能查到墓碑")
	}

	time.Sleep(60 * time.Millisecond)
	if _, ok := tomb.MarkedAt("k1"); ok {
		t.Fatal("超出窗口后不该再返回墓碑")
	}
	if n := tomb.Sweep(); n != 2 {
		t.Fatalf("应清理 2 条墓碑, 实际 %d", n)
	}
}
