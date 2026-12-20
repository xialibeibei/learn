// Package store 异步下单结果存储测试
//
// ==================== 测试说明 ====================
// 本文件用 miniredis(纯 Go 实现的内存版 Redis) 验证异步下单结果的读写,
// 无需启动真实 Redis 或 docker-compose。
//
// 测试覆盖内容：
// 1. 写入后可以原样读回, 且带上了更新时间
// 2. 请求号不存在时返回 ErrResultNotFound 而不是空结果
// 3. 结果可被覆盖: 排队中 -> 成功, 是异步链路的正常状态流转
// 4. 结果 key 带 TTL, 不会永久堆积
// 5. 过期后读取返回 ErrResultNotFound
// 6. 终态判定 Settled 的正确性
// 7. 参数校验: 空请求号、非法活动 id
// 8. 结果 key 与库存 key 落在同一 hash tag 下
//
// 运行测试：go test ./internal/store/... -run Result -v
// ==================================================
package store

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

// newTestResultStore 启动内存版 Redis 并返回待测的结果存储。
func newTestResultStore(t *testing.T, ttl time.Duration) (*ResultStore, *miniredis.Miniredis) {
	t.Helper()

	mr := miniredis.RunT(t)
	cli := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = cli.Close() })

	s, err := NewResultStore(cli, ttl)
	if err != nil {
		t.Fatalf("创建 ResultStore 失败: %v", err)
	}
	return s, mr
}

// TestResultSaveAndGet 测试结果的写入与读回
//
// 【功能点】验证写进去的字段能原样读回, 且服务端补上了更新时间
// 【测试流程】
// 1. 写入一条成功结果
// 2. 读回并逐字段比对
// 3. 断言 UpdatedAt 已被服务端填充
func TestResultSaveAndGet(t *testing.T) {
	s, _ := newTestResultStore(t, time.Minute)
	ctx := context.Background()

	// 步骤 1: 写入
	want := Result{RequestID: "req-1", Status: ResultSuccess, OrderNo: "SK202608110001"}
	if err := s.Save(ctx, 1, want); err != nil {
		t.Fatalf("写入结果失败: %v", err)
	}

	// 步骤 2: 读回比对
	got, err := s.Get(ctx, 1, "req-1")
	if err != nil {
		t.Fatalf("读取结果失败: %v", err)
	}
	if got.RequestID != want.RequestID || got.Status != want.Status || got.OrderNo != want.OrderNo {
		t.Fatalf("读回的结果与写入不一致: %+v", got)
	}

	// 步骤 3: 更新时间必须被填充
	if got.UpdatedAt <= 0 {
		t.Fatalf("UpdatedAt 应当由服务端填充, 当前 %d", got.UpdatedAt)
	}
}

// TestResultGetNotFound 测试查询不存在的请求号
//
// 【功能点】验证查不到时返回明确的 ErrResultNotFound, 而不是零值结果
// 【测试流程】
// 1. 不写入任何数据
// 2. 直接查询一个不存在的请求号
// 3. 断言返回 ErrResultNotFound
func TestResultGetNotFound(t *testing.T) {
	s, _ := newTestResultStore(t, time.Minute)

	// 若这里返回的是零值 Result 而非错误, 客户端会把「查不到」误当成「未知状态」
	_, err := s.Get(context.Background(), 1, "not-exist")
	if !errors.Is(err, ErrResultNotFound) {
		t.Fatalf("期望 ErrResultNotFound, 实际 %v", err)
	}
}

// TestResultOverwriteQueuedToSuccess 测试排队中到成功的状态流转
//
// 【功能点】验证同一请求号的结果可被覆盖, 这是异步链路的正常流转
// 【测试流程】
// 1. 写入排队中
// 2. 确认读到排队中且未处于终态
// 3. 覆盖为成功
// 4. 确认读到成功且已处于终态
func TestResultOverwriteQueuedToSuccess(t *testing.T) {
	s, _ := newTestResultStore(t, time.Minute)
	ctx := context.Background()

	// 步骤 1-2: 排队中
	if err := s.Save(ctx, 1, Result{RequestID: "req-1", Status: ResultQueued}); err != nil {
		t.Fatalf("写入排队中失败: %v", err)
	}
	got, err := s.Get(ctx, 1, "req-1")
	if err != nil {
		t.Fatalf("读取失败: %v", err)
	}
	if got.Status != ResultQueued {
		t.Fatalf("期望 QUEUED, 实际 %s", got.Status)
	}
	if got.Settled() {
		t.Fatal("排队中不应被判定为终态, 否则客户端会提前停止轮询")
	}

	// 步骤 3-4: 覆盖为成功
	if err := s.Save(ctx, 1, Result{RequestID: "req-1", Status: ResultSuccess, OrderNo: "SK1"}); err != nil {
		t.Fatalf("覆盖为成功失败: %v", err)
	}
	got, err = s.Get(ctx, 1, "req-1")
	if err != nil {
		t.Fatalf("读取失败: %v", err)
	}
	if got.Status != ResultSuccess || got.OrderNo != "SK1" {
		t.Fatalf("期望 SUCCESS/SK1, 实际 %s/%s", got.Status, got.OrderNo)
	}
	if !got.Settled() {
		t.Fatal("成功应当是终态")
	}
}

// TestResultHasTTL 测试结果 key 带过期时间
//
// 【功能点】验证结果不会永久堆积。秒杀请求量常是库存量的上千倍,
// 结果 key 若不过期会持续占用内存
// 【测试流程】
// 1. 用 5 分钟 TTL 写入结果
// 2. 直接检查 miniredis 里该 key 的 TTL
// 3. 断言 TTL 落在 (0, 5min] 区间
func TestResultHasTTL(t *testing.T) {
	const ttl = 5 * time.Minute
	s, mr := newTestResultStore(t, ttl)

	if err := s.Save(context.Background(), 1, Result{RequestID: "req-1", Status: ResultQueued}); err != nil {
		t.Fatalf("写入结果失败: %v", err)
	}

	got := mr.TTL(resultKey(1, "req-1"))
	if got <= 0 || got > ttl {
		t.Fatalf("结果 key 的 TTL 异常: %s", got)
	}
}

// TestResultExpired 测试结果过期后的查询
//
// 【功能点】验证过期后查询返回 ErrResultNotFound, 客户端据此提示稍后再看
// 【测试流程】
// 1. 用较短 TTL 写入结果
// 2. 用 miniredis 快进时间越过 TTL
// 3. 断言查询返回 ErrResultNotFound
func TestResultExpired(t *testing.T) {
	s, mr := newTestResultStore(t, 10*time.Second)
	ctx := context.Background()

	if err := s.Save(ctx, 1, Result{RequestID: "req-1", Status: ResultSuccess}); err != nil {
		t.Fatalf("写入结果失败: %v", err)
	}

	// 快进超过 TTL
	mr.FastForward(11 * time.Second)

	if _, err := s.Get(ctx, 1, "req-1"); !errors.Is(err, ErrResultNotFound) {
		t.Fatalf("过期后应返回 ErrResultNotFound, 实际 %v", err)
	}
}

// TestResultValidation 测试参数校验
//
// 【功能点】验证非法入参被拦截, 避免写出脏 key
// 【测试流程】
// 1. 空请求号写入应报错
// 2. 非法活动 id 写入应报错
// 3. 空请求号查询应报错
// 4. 非法 TTL 创建存储应报错
func TestResultValidation(t *testing.T) {
	s, mr := newTestResultStore(t, time.Minute)
	ctx := context.Background()

	if err := s.Save(ctx, 1, Result{Status: ResultQueued}); err == nil {
		t.Fatal("空请求号应当报错")
	}
	if err := s.Save(ctx, 0, Result{RequestID: "req-1", Status: ResultQueued}); err == nil {
		t.Fatal("非法活动 id 应当报错")
	}
	if _, err := s.Get(ctx, 1, ""); err == nil {
		t.Fatal("空请求号查询应当报错")
	}

	cli := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = cli.Close() })
	if _, err := NewResultStore(cli, 0); err == nil {
		t.Fatal("TTL 为 0 应当报错")
	}
	if _, err := NewResultStore(nil, time.Minute); err == nil {
		t.Fatal("空客户端应当报错")
	}
}

// TestResultKeyShareHashTag 测试结果 key 与库存 key 同槽
//
// 【功能点】验证结果 key 带了与库存 key 相同的 hash tag。
// 集群模式下同槽才能把多个 key 放进同一个 Lua 脚本或事务
// 【测试流程】
// 1. 取同一活动的结果 key
// 2. 断言其中包含 {a:活动ID} 形式的 hash tag
// 3. 断言不同请求号的 key 互不相同
func TestResultKeyShareHashTag(t *testing.T) {
	k1 := resultKey(1, "req-1")
	k2 := resultKey(1, "req-2")

	if !strings.Contains(k1, "{a:1}") {
		t.Fatalf("结果 key 缺少 hash tag: %s", k1)
	}
	if k1 == k2 {
		t.Fatalf("不同请求号的 key 不应相同: %s", k1)
	}
}
