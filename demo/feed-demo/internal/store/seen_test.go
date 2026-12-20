// Package store 已读曝光去重测试
//
// ==================== 测试说明 ====================
// 本文件用 miniredis 验证曝光记录的写入、批量判重与自动裁剪。
//
// 测试覆盖内容：
// 1. 未曝光时全部保留
// 2. 标记后被正确剔除, 且保持候选原有顺序
// 3. 部分命中时只剔除命中的那部分
// 4. 条数上限裁剪（防大 Key）, 被裁掉的内容可以再次出现
// 5. 重复标记同一条内容不会产生多份记录
// 6. 清空曝光记录
// 7. 非法入参防御
//
// 运行测试：go test -v ./internal/store/... -run Seen
// ==================================================
package store

import (
	"context"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

// newTestSeenStore 创建一个基于 miniredis 的曝光记录存储。
func newTestSeenStore(t *testing.T, maxLen int64) *SeenStore {
	t.Helper()

	mr := miniredis.RunT(t)
	cli := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = cli.Close() })

	s, err := NewSeenStore(cli, time.Hour, maxLen)
	if err != nil {
		t.Fatalf("创建曝光存储失败: %v", err)
	}
	return s
}

// TestSeenFilterWithoutMark 测试未曝光时的行为
//
// 【功能点】验证没有任何曝光记录时候选原样返回
// 【测试流程】
// 1. 不做任何标记
// 2. 过滤一批候选
// 3. 断言全部保留
func TestSeenFilterWithoutMark(t *testing.T) {
	ctx := context.Background()
	s := newTestSeenStore(t, 100)

	got, err := s.Filter(ctx, 1, []int64{11, 12, 13})
	if err != nil {
		t.Fatalf("过滤失败: %v", err)
	}
	assertIDs(t, []int64{11, 12, 13}, got)
}

// TestSeenFilterAfterMark 测试标记后的去重
//
// 【功能点】验证已曝光的内容被剔除, 且剩余部分保持原有顺序
// 【测试流程】
// 1. 标记 3 条内容
// 2. 用包含已标记和未标记的候选去过滤
// 3. 断言只剩未标记的, 且顺序不变
func TestSeenFilterAfterMark(t *testing.T) {
	ctx := context.Background()
	s := newTestSeenStore(t, 100)

	// 步骤 1
	if err := s.Mark(ctx, 1, []int64{21, 22, 23}); err != nil {
		t.Fatalf("标记失败: %v", err)
	}

	// 步骤 2 与 3
	got, err := s.Filter(ctx, 1, []int64{25, 22, 24, 21, 26})
	if err != nil {
		t.Fatalf("过滤失败: %v", err)
	}
	assertIDs(t, []int64{25, 24, 26}, got)
}

// TestSeenIsolatedByUser 测试用户之间互不干扰
//
// 【功能点】验证曝光记录是用户维度的, 甲看过不影响乙
// 【测试流程】
// 1. 给用户 1 标记内容
// 2. 用用户 2 的身份过滤同一批内容
// 3. 断言用户 2 不受影响
func TestSeenIsolatedByUser(t *testing.T) {
	ctx := context.Background()
	s := newTestSeenStore(t, 100)

	// 步骤 1
	if err := s.Mark(ctx, 1, []int64{31, 32}); err != nil {
		t.Fatalf("标记失败: %v", err)
	}

	// 步骤 2 与 3
	got, err := s.Filter(ctx, 2, []int64{31, 32})
	if err != nil {
		t.Fatalf("过滤失败: %v", err)
	}
	assertIDs(t, []int64{31, 32}, got)
}

// TestSeenTrimByMaxLen 测试条数上限裁剪
//
// 【功能点】验证曝光记录不会无限膨胀, 被裁掉的旧内容可以再次出现
// 【测试流程】
// 1. 上限设为 3, 依次标记 5 条内容
// 2. 过滤这 5 条
// 3. 断言最早的 2 条因为被裁剪而重新可见, 最新的 3 条仍被判为已读
func TestSeenTrimByMaxLen(t *testing.T) {
	ctx := context.Background()
	s := newTestSeenStore(t, 3)

	// 步骤 1: 分次标记, 保证时间戳递增, 裁剪时丢弃的是最早的
	for _, id := range []int64{41, 42, 43, 44, 45} {
		if err := s.Mark(ctx, 1, []int64{id}); err != nil {
			t.Fatalf("标记失败: %v", err)
		}
		time.Sleep(2 * time.Millisecond)
	}

	// 步骤 2 与 3
	got, err := s.Filter(ctx, 1, []int64{41, 42, 43, 44, 45})
	if err != nil {
		t.Fatalf("过滤失败: %v", err)
	}
	assertIDs(t, []int64{41, 42}, got)
}

// TestSeenMarkIdempotent 测试重复标记
//
// 【功能点】验证同一条内容被多次标记不会占用多份记录, 从而错误触发裁剪
// 【测试流程】
// 1. 上限设为 3, 把同一条内容标记 5 次
// 2. 再标记另外 2 条
// 3. 断言 3 条都被判为已读（说明重复标记没有挤掉别人）
func TestSeenMarkIdempotent(t *testing.T) {
	ctx := context.Background()
	s := newTestSeenStore(t, 3)

	// 步骤 1
	for i := 0; i < 5; i++ {
		if err := s.Mark(ctx, 1, []int64{51}); err != nil {
			t.Fatalf("标记失败: %v", err)
		}
	}

	// 步骤 2
	if err := s.Mark(ctx, 1, []int64{52, 53}); err != nil {
		t.Fatalf("标记失败: %v", err)
	}

	// 步骤 3
	got, err := s.Filter(ctx, 1, []int64{51, 52, 53})
	if err != nil {
		t.Fatalf("过滤失败: %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("3 条都应被判为已读, 实际剩余 %v", got)
	}
}

// TestSeenClear 测试清空曝光记录
//
// 【功能点】验证清空后内容重新可见, 便于反复实验
// 【测试流程】
// 1. 标记内容
// 2. 清空
// 3. 断言过滤后全部保留
func TestSeenClear(t *testing.T) {
	ctx := context.Background()
	s := newTestSeenStore(t, 100)

	// 步骤 1
	if err := s.Mark(ctx, 1, []int64{61, 62}); err != nil {
		t.Fatalf("标记失败: %v", err)
	}

	// 步骤 2
	if err := s.Clear(ctx, 1); err != nil {
		t.Fatalf("清空失败: %v", err)
	}

	// 步骤 3
	got, err := s.Filter(ctx, 1, []int64{61, 62})
	if err != nil {
		t.Fatalf("过滤失败: %v", err)
	}
	assertIDs(t, []int64{61, 62}, got)
}

// TestSeenInvalidArgs 测试非法入参防御
//
// 【功能点】验证非法配置与非法入参被及时拒绝
// 【测试流程】
// 1. 用非法 TTL 与上限创建
// 2. 用非法用户 id 过滤和标记
// 3. 空候选不报错
func TestSeenInvalidArgs(t *testing.T) {
	ctx := context.Background()

	mr := miniredis.RunT(t)
	cli := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	defer func() { _ = cli.Close() }()

	// 步骤 1
	if _, err := NewSeenStore(nil, time.Hour, 10); err == nil {
		t.Fatal("redis 客户端为空时应当创建失败")
	}
	if _, err := NewSeenStore(cli, 0, 10); err == nil {
		t.Fatal("TTL 为 0 时应当创建失败")
	}
	if _, err := NewSeenStore(cli, time.Hour, 0); err == nil {
		t.Fatal("上限为 0 时应当创建失败")
	}

	s := newTestSeenStore(t, 10)

	// 步骤 2
	if _, err := s.Filter(ctx, 0, []int64{1}); err == nil {
		t.Fatal("用户 id 为 0 时过滤应当报错")
	}
	if err := s.Mark(ctx, 0, []int64{1}); err == nil {
		t.Fatal("用户 id 为 0 时标记应当报错")
	}

	// 步骤 3
	if err := s.Mark(ctx, 1, nil); err != nil {
		t.Fatalf("标记空列表不应报错: %v", err)
	}
}
