package cache

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
)

// LayerView 是某一层缓存对某个 key 的当前状态。
type LayerView struct {
	Exists bool   `json:"exists"`
	Null   bool   `json:"null,omitempty"` // 是否是空值哨兵
	TTL    string `json:"ttl,omitempty"`
	Value  string `json:"value,omitempty"`
	Error  string `json:"error,omitempty"`
}

// InspectResult 是分层排查结果。
type InspectResult struct {
	Key            string    `json:"key"`
	NodeID         string    `json:"nodeID"`
	L1             LayerView `json:"l1"`
	L2             LayerView `json:"l2"`
	DB             LayerView `json:"db"`
	TombstoneAgeMs *int64    `json:"tombstoneAgeMs,omitempty"`
	Consistent     bool      `json:"consistent"`
	Note           string    `json:"note,omitempty"`
}

// Inspect 返回一个 key 在各层的当前值与剩余 TTL。
//
// 完整流程:
//  1. Peek L1(不影响 LRU 顺序, 也不计入命中统计)
//  2. 读 L2 的值与剩余 TTL
//  3. 直连数据源读当前真值
//  4. 比对三层是否一致, 并附上墓碑状态
//
// 这个接口看起来很朴素, 但在排查「用户说数据没更新」这类问题时效率天差地别:
// 没有它就只能靠猜是哪一层留了旧值, 有了它一眼就能定位。
// 注意它会绕过缓存直连 DB, 生产环境必须做好鉴权并限流。
func (c *MultiCache) Inspect(ctx context.Context, key string) InspectResult {
	res := InspectResult{Key: key, NodeID: c.opt.NodeID}

	// 步骤 1: L1
	if v, ttl, ok := c.l1.Peek(key); ok {
		res.L1 = LayerView{Exists: true, Null: isNull(v), TTL: ttl.Truncate(time.Millisecond).String(), Value: string(v)}
	}

	// 步骤 2: L2
	raw, err := c.rdb.Get(ctx, key).Bytes()
	switch {
	case err == nil:
		view := LayerView{Exists: true, Null: isNull(raw), Value: string(raw)}
		if ttl, terr := c.rdb.TTL(ctx, key).Result(); terr == nil {
			view.TTL = ttl.Truncate(time.Millisecond).String()
		}
		res.L2 = view
	case errors.Is(err, redis.Nil):
		// 不存在, 保持零值
	default:
		res.L2 = LayerView{Error: err.Error()}
	}

	// 步骤 3: DB
	dbVal, err := c.loader.Load(ctx, key)
	switch {
	case err == nil:
		res.DB = LayerView{Exists: true, Value: string(dbVal)}
	case errors.Is(err, ErrNotFound):
		// 不存在, 保持零值
	default:
		res.DB = LayerView{Error: err.Error()}
	}

	// 步骤 4: 墓碑与一致性判定
	if at, ok := c.tomb.MarkedAt(key); ok {
		age := time.Since(at).Milliseconds()
		res.TombstoneAgeMs = &age
	}
	res.Consistent, res.Note = compareLayers(res)
	return res
}

// compareLayers 比对各层与数据源的差异, 返回是否一致以及说明。
//
// 判定规则: 只要某一层存在缓存值, 它就必须与 DB 当前值相同(空哨兵对应 DB 不存在)。
// 缓存缺失不算不一致 —— 那只是还没回填。
func compareLayers(r InspectResult) (bool, string) {
	if r.L2.Error != "" || r.DB.Error != "" {
		return false, "存在读取错误, 无法判定一致性"
	}
	want := ""
	if r.DB.Exists {
		want = r.DB.Value
	}

	check := func(layer string, v LayerView) string {
		if !v.Exists {
			return ""
		}
		if v.Null {
			if r.DB.Exists {
				return layer + " 缓存了空值哨兵, 但数据在 DB 中已存在"
			}
			return ""
		}
		if !r.DB.Exists {
			return layer + " 有缓存值, 但数据在 DB 中已不存在"
		}
		if v.Value != want {
			return layer + " 与 DB 不一致(旧值)"
		}
		return ""
	}

	// 两层都要报: 只报第一层会让人以为「删掉 L1 就好了」, 而慢回源那类问题
	// 往往是两层同时被写脏, L2 上的旧值还会驻留一整个 TTL。
	var notes []string
	if note := check("L1", r.L1); note != "" {
		notes = append(notes, note)
	}
	if note := check("L2", r.L2); note != "" {
		notes = append(notes, note)
	}
	if len(notes) > 0 {
		return false, strings.Join(notes, "; ")
	}
	return true, ""
}
