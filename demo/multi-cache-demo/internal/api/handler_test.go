// Package api HTTP 接口集成测试
//
// ==================== 测试说明 ====================
// 本文件把 handler -> service -> 多级缓存 -> L2(miniredis) -> DB(内存假仓储)
// 整条链路真实拼起来，用 httptest 起一个服务发真实 HTTP 请求，
// 不需要 MySQL、Redis 或 Docker 就能验证 demo 是否可运行。
//
// 测试覆盖内容：
// 1. 冷读回源 -> 二次读命中本地缓存（数据库只被访问一次）
// 2. 更新商品后失效缓存，下一次读拿到新值
// 3. 商品不存在返回 404，且空值被缓存住不再穿透
// 4. 非法参数返回 400
// 5. 分层排查接口 /cache/inspect 的输出
// 6. 分层统计接口 /stats
// 7. 运行时开关 /switch 关闭本地缓存后退化成单层缓存
//
// 运行测试：go test ./internal/api/...
// ==================================================
package api

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"

	"multi-cache-demo/internal/cache"
	"multi-cache-demo/internal/localcache"
	"multi-cache-demo/internal/model"
	"multi-cache-demo/internal/product"
	"multi-cache-demo/internal/store"
)

// fakeRepo 是内存版商品仓储, 用来替代 MySQL。
type fakeRepo struct {
	mu       sync.Mutex
	products map[int64]*model.Product
	getCalls atomic.Int64
}

// newFakeRepo 构造带一条初始数据的假仓储。
func newFakeRepo() *fakeRepo {
	return &fakeRepo{products: map[int64]*model.Product{
		1: {ID: 1, Name: "机械键盘 87 键", PriceCents: 39900, Version: 0, UpdatedAt: time.Now()},
	}}
}

// GetByID 查询商品。
func (r *fakeRepo) GetByID(_ context.Context, id int64) (*model.Product, error) {
	r.getCalls.Add(1)
	r.mu.Lock()
	defer r.mu.Unlock()
	p, ok := r.products[id]
	if !ok {
		return nil, store.ErrNotFound
	}
	cp := *p
	return &cp, nil
}

// Update 更新商品。
func (r *fakeRepo) Update(_ context.Context, id int64, name string, priceCents int64) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	p, ok := r.products[id]
	if !ok {
		return store.ErrNotFound
	}
	p.Name = name
	p.PriceCents = priceCents
	p.Version++
	p.UpdatedAt = time.Now()
	return nil
}

// testServer 是一套装配好的测试服务。
type testServer struct {
	srv  *httptest.Server
	repo *fakeRepo
	mc   *cache.MultiCache
}

// newTestServer 按与 cmd/server 相同的顺序装配整条链路。
func newTestServer(t *testing.T) *testServer {
	t.Helper()

	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })

	l1, err := localcache.New(localcache.Options{MaxEntries: 100, Shards: 4, DefaultTTL: time.Second})
	if err != nil {
		t.Fatalf("创建本地缓存失败: %v", err)
	}
	tomb, err := localcache.NewTombstone(500 * time.Millisecond)
	if err != nil {
		t.Fatalf("创建墓碑失败: %v", err)
	}

	repo := newFakeRepo()
	loader, err := product.NewLoader(repo)
	if err != nil {
		t.Fatalf("创建回源数据源失败: %v", err)
	}

	logger := slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelError}))
	mc, err := cache.New(l1, tomb, rdb, loader, nil, cache.Options{
		NodeID:                "test-node",
		L1TTL:                 time.Second,
		L2TTL:                 time.Minute,
		NullTTL:               10 * time.Second,
		LoadTimeout:           2 * time.Second,
		DegradeMaxConcurrency: 8,
		L1Enabled:             true,
	}, logger)
	if err != nil {
		t.Fatalf("创建多级缓存失败: %v", err)
	}

	svc, err := product.NewService(repo, mc, logger)
	if err != nil {
		t.Fatalf("创建商品服务失败: %v", err)
	}
	h, err := NewHandler(svc, mc, 3*time.Second, logger)
	if err != nil {
		t.Fatalf("创建 handler 失败: %v", err)
	}

	srv := httptest.NewServer(h.Routes())
	t.Cleanup(srv.Close)
	return &testServer{srv: srv, repo: repo, mc: mc}
}

// getJSON 发起 GET 请求并解析统一响应结构。
func (ts *testServer) getJSON(t *testing.T, path string, out any) int {
	t.Helper()
	resp, err := http.Get(ts.srv.URL + path)
	if err != nil {
		t.Fatalf("请求 %s 失败: %v", path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	return decodeResp(t, resp, out)
}

// postJSON 发起 POST 请求并解析统一响应结构。
func (ts *testServer) postJSON(t *testing.T, path string, body any, out any) int {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		if err := json.NewEncoder(&buf).Encode(body); err != nil {
			t.Fatalf("序列化请求体失败: %v", err)
		}
	}
	resp, err := http.Post(ts.srv.URL+path, "application/json", &buf)
	if err != nil {
		t.Fatalf("请求 %s 失败: %v", path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	return decodeResp(t, resp, out)
}

// decodeResp 解析响应体中的 data 字段。
func decodeResp(t *testing.T, resp *http.Response, out any) int {
	t.Helper()
	var r struct {
		Code    string          `json:"code"`
		Message string          `json:"message"`
		Data    json.RawMessage `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&r); err != nil {
		t.Fatalf("解析响应失败: %v", err)
	}
	if out != nil && len(r.Data) > 0 {
		if err := json.Unmarshal(r.Data, out); err != nil {
			t.Fatalf("解析 data 失败: %v (原始: %s)", err, r.Data)
		}
	}
	return resp.StatusCode
}

// productResp 是读商品接口的 data 结构。
type productResp struct {
	Product  model.Product `json:"product"`
	NodeID   string        `json:"nodeID"`
	CacheKey string        `json:"cacheKey"`
}

// TestHTTPReadPath 测试读路径
//
// 【功能点】验证首次读回源数据库、二次读命中本地缓存，数据库只被访问一次
// 【测试流程】
// 1. 首次 GET /product?id=1，校验返回内容与缓存 key
// 2. 再读 4 次
// 3. 校验数据库只被访问了 1 次
// 4. 校验 /stats 中 L1 命中 4 次、回源 1 次
func TestHTTPReadPath(t *testing.T) {
	ts := newTestServer(t)

	var got productResp
	if code := ts.getJSON(t, "/product?id=1", &got); code != http.StatusOK {
		t.Fatalf("状态码应为 200, 实际 %d", code)
	}
	if got.Product.Name != "机械键盘 87 键" {
		t.Fatalf("商品名称异常: %s", got.Product.Name)
	}
	if got.CacheKey != "mc:product:1" {
		t.Fatalf("缓存 key 异常: %s", got.CacheKey)
	}
	if got.NodeID != "test-node" {
		t.Fatalf("实例标识异常: %s", got.NodeID)
	}

	for i := 0; i < 4; i++ {
		ts.getJSON(t, "/product?id=1", nil)
	}
	if calls := ts.repo.getCalls.Load(); calls != 1 {
		t.Fatalf("数据库应只被访问 1 次, 实际 %d 次", calls)
	}

	var st cache.Stats
	ts.getJSON(t, "/stats", &st)
	if st.L1Hit != 4 || st.DBLoad != 1 {
		t.Fatalf("分层统计异常: l1=%d l2=%d db=%d", st.L1Hit, st.L2Hit, st.DBLoad)
	}
}

// TestHTTPUpdateInvalidatesCache 测试写路径
//
// 【功能点】验证更新商品后缓存被失效，下一次读取拿到新值而不是旧值
// 【测试流程】
// 1. 预热读取
// 2. POST /product 更新名称与价格
// 3. 校验两层缓存都已清空（通过 inspect）
// 4. 再读一次，应拿到新值且版本号加一
func TestHTTPUpdateInvalidatesCache(t *testing.T) {
	ts := newTestServer(t)
	ts.getJSON(t, "/product?id=1", nil)

	body := map[string]any{"id": 1, "name": "机械键盘 104 键", "priceCents": 45900}
	if code := ts.postJSON(t, "/product", body, nil); code != http.StatusOK {
		t.Fatalf("更新应返回 200, 实际 %d", code)
	}

	var ins cache.InspectResult
	ts.getJSON(t, "/cache/inspect?id=1", &ins)
	if ins.L1.Exists {
		t.Fatal("更新后 L1 应已被清空")
	}
	if ins.L2.Exists {
		t.Fatal("更新后 L2 应已被清空")
	}

	var got productResp
	ts.getJSON(t, "/product?id=1", &got)
	if got.Product.Name != "机械键盘 104 键" || got.Product.PriceCents != 45900 {
		t.Fatalf("应读到更新后的值, 实际 %+v", got.Product)
	}
	if got.Product.Version != 1 {
		t.Fatalf("版本号应为 1, 实际 %d", got.Product.Version)
	}
}

// TestHTTPNotFoundAndNullCache 测试不存在的商品
//
// 【功能点】验证返回 404，并且「查无此数据」被缓存住，不会每次都穿透到数据库
// 【测试流程】
// 1. 请求一个不存在的商品，应返回 404
// 2. 再请求两次
// 3. 校验数据库只被访问了 1 次
func TestHTTPNotFoundAndNullCache(t *testing.T) {
	ts := newTestServer(t)

	for i := 0; i < 3; i++ {
		if code := ts.getJSON(t, "/product?id=999", nil); code != http.StatusNotFound {
			t.Fatalf("第 %d 次请求状态码应为 404, 实际 %d", i, code)
		}
	}
	if calls := ts.repo.getCalls.Load(); calls != 1 {
		t.Fatalf("空值应被缓存住, 数据库应只被访问 1 次, 实际 %d 次", calls)
	}
}

// TestHTTPInvalidArgs 测试参数校验
//
// 【功能点】验证非法参数在接口层被拦下，不会带着脏参数往下走
// 【测试流程】
// 1. id 非数字应返回 400
// 2. id 为 0 应返回 400
// 3. 更新接口传非法 JSON 应返回 400
func TestHTTPInvalidArgs(t *testing.T) {
	ts := newTestServer(t)

	if code := ts.getJSON(t, "/product?id=abc", nil); code != http.StatusBadRequest {
		t.Fatalf("id 非数字应返回 400, 实际 %d", code)
	}
	if code := ts.getJSON(t, "/product?id=0", nil); code != http.StatusBadRequest {
		t.Fatalf("id 为 0 应返回 400, 实际 %d", code)
	}

	resp, err := http.Post(ts.srv.URL+"/product", "application/json", bytes.NewBufferString("{bad json"))
	if err != nil {
		t.Fatalf("请求失败: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("非法 JSON 应返回 400, 实际 %d", resp.StatusCode)
	}
}

// TestHTTPInspectReportsLayers 测试分层排查接口
//
// 【功能点】验证 inspect 能一次看清三层的值与剩余 TTL，并给出一致性判定
// 【测试流程】
// 1. 预热读取
// 2. 调用 /cache/inspect
// 3. 校验三层都存在、TTL 非空、判定为一致
func TestHTTPInspectReportsLayers(t *testing.T) {
	ts := newTestServer(t)
	ts.getJSON(t, "/product?id=1", nil)

	var ins cache.InspectResult
	if code := ts.getJSON(t, "/cache/inspect?id=1", &ins); code != http.StatusOK {
		t.Fatalf("状态码应为 200, 实际 %d", code)
	}
	if !ins.L1.Exists || !ins.L2.Exists || !ins.DB.Exists {
		t.Fatalf("三层都应有值: %+v", ins)
	}
	if ins.L1.TTL == "" || ins.L2.TTL == "" {
		t.Fatalf("两层缓存都应有剩余 TTL: l1=%q l2=%q", ins.L1.TTL, ins.L2.TTL)
	}
	if !ins.Consistent {
		t.Fatalf("预热后应判定为一致, 实际说明: %s", ins.Note)
	}
	if ins.Key != "mc:product:1" {
		t.Fatalf("key 异常: %s", ins.Key)
	}
}

// TestHTTPSwitchDisablesL1 测试运行时开关
//
// 【功能点】验证关闭本地缓存后退化成单层 Redis 缓存，用于做对照实验
// 【测试流程】
// 1. 预热读取
// 2. POST /switch?l1=false
// 3. 再读 3 次
// 4. 校验 L1 命中数为 0、L2 命中数为 3，数据库未被重复访问
func TestHTTPSwitchDisablesL1(t *testing.T) {
	ts := newTestServer(t)
	ts.getJSON(t, "/product?id=1", nil)

	var sw map[string]any
	if code := ts.postJSON(t, "/switch?l1=false", nil, &sw); code != http.StatusOK {
		t.Fatalf("开关接口应返回 200, 实际 %d", code)
	}
	if enabled, ok := sw["l1Enabled"].(bool); !ok || enabled {
		t.Fatalf("开关响应异常: %v", sw)
	}

	for i := 0; i < 3; i++ {
		ts.getJSON(t, "/product?id=1", nil)
	}

	var st cache.Stats
	ts.getJSON(t, "/stats", &st)
	if st.L1Hit != 0 {
		t.Fatalf("L1 已关闭, 不该有命中, 实际 %d", st.L1Hit)
	}
	if st.L2Hit != 3 {
		t.Fatalf("应有 3 次 L2 命中, 实际 %d", st.L2Hit)
	}
	if calls := ts.repo.getCalls.Load(); calls != 1 {
		t.Fatalf("不该重复回源数据库, 实际 %d 次", calls)
	}
	if st.L1Enabled {
		t.Fatal("统计里 l1Enabled 应为 false")
	}
}

// TestHTTPSwitchRequiresParam 测试开关接口的参数校验
//
// 【功能点】验证不带任何参数调用开关接口时返回 400 而不是静默成功
// 【测试流程】
// 1. POST /switch 不带参数
// 2. 校验返回 400
func TestHTTPSwitchRequiresParam(t *testing.T) {
	ts := newTestServer(t)
	if code := ts.postJSON(t, "/switch", nil, nil); code != http.StatusBadRequest {
		t.Fatalf("不带参数应返回 400, 实际 %d", code)
	}
}

// TestHTTPHealthz 测试健康检查
//
// 【功能点】验证健康检查接口可用
// 【测试流程】
// 1. GET /healthz
// 2. 校验返回 200 且 status 为 ok
func TestHTTPHealthz(t *testing.T) {
	ts := newTestServer(t)
	var out map[string]string
	if code := ts.getJSON(t, "/healthz", &out); code != http.StatusOK {
		t.Fatalf("状态码应为 200, 实际 %d", code)
	}
	if out["status"] != "ok" {
		t.Fatalf("健康检查输出异常: %v", out)
	}
}

// 保证 fakeRepo 满足 product.Repo 接口。
var _ product.Repo = (*fakeRepo)(nil)
