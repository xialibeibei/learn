// Package store 商品仓储测试
//
// ==================== 测试说明 ====================
// 本文件用一个手写的假 database/sql 驱动测试仓储，不需要真的 MySQL。
//
// 之所以要为这层写测试，是因为 GetByID 里那个「模拟延迟注入在查询之后」的顺序
// 是整个 demo 最核心实验的前提：延迟放错位置，实验会「通过」，但验证的是一个
// 根本不存在的场景（见 TestProductRepoLatencyAppliedAfterRowIsRead）。
// 这种错误不会让任何断言变红，只会让人相信一个假结论，所以必须显式锁住。
//
// 测试覆盖内容：
// 1. 构造参数校验（db 为空、延迟为负）
// 2. GetByID 入参校验与记录不存在的映射（sql.ErrNoRows -> ErrNotFound）
// 3. 模拟延迟必须注入在「读到行之后」，返回的是查询开始那一刻的数据
// 4. 模拟延迟期间支持 context 取消，不会白等满整个延迟
// 5. Update 入参校验
// 6. Update 影响行数为 0 时的存在性复核（值没变 vs 记录不存在）
//
// 运行测试：go test ./internal/store/...
// ==================================================
package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// ---------------------------------------------------------------------------
// 假驱动: 只实现 QueryerContext 与 ExecerContext, 足够支撑 QueryRow / Exec。
// 用假驱动而不是 sqlmock 之类的库, 是为了能精确观测「查询发生在哪一刻」。
// ---------------------------------------------------------------------------

// stubData 是假驱动背后的那一行数据, 同时记录被访问的过程。
type stubData struct {
	mu sync.Mutex

	name       string
	priceCents int64
	version    int64
	updatedAt  time.Time
	// missing 为 true 时查询返回零行
	missing bool

	// execAffected 是 Exec 返回的影响行数
	execAffected int64

	queryCalls int
	// queryAt 是第一次查询真正发生的时刻, 用来判断延迟被注入在查询前还是查询后
	queryAt time.Time
	// queried 在第一次查询发生时关闭, 让测试可以精确地「等查询发生之后再改数据」
	queried chan struct{}
}

// newStubData 造一行初始数据。
func newStubData(name string) *stubData {
	return &stubData{
		name:         name,
		priceCents:   10000,
		version:      1,
		updatedAt:    time.Now(),
		execAffected: 1,
		queried:      make(chan struct{}),
	}
}

// snapshot 返回当前行的快照, 模拟「查询在这一刻读到的数据」。
func (d *stubData) snapshot() []driver.Value {
	d.mu.Lock()
	defer d.mu.Unlock()

	d.queryCalls++
	if d.queryCalls == 1 {
		d.queryAt = time.Now()
		close(d.queried)
	}
	return []driver.Value{int64(1), d.name, d.priceCents, d.version, d.updatedAt}
}

func (d *stubData) setName(name string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.name = name
}

func (d *stubData) firstQueryAt() time.Time {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.queryAt
}

func (d *stubData) calls() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.queryCalls
}

func (d *stubData) isMissing() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.missing
}

func (d *stubData) affected() int64 {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.execAffected
}

// stubRegistry 让每个测试拿到互不干扰的假数据: DSN 就是注册表的 key。
var (
	stubRegistry sync.Map
	stubRegister sync.Once
	stubSeq      atomic.Int64
)

// openStub 注册一份假数据并返回连到它的 *sql.DB。
func openStub(t *testing.T, data *stubData) *sql.DB {
	t.Helper()

	stubRegister.Do(func() { sql.Register("stub-product", stubDriver{}) })

	dsn := fmt.Sprintf("stub-%d", stubSeq.Add(1))
	stubRegistry.Store(dsn, data)

	db, err := sql.Open("stub-product", dsn)
	if err != nil {
		t.Fatalf("打开假数据库失败: %v", err)
	}
	t.Cleanup(func() {
		_ = db.Close()
		stubRegistry.Delete(dsn)
	})
	return db
}

// stubDriver 实现 driver.Driver。
type stubDriver struct{}

func (stubDriver) Open(dsn string) (driver.Conn, error) {
	v, ok := stubRegistry.Load(dsn)
	if !ok {
		return nil, fmt.Errorf("未注册的假数据源: %s", dsn)
	}
	return &stubConn{data: v.(*stubData)}, nil
}

// stubConn 实现 driver.Conn 以及带 context 的查询/执行接口。
type stubConn struct{ data *stubData }

func (c *stubConn) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("假驱动不支持 Prepare, 请使用带 context 的接口")
}

func (c *stubConn) Close() error { return nil }

func (c *stubConn) Begin() (driver.Tx, error) {
	return nil, errors.New("假驱动不支持事务")
}

// QueryContext 实现 driver.QueryerContext, 避免 database/sql 走 Prepare 路径。
func (c *stubConn) QueryContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Rows, error) {
	if !strings.HasPrefix(strings.ToUpper(strings.TrimSpace(query)), "SELECT") {
		return nil, fmt.Errorf("假驱动只支持 SELECT, 收到: %s", query)
	}
	if c.data.isMissing() {
		return &stubRows{}, nil
	}
	return &stubRows{values: c.data.snapshot()}, nil
}

// ExecContext 实现 driver.ExecerContext。
func (c *stubConn) ExecContext(_ context.Context, _ string, _ []driver.NamedValue) (driver.Result, error) {
	return stubResult{affected: c.data.affected()}, nil
}

// stubRows 实现 driver.Rows, values 为空表示零行。
type stubRows struct {
	values []driver.Value
	done   bool
}

func (r *stubRows) Columns() []string {
	return []string{"id", "name", "price_cents", "version", "updated_at"}
}

func (r *stubRows) Close() error { return nil }

func (r *stubRows) Next(dest []driver.Value) error {
	if r.done || len(r.values) == 0 {
		return io.EOF
	}
	copy(dest, r.values)
	r.done = true
	return nil
}

// stubResult 实现 driver.Result。
type stubResult struct{ affected int64 }

func (r stubResult) LastInsertId() (int64, error) { return 0, nil }
func (r stubResult) RowsAffected() (int64, error) { return r.affected, nil }

// ---------------------------------------------------------------------------
// 用例
// ---------------------------------------------------------------------------

// TestNewProductRepoValidation 测试仓储构造参数校验
//
// 【功能点】验证依赖为空、延迟为负时拒绝创建，而不是留到运行期才炸
// 【测试流程】
// 1. db 为 nil 应报错
// 2. 延迟为负应报错
// 3. 正常参数应创建成功
func TestNewProductRepoValidation(t *testing.T) {
	if _, err := NewProductRepo(nil, 0); err == nil {
		t.Fatal("db 为空时应当报错")
	}

	db := openStub(t, newStubData("旧值"))
	if _, err := NewProductRepo(db, -time.Second); err == nil {
		t.Fatal("延迟为负时应当报错")
	}
	if _, err := NewProductRepo(db, 0); err != nil {
		t.Fatalf("正常参数应创建成功, 实际: %v", err)
	}
}

// TestProductRepoGetByID 测试主键查询
//
// 【功能点】验证正常查询、入参校验与记录不存在的错误映射
// 【测试流程】
// 1. 非法 id 直接报错，且不产生任何查询
// 2. 正常查询返回完整字段
// 3. 记录不存在时返回 ErrNotFound（而不是把 sql.ErrNoRows 泄露给上层）
func TestProductRepoGetByID(t *testing.T) {
	data := newStubData("机械键盘 87 键")
	repo, err := NewProductRepo(openStub(t, data), 0)
	if err != nil {
		t.Fatalf("创建仓储失败: %v", err)
	}

	if _, err := repo.GetByID(context.Background(), 0); err == nil {
		t.Fatal("id 为 0 时应当报错")
	}
	if calls := data.calls(); calls != 0 {
		t.Fatalf("入参校验不该发起查询, 实际查询 %d 次", calls)
	}

	p, err := repo.GetByID(context.Background(), 1)
	if err != nil {
		t.Fatalf("查询失败: %v", err)
	}
	if p.Name != "机械键盘 87 键" || p.PriceCents != 10000 || p.Version != 1 {
		t.Fatalf("查询结果与假数据不一致: %+v", p)
	}

	data.mu.Lock()
	data.missing = true
	data.mu.Unlock()
	if _, err := repo.GetByID(context.Background(), 1); !errors.Is(err, ErrNotFound) {
		t.Fatalf("记录不存在时应返回 ErrNotFound, 实际: %v", err)
	}
}

// TestProductRepoLatencyAppliedAfterRowIsRead 测试模拟延迟的注入位置
//
// 【功能点】锁死「延迟必须注入在读到行之后」这个顺序。
//
// 一条真正的慢查询是「在 T0 读到当时的数据、在 T0+N 才把结果返回给调用方」，
// 旧值正是这样被带出生产事故的。如果把 sleep 放在查询之前，查询实际发生在 T0+N，
// 读到的必然是最新数据 —— 那么依赖它的「慢回源写回旧值」实验就永远造不出目标时序，
// 表面上跑通了，实际验证的是一个不存在的场景。
//
// 【测试流程】
// 1. 用 300ms 的模拟延迟发起一次查询（放到后台）
// 2. 等假驱动报告「查询已发生」，此时立刻改数据，模拟慢查询期间的写请求
// 3. 校验返回值仍是查询开始那一刻的旧值
// 4. 校验查询发生在延迟之前（这是区分两种实现的关键断言）
// 5. 校验整体耗时确实覆盖了延迟，确保延迟没被跳过
func TestProductRepoLatencyAppliedAfterRowIsRead(t *testing.T) {
	const latency = 300 * time.Millisecond

	data := newStubData("旧值")
	repo, err := NewProductRepo(openStub(t, data), latency)
	if err != nil {
		t.Fatalf("创建仓储失败: %v", err)
	}

	type outcome struct {
		name string
		err  error
	}
	done := make(chan outcome, 1)

	start := time.Now()
	go func() {
		p, err := repo.GetByID(context.Background(), 1)
		if err != nil {
			done <- outcome{err: err}
			return
		}
		done <- outcome{name: p.Name}
	}()

	// 步骤 2: 等查询真的发生了再改数据, 保证「写」严格晚于「读到行」
	select {
	case <-data.queried:
	case <-time.After(5 * time.Second):
		t.Fatal("查询迟迟没有发生")
	}
	data.setName("新值")

	got := <-done
	if got.err != nil {
		t.Fatalf("查询失败: %v", got.err)
	}

	// 步骤 3
	if got.name != "旧值" {
		t.Fatalf("应返回查询开始那一刻的值「旧值」, 实际 %q: 模拟延迟很可能被放到了查询之前", got.name)
	}

	// 步骤 4: 查询必须发生在延迟之前, 留一半延迟作为调度余量
	if elapsed := data.firstQueryAt().Sub(start); elapsed > latency/2 {
		t.Fatalf("查询在 %s 后才发生, 说明模拟延迟被注入在了查询之前; 它必须注入在读到行之后", elapsed)
	}

	// 步骤 5
	if elapsed := time.Since(start); elapsed < latency {
		t.Fatalf("整体耗时 %s 小于模拟延迟 %s, 延迟没有生效", elapsed, latency)
	}
}

// TestProductRepoLatencyRespectsContextCancel 测试延迟期间的取消
//
// 【功能点】验证模拟延迟不是死等：context 取消后立刻返回，而不是白等满整个延迟
// 【测试流程】
// 1. 用 5s 的模拟延迟发起查询
// 2. 等查询发生后取消 context
// 3. 校验很快返回且错误是 context.Canceled
func TestProductRepoLatencyRespectsContextCancel(t *testing.T) {
	data := newStubData("旧值")
	repo, err := NewProductRepo(openStub(t, data), 5*time.Second)
	if err != nil {
		t.Fatalf("创建仓储失败: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	errCh := make(chan error, 1)
	start := time.Now()
	go func() {
		_, err := repo.GetByID(ctx, 1)
		errCh <- err
	}()

	select {
	case <-data.queried:
	case <-time.After(5 * time.Second):
		t.Fatal("查询迟迟没有发生")
	}
	cancel()

	select {
	case err := <-errCh:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("应返回 context.Canceled, 实际: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("context 取消后应立刻返回, 不该等满整个延迟")
	}
	if elapsed := time.Since(start); elapsed >= 5*time.Second {
		t.Fatalf("耗时 %s, 说明取消没有生效", elapsed)
	}
}

// TestProductRepoUpdateValidation 测试更新入参校验
//
// 【功能点】验证非法 id、空名称、负价格在进 SQL 之前就被拦住
// 【测试流程】
// 1. id 非法应报错
// 2. 名称为空应报错
// 3. 价格为负应报错
func TestProductRepoUpdateValidation(t *testing.T) {
	repo, err := NewProductRepo(openStub(t, newStubData("旧值")), 0)
	if err != nil {
		t.Fatalf("创建仓储失败: %v", err)
	}
	ctx := context.Background()

	if err := repo.Update(ctx, 0, "新值", 100); err == nil {
		t.Fatal("id 非法时应当报错")
	}
	if err := repo.Update(ctx, 1, "", 100); err == nil {
		t.Fatal("名称为空时应当报错")
	}
	if err := repo.Update(ctx, 1, "新值", -1); err == nil {
		t.Fatal("价格为负时应当报错")
	}
}

// TestProductRepoUpdateAffectedZero 测试影响行数为 0 时的处理
//
// 【功能点】验证「值没变」不会被误报成「记录不存在」—— 两者的影响行数都是 0，
// 必须再查一次才能区分
// 【测试流程】
// 1. 影响行数为 1 时直接成功，且不产生额外查询
// 2. 影响行数为 0 但记录存在时返回 nil，并复核了一次存在性
// 3. 影响行数为 0 且记录不存在时返回 ErrNotFound
func TestProductRepoUpdateAffectedZero(t *testing.T) {
	ctx := context.Background()

	t.Run("影响行数为 1 时不复核", func(t *testing.T) {
		data := newStubData("旧值")
		repo, _ := NewProductRepo(openStub(t, data), 0)
		if err := repo.Update(ctx, 1, "新值", 200); err != nil {
			t.Fatalf("更新失败: %v", err)
		}
		if calls := data.calls(); calls != 0 {
			t.Fatalf("影响行数为 1 时无需复核, 实际查询 %d 次", calls)
		}
	})

	t.Run("影响行数为 0 且记录存在", func(t *testing.T) {
		data := newStubData("旧值")
		data.execAffected = 0
		repo, _ := NewProductRepo(openStub(t, data), 0)
		if err := repo.Update(ctx, 1, "旧值", 10000); err != nil {
			t.Fatalf("值没变不该被当成错误, 实际: %v", err)
		}
		if calls := data.calls(); calls != 1 {
			t.Fatalf("应复核一次存在性, 实际查询 %d 次", calls)
		}
	})

	t.Run("影响行数为 0 且记录不存在", func(t *testing.T) {
		data := newStubData("旧值")
		data.execAffected = 0
		data.missing = true
		repo, _ := NewProductRepo(openStub(t, data), 0)
		if err := repo.Update(ctx, 999, "新值", 200); !errors.Is(err, ErrNotFound) {
			t.Fatalf("记录不存在时应返回 ErrNotFound, 实际: %v", err)
		}
	})
}
