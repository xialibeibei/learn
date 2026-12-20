// Package store 大 V 列表缓存测试
//
// ==================== 测试说明 ====================
// 本文件用 miniredis + go-sqlmock 验证「我关注的大 V 列表」这层缓存。
// 断言方式是数据库期望: 缓存生效时 sqlmock 只会看到一次查询, 未生效则会看到两次,
// 因此它验证的是真正的缓存命中, 而不只是返回值相等。
//
// 测试覆盖内容：
// 1. 首次回源数据库并回填缓存, 第二次直接命中缓存
// 2. 空结果同样被缓存（防止大量无大 V 关注的用户穿透到数据库）
// 3. 缓存按粉丝数倒序返回, 与数据库排序规则一致
// 4. limit 生效
// 5. 关注操作会主动失效缓存
// 6. 非法入参防御
//
// 运行测试：go test -v ./internal/store/... -run BigV
// ==================================================
package store

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

// newTestCachedRelation 创建一个由 sqlmock 和 miniredis 支撑的带缓存关系链。
func newTestCachedRelation(t *testing.T) (*CachedRelation, sqlmock.Sqlmock, *redis.Client) {
	t.Helper()

	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("创建 sqlmock 失败: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	mr := miniredis.RunT(t)
	cli := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = cli.Close() })

	repo, err := NewRelationRepo(db)
	if err != nil {
		t.Fatalf("创建关系链仓储失败: %v", err)
	}
	cached, err := NewCachedRelation(repo, cli, time.Minute)
	if err != nil {
		t.Fatalf("创建缓存关系链失败: %v", err)
	}
	return cached, mock, cli
}

// expectBigVQuery 声明一次「查我关注的大 V」的数据库查询期望。
func expectBigVQuery(mock sqlmock.Sqlmock, rows *sqlmock.Rows) {
	mock.ExpectQuery("SELECT f.followee_id").WillReturnRows(rows)
}

// TestBigVCacheHitSecondTime 测试缓存命中
//
// 【功能点】验证第二次查询直接走缓存, 不再访问数据库
// 【测试流程】
// 1. 只声明一次数据库查询期望
// 2. 连续调用两次
// 3. 断言两次结果一致
// 4. 断言数据库期望全部被满足（说明第二次没有回源）
func TestBigVCacheHitSecondTime(t *testing.T) {
	ctx := context.Background()
	cached, mock, _ := newTestCachedRelation(t)

	// 步骤 1
	rows := sqlmock.NewRows([]string{"followee_id"}).AddRow(2001).AddRow(2002)
	expectBigVQuery(mock, rows)

	// 步骤 2
	first, err := cached.ListBigVFollowees(ctx, 1, 10000, 50)
	if err != nil {
		t.Fatalf("首次查询失败: %v", err)
	}
	second, err := cached.ListBigVFollowees(ctx, 1, 10000, 50)
	if err != nil {
		t.Fatalf("二次查询失败: %v", err)
	}

	// 步骤 3
	assertIDs(t, []int64{2001, 2002}, first)
	assertIDs(t, []int64{2001, 2002}, second)

	// 步骤 4: 只声明了一次查询, 若第二次也回源了这里会报「未预期的查询」
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("数据库期望未满足, 说明缓存没生效: %v", err)
	}
}

// TestBigVCacheEmptyResult 测试空结果缓存
//
// 【功能点】验证一个大 V 都不关注的用户不会每次都穿透到数据库
// 【测试流程】
// 1. 声明一次返回空结果的数据库查询
// 2. 连续调用两次
// 3. 断言两次都返回空
// 4. 断言只回源了一次
func TestBigVCacheEmptyResult(t *testing.T) {
	ctx := context.Background()
	cached, mock, _ := newTestCachedRelation(t)

	// 步骤 1
	expectBigVQuery(mock, sqlmock.NewRows([]string{"followee_id"}))

	// 步骤 2 与 3
	for i := 0; i < 2; i++ {
		got, err := cached.ListBigVFollowees(ctx, 5, 10000, 50)
		if err != nil {
			t.Fatalf("第 %d 次查询失败: %v", i+1, err)
		}
		if len(got) != 0 {
			t.Fatalf("应返回空结果, 实际 %v", got)
		}
	}

	// 步骤 4
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("空结果没有被缓存, 存在缓存穿透: %v", err)
	}
}

// TestBigVCacheKeepsOrderAndLimit 测试缓存的排序与截断
//
// 【功能点】验证从缓存读出的顺序与数据库排序一致, 且 limit 生效
// 【测试流程】
// 1. 数据库按粉丝数倒序返回 3 个大 V
// 2. 首次查询触发回填
// 3. 再用更小的 limit 查询, 断言取到的是前 2 个且顺序不变
func TestBigVCacheKeepsOrderAndLimit(t *testing.T) {
	ctx := context.Background()
	cached, mock, _ := newTestCachedRelation(t)

	// 步骤 1 与 2
	rows := sqlmock.NewRows([]string{"followee_id"}).AddRow(3001).AddRow(3002).AddRow(3003)
	expectBigVQuery(mock, rows)
	if _, err := cached.ListBigVFollowees(ctx, 7, 10000, 50); err != nil {
		t.Fatalf("首次查询失败: %v", err)
	}

	// 步骤 3
	got, err := cached.ListBigVFollowees(ctx, 7, 10000, 2)
	if err != nil {
		t.Fatalf("二次查询失败: %v", err)
	}
	assertIDs(t, []int64{3001, 3002}, got)
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("数据库期望未满足: %v", err)
	}
}

// TestBigVCacheInvalidatedByFollow 测试关注后缓存失效
//
// 【功能点】验证刚关注完一个大 V, 下次读取能立刻看到他, 而不用等 TTL 过期
// 【测试流程】
// 1. 首次查询回填缓存
// 2. 模拟一次完整的关注事务
// 3. 再次查询, 断言重新回源并拿到了新结果
func TestBigVCacheInvalidatedByFollow(t *testing.T) {
	ctx := context.Background()
	cached, mock, _ := newTestCachedRelation(t)

	// 步骤 1
	expectBigVQuery(mock, sqlmock.NewRows([]string{"followee_id"}).AddRow(2001))
	if _, err := cached.ListBigVFollowees(ctx, 1, 10000, 50); err != nil {
		t.Fatalf("首次查询失败: %v", err)
	}

	// 步骤 2: 关注表、粉丝表、粉丝数三条语句在同一事务里
	mock.ExpectBegin()
	mock.ExpectExec("INSERT IGNORE INTO t_follow").WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectExec("INSERT IGNORE INTO t_fan").WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectExec("UPDATE t_user SET fans_count").WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()
	if err := cached.Follow(ctx, 1, 2002); err != nil {
		t.Fatalf("关注失败: %v", err)
	}

	// 步骤 3: 缓存已被删除, 这次必须重新回源
	expectBigVQuery(mock, sqlmock.NewRows([]string{"followee_id"}).AddRow(2001).AddRow(2002))
	got, err := cached.ListBigVFollowees(ctx, 1, 10000, 50)
	if err != nil {
		t.Fatalf("关注后查询失败: %v", err)
	}
	assertIDs(t, []int64{2001, 2002}, got)
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("数据库期望未满足: %v", err)
	}
}

// TestNewCachedRelationValidation 测试构造与入参校验
//
// 【功能点】验证非法依赖与非法入参在进入缓存逻辑前就被拒绝
// 【测试流程】
// 1. 仓储为空
// 2. redis 客户端为空
// 3. TTL 非法
// 4. 查询时用户 id 与 limit 非法
func TestNewCachedRelationValidation(t *testing.T) {
	ctx := context.Background()

	mr := miniredis.RunT(t)
	cli := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	defer func() { _ = cli.Close() }()

	// 步骤 1
	if _, err := NewCachedRelation(nil, cli, time.Minute); err == nil {
		t.Fatal("仓储为空时应当创建失败")
	}

	repo, err := NewRelationRepo(&sql.DB{})
	if err != nil {
		t.Fatalf("创建仓储失败: %v", err)
	}

	// 步骤 2
	if _, err := NewCachedRelation(repo, nil, time.Minute); err == nil {
		t.Fatal("redis 客户端为空时应当创建失败")
	}

	// 步骤 3
	if _, err := NewCachedRelation(repo, cli, 0); err == nil {
		t.Fatal("TTL 为 0 时应当创建失败")
	}

	// 步骤 4
	cached, err := NewCachedRelation(repo, cli, time.Minute)
	if err != nil {
		t.Fatalf("创建缓存关系链失败: %v", err)
	}
	if _, err := cached.ListBigVFollowees(ctx, 0, 10000, 10); err == nil {
		t.Fatal("用户 id 为 0 时应当报错")
	}
	if _, err := cached.ListBigVFollowees(ctx, 1, 10000, 0); err == nil {
		t.Fatal("limit 为 0 时应当报错")
	}
}
