// Package cache 实现「L1 进程内缓存 + L2 Redis + DB」的多级缓存。
//
// 读路径:  L1 -> singleflight 合并 -> L2 -> DB, 命中后逐层回填
// 写路径:  写 DB(调用方完成) -> 打墓碑 -> 删 L1 -> 删 L2 -> 广播失效
//
// 这里刻意把四个容易被忽略的点都实现出来, 它们才是多级缓存真正的难点:
//
//  1. **层间失效**: L1 在每个实例的进程内, 没有任何天然同步机制, 必须靠
//     「短 TTL 兜底 + 广播加速」两条腿走路, 只有其中一条都会出问题
//  2. **回填覆盖**: 慢回源可能在失效之后把旧值写回来, 用墓碑抑制(见 localcache.Tombstone)
//  3. **降级限流**: L2 故障时 L1 挡不住的流量会全部落到 DB, 必须限并发快速失败
//  4. **空值缓存**: 不存在的 key 要用短 TTL 的哨兵占位, 否则每次都穿透到 DB
package cache

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand"
	"sync/atomic"
	"time"

	"github.com/redis/go-redis/v9"

	"multi-cache-demo/internal/localcache"
	"multi-cache-demo/internal/singleflight"
)

// nullValue 是空结果的哨兵。
//
// 用一个不可能与真实业务 JSON 冲突的字节串占位, 让「查无此数据」这个事实
// 也能被缓存住 —— 这是防缓存穿透最简单有效的手段。
var nullValue = []byte("__null__")

// isNull 判断缓存值是否是空哨兵。
func isNull(b []byte) bool { return string(b) == string(nullValue) }

// Loader 是回源数据源(DB)的抽象, 数据不存在时必须返回 ErrNotFound。
type Loader interface {
	Load(ctx context.Context, key string) ([]byte, error)
}

// Options 是多级缓存的参数。
type Options struct {
	// NodeID 用于标识实例, 会写进广播消息, 便于跳过自己发出的失效
	NodeID string
	// L1TTL 是本地缓存过期时间, 决定了层间不一致窗口的下界。
	// 它应当比 L2TTL 小一到两个数量级, 两层用同一个 TTL 是典型的配置错误。
	L1TTL time.Duration
	// L2TTL 是 Redis 缓存过期时间
	L2TTL time.Duration
	// L2TTLJitter 是 L2 TTL 的随机抖动上限, 避免批量 key 同时过期引发雪崩
	L2TTLJitter time.Duration
	// NullTTL 是空值哨兵的过期时间, 必须远小于 L2TTL:
	// 数据后来被创建出来时, 不该让用户等一个完整的缓存周期才看到
	NullTTL time.Duration
	// LoadTimeout 是单次回源的超时时间
	LoadTimeout time.Duration
	// DegradeMaxConcurrency 是 L2 故障降级期间允许的最大并发回源数
	DegradeMaxConcurrency int
	// L1Enabled 为 false 时退化成「只有 Redis」的单层缓存, 便于做对照实验
	L1Enabled bool
	// BroadcastEnabled 为 false 时不广播失效, 用来直观观察「只靠 TTL 收敛」有多慢
	BroadcastEnabled bool
}

// validate 校验参数。
func (o *Options) validate() error {
	if o.NodeID == "" {
		return errors.New("cache.nodeID 不能为空")
	}
	if o.L1TTL <= 0 {
		return fmt.Errorf("cache.l1TTL 必须大于 0, 当前 %s", o.L1TTL)
	}
	if o.L2TTL <= 0 {
		return fmt.Errorf("cache.l2TTL 必须大于 0, 当前 %s", o.L2TTL)
	}
	if o.L1TTL >= o.L2TTL {
		return fmt.Errorf("cache.l1TTL(%s) 必须显著小于 l2TTL(%s): 两层同 TTL 会把不一致窗口放大到 L2 的量级", o.L1TTL, o.L2TTL)
	}
	if o.L2TTLJitter < 0 {
		return errors.New("cache.l2TTLJitter 不能为负")
	}
	if o.NullTTL <= 0 {
		return fmt.Errorf("cache.nullTTL 必须大于 0, 当前 %s", o.NullTTL)
	}
	if o.NullTTL > o.L2TTL {
		return fmt.Errorf("cache.nullTTL(%s) 不应大于 l2TTL(%s)", o.NullTTL, o.L2TTL)
	}
	if o.LoadTimeout <= 0 {
		return fmt.Errorf("cache.loadTimeout 必须大于 0, 当前 %s", o.LoadTimeout)
	}
	if o.DegradeMaxConcurrency <= 0 {
		return fmt.Errorf("cache.degradeMaxConcurrency 必须大于 0: L2 故障时不限流会直接打穿 DB")
	}
	return nil
}

// counters 是运行时计数器。
type counters struct {
	l1Hit          atomic.Int64
	l2Hit          atomic.Int64
	dbLoad         atomic.Int64
	nullHit        atomic.Int64
	degrade        atomic.Int64
	degradeReject  atomic.Int64
	fillDropped    atomic.Int64
	invalidateSent atomic.Int64
	invalidateRecv atomic.Int64
	broadcastLagMs atomic.Int64
}

// MultiCache 是多级缓存的核心实现。
type MultiCache struct {
	l1     *localcache.Cache
	tomb   *localcache.Tombstone
	rdb    redis.UniversalClient
	loader Loader
	bc     Broadcaster
	sf     *singleflight.Group
	logger *slog.Logger

	opt        Options
	l1Enabled  atomic.Bool
	bcEnabled  atomic.Bool
	degradeSem chan struct{}
	cnt        counters
}

// New 创建多级缓存。
//
// 完整流程:
//  1. 校验依赖与参数
//  2. 初始化 L1 本地缓存与墓碑(由调用方传入, 便于共享统计与 janitor)
//  3. 初始化降级信号量
func New(l1 *localcache.Cache, tomb *localcache.Tombstone, rdb redis.UniversalClient, loader Loader, bc Broadcaster, opt Options, logger *slog.Logger) (*MultiCache, error) {
	if l1 == nil {
		return nil, errors.New("本地缓存不能为空")
	}
	if tomb == nil {
		return nil, errors.New("墓碑记录器不能为空")
	}
	if rdb == nil {
		return nil, errors.New("redis 客户端不能为空")
	}
	if loader == nil {
		return nil, errors.New("回源数据源不能为空")
	}
	if err := opt.validate(); err != nil {
		return nil, err
	}
	if logger == nil {
		logger = slog.Default()
	}

	c := &MultiCache{
		l1:         l1,
		tomb:       tomb,
		rdb:        rdb,
		loader:     loader,
		bc:         bc,
		sf:         &singleflight.Group{},
		logger:     logger,
		opt:        opt,
		degradeSem: make(chan struct{}, opt.DegradeMaxConcurrency),
	}
	c.l1Enabled.Store(opt.L1Enabled)
	c.bcEnabled.Store(opt.BroadcastEnabled && bc != nil)
	return c, nil
}

// Get 读取一个 key。
//
// 完整流程:
//  1. 查 L1, 命中直接返回(空哨兵转成 ErrNotFound)
//  2. L1 未命中, 记录本次回源的**开始时间**(墓碑判定要用)
//  3. 用 singleflight 合并同 key 的并发回源
//  4. 回源内部依次尝试 L2 与 DB, 并逐层回填
func (c *MultiCache) Get(ctx context.Context, key string) ([]byte, error) {
	if key == "" {
		return nil, errors.New("缓存 key 不能为空")
	}

	// 步骤 1: L1
	if c.l1Enabled.Load() {
		if v, ok := c.l1.Get(key); ok {
			c.cnt.l1Hit.Add(1)
			if isNull(v) {
				c.cnt.nullHit.Add(1)
				return nil, ErrNotFound
			}
			return v, nil
		}
	}

	// 步骤 2: 回源票据必须在真正发起回源之前取, 它是后面墓碑判定的依据
	readTicket := c.tomb.Ticket()

	// 步骤 3: 合并并发回源
	//
	// 这里用 context.WithoutCancel 切断与首个调用者的取消关系: 否则第一个请求
	// 超时取消后, 挂在它身上的其他请求会跟着一起失败 —— 这是 singleflight
	// 用在缓存回源上最常见的坑。
	v, err, _ := c.sf.Do(key, func() (any, error) {
		loadCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), c.opt.LoadTimeout)
		defer cancel()
		return c.loadAndFill(loadCtx, key, readTicket)
	})
	if err != nil {
		return nil, err
	}
	b, ok := v.([]byte)
	if !ok {
		return nil, errors.New("回源结果类型异常")
	}
	if isNull(b) {
		c.cnt.nullHit.Add(1)
		return nil, ErrNotFound
	}
	return b, nil
}

// loadAndFill 依次尝试 L2 与 DB, 并把结果逐层回填。
//
// 完整流程:
//  1. 读 L2, 命中则只回填 L1 后返回
//  2. L2 报错(非 key 不存在) -> 走降级路径, 限并发直连 DB
//  3. L2 未命中 -> 回源 DB
//  4. DB 说数据不存在 -> 写短 TTL 空值哨兵, 防穿透
//  5. DB 返回数据 -> 带抖动写 L2, 再写 L1
func (c *MultiCache) loadAndFill(ctx context.Context, key string, readTicket uint64) ([]byte, error) {
	// 步骤 1 与 2
	raw, err := c.rdb.Get(ctx, key).Bytes()
	switch {
	case err == nil:
		c.cnt.l2Hit.Add(1)
		c.fillL1(key, raw, readTicket)
		return raw, nil
	case errors.Is(err, redis.Nil):
		// L2 未命中, 继续往下回源
	default:
		c.cnt.degrade.Add(1)
		c.logger.Warn("L2 不可用, 转入降级回源",
			slog.String("key", key), slog.String("err", err.Error()))
		return c.loadDegraded(ctx, key, readTicket)
	}

	// 步骤 3
	val, err := c.loader.Load(ctx, key)
	c.cnt.dbLoad.Add(1)

	// 步骤 4
	if errors.Is(err, ErrNotFound) {
		c.fill(ctx, key, nullValue, c.opt.NullTTL, readTicket)
		return nullValue, nil
	}
	if err != nil {
		return nil, err
	}

	// 步骤 5
	c.fill(ctx, key, val, c.l2TTL(), readTicket)
	return val, nil
}

// loadDegraded 是 L2 故障时的降级回源, 用信号量限制打到 DB 的并发。
//
// 拿不到额度时直接返回 ErrDegradeBusy 而不是排队等待: 排队只会把请求堆在
// 本进程里, 最后一起超时, 既救不了 DB 也拖垮了自己。
func (c *MultiCache) loadDegraded(ctx context.Context, key string, readTicket uint64) ([]byte, error) {
	select {
	case c.degradeSem <- struct{}{}:
		defer func() { <-c.degradeSem }()
	default:
		c.cnt.degradeReject.Add(1)
		return nil, ErrDegradeBusy
	}

	val, err := c.loader.Load(ctx, key)
	c.cnt.dbLoad.Add(1)
	if errors.Is(err, ErrNotFound) {
		// L2 已经不可用, 只回填 L1
		c.fillL1(key, nullValue, readTicket)
		return nullValue, nil
	}
	if err != nil {
		return nil, err
	}
	c.fillL1(key, val, readTicket)
	return val, nil
}

// fill 同时回填 L2 与 L1。
func (c *MultiCache) fill(ctx context.Context, key string, val []byte, l2ttl time.Duration, readTicket uint64) {
	if c.dropByTombstone(key, readTicket) {
		return
	}
	if err := c.rdb.Set(ctx, key, val, l2ttl).Err(); err != nil {
		// 回填失败不影响本次结果, 只是下次还要回源
		c.logger.Warn("回填 L2 失败", slog.String("key", key), slog.String("err", err.Error()))
	}
	if c.l1Enabled.Load() {
		c.l1.Set(key, val, c.opt.L1TTL)
	}
}

// fillL1 只回填本地缓存(值来自 L2 或降级路径时使用)。
func (c *MultiCache) fillL1(key string, val []byte, readTicket uint64) {
	if !c.l1Enabled.Load() {
		return
	}
	if c.dropByTombstone(key, readTicket) {
		return
	}
	c.l1.Set(key, val, c.opt.L1TTL)
}

// dropByTombstone 判断本次回填是否因墓碑而丢弃。
func (c *MultiCache) dropByTombstone(key string, readTicket uint64) bool {
	if !c.tomb.ShouldDropFill(key, readTicket) {
		return false
	}
	c.cnt.fillDropped.Add(1)
	c.logger.Info("回填被墓碑拦截, 丢弃可能已过期的值", slog.String("key", key))
	return true
}

// l2TTL 返回带随机抖动的 L2 过期时间。
func (c *MultiCache) l2TTL() time.Duration {
	if c.opt.L2TTLJitter <= 0 {
		return c.opt.L2TTL
	}
	return c.opt.L2TTL + time.Duration(rand.Int63n(int64(c.opt.L2TTLJitter)))
}

// Invalidate 失效一个 key(调用方应当已经完成 DB 写入)。
//
// 完整流程:
//  1. 先打墓碑, 再删缓存 —— 顺序反过来会漏掉「删除瞬间正在回填」的请求
//  2. 删本实例的 L1
//  3. 删 L2
//  4. 广播失效, 让其他实例删掉各自的 L1
//
// 这里只删不更新: 写写并发下「写 DB」与「更新缓存」的顺序可能倒挂, 用更新的方式
// 会在缓存里留下旧值; 而删除天然幂等, 重复执行没有副作用。
func (c *MultiCache) Invalidate(ctx context.Context, key string) error {
	if key == "" {
		return errors.New("缓存 key 不能为空")
	}

	// 步骤 1 与 2
	c.tomb.Mark(key)
	c.l1.Del(key)

	// 步骤 3: 删除失败要往上抛, 由调用方决定重试或投递补偿任务
	delErr := c.rdb.Del(ctx, key).Err()
	if delErr != nil {
		c.logger.Error("删除 L2 缓存失败, 需要补偿重试",
			slog.String("key", key), slog.String("err", delErr.Error()))
	}

	// 步骤 4: 广播失败只记日志 —— 广播是加速手段, 真正的兜底是 TTL
	if c.bcEnabled.Load() && c.bc != nil {
		msg := InvalidateMsg{Key: key, From: c.opt.NodeID, At: time.Now().UnixMilli()}
		if err := c.bc.Publish(ctx, msg); err != nil {
			c.logger.Warn("广播失效消息失败, 其他实例只能等 L1 TTL 到期",
				slog.String("key", key), slog.String("err", err.Error()))
		} else {
			c.cnt.invalidateSent.Add(1)
		}
	}

	if delErr != nil {
		return fmt.Errorf("删除 L2 缓存失败: %w", delErr)
	}
	return nil
}

// StartInvalidateSubscriber 订阅失效广播。
//
// 收到消息后同样是「先打墓碑再删 L1」: 本实例此刻可能正有一个慢回源在路上,
// 墓碑能保证它回来时不会把旧值写进来。
func (c *MultiCache) StartInvalidateSubscriber(ctx context.Context) error {
	if c.bc == nil {
		return nil
	}
	return c.bc.Subscribe(ctx, func(msg InvalidateMsg) {
		c.cnt.invalidateRecv.Add(1)
		if msg.At > 0 {
			c.cnt.broadcastLagMs.Store(time.Now().UnixMilli() - msg.At)
		}
		if msg.From == c.opt.NodeID {
			// 自己发的消息, 本地在发布前已经处理过
			return
		}
		c.tomb.Mark(msg.Key)
		c.l1.Del(msg.Key)
	})
}

// SetL1Enabled 运行时开关 L1, 关闭时顺带清空, 便于做「有无本地缓存」的对照实验。
func (c *MultiCache) SetL1Enabled(enabled bool) {
	c.l1Enabled.Store(enabled)
	if !enabled {
		c.l1.Purge()
	}
}

// SetBroadcastEnabled 运行时开关失效广播。
//
// 关掉之后其他实例只能靠 L1 TTL 被动收敛, 是观察「广播到底省了多少不一致时间」
// 最直观的方式。
func (c *MultiCache) SetBroadcastEnabled(enabled bool) {
	c.bcEnabled.Store(enabled && c.bc != nil)
}

// PurgeL1 清空本地缓存。
func (c *MultiCache) PurgeL1() { c.l1.Purge() }

// Stats 是对外暴露的分层统计。
type Stats struct {
	NodeID string `json:"nodeID"`

	L1Enabled        bool `json:"l1Enabled"`
	BroadcastEnabled bool `json:"broadcastEnabled"`

	L1Hit  int64 `json:"l1Hit"`
	L2Hit  int64 `json:"l2Hit"`
	DBLoad int64 `json:"dbLoad"`

	// L1HitRate 是 L1 命中数占总读取数的比例, 低于 30% 时应当考虑这层是否值得存在
	L1HitRate float64 `json:"l1HitRate"`
	// CacheHitRate 是 L1 + L2 的整体命中率, 它决定了 DB 实际承受的读压力
	CacheHitRate float64 `json:"cacheHitRate"`

	NullHit            int64 `json:"nullHit"`            // 命中空值哨兵的次数(防穿透生效的次数)
	SingleflightMerged int64 `json:"singleflightMerged"` // 被合并掉的并发回源次数
	Degrade            int64 `json:"degrade"`            // L2 故障降级次数
	DegradeReject      int64 `json:"degradeReject"`      // 降级期间被限流拒绝的次数
	FillDropped        int64 `json:"fillDropped"`        // 被墓碑拦下的回填次数
	InvalidateSent     int64 `json:"invalidateSent"`
	InvalidateRecv     int64 `json:"invalidateRecv"`
	BroadcastLagMs     int64 `json:"broadcastLagMs"` // 最近一条失效广播的端到端延迟

	Local     localcache.Stats `json:"local"`
	Tombstone int              `json:"tombstone"`
}

// Stats 返回分层统计快照。
//
// 「分层统计命中率」是多级缓存最重要的可观测项: 只看总命中率的话,
// 出现数据不一致投诉时根本判断不出旧值来自哪一层。
func (c *MultiCache) Stats() Stats {
	l1, l2, db := c.cnt.l1Hit.Load(), c.cnt.l2Hit.Load(), c.cnt.dbLoad.Load()
	total := l1 + l2 + db
	var l1Rate, cacheRate float64
	if total > 0 {
		l1Rate = float64(l1) / float64(total)
		cacheRate = float64(l1+l2) / float64(total)
	}
	return Stats{
		NodeID:             c.opt.NodeID,
		L1Enabled:          c.l1Enabled.Load(),
		BroadcastEnabled:   c.bcEnabled.Load(),
		L1Hit:              l1,
		L2Hit:              l2,
		DBLoad:             db,
		L1HitRate:          l1Rate,
		CacheHitRate:       cacheRate,
		NullHit:            c.cnt.nullHit.Load(),
		SingleflightMerged: c.sf.Merged(),
		Degrade:            c.cnt.degrade.Load(),
		DegradeReject:      c.cnt.degradeReject.Load(),
		FillDropped:        c.cnt.fillDropped.Load(),
		InvalidateSent:     c.cnt.invalidateSent.Load(),
		InvalidateRecv:     c.cnt.invalidateRecv.Load(),
		BroadcastLagMs:     c.cnt.broadcastLagMs.Load(),
		Local:              c.l1.Stats(),
		Tombstone:          c.tomb.Len(),
	}
}
