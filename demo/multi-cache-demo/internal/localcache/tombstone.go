package localcache

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"time"
)

// Tombstone 是「刚刚被失效过」的墓碑记录, 用来抑制慢回源把旧值写回缓存。
//
// 它解决的是多级缓存里最隐蔽的一个时序问题:
//
//	t1: 读请求 miss, 开始回源, 从 DB 读到旧值 V1(慢查询, 耗时 200ms)
//	t2: 写请求更新 DB 为 V2, 删 L2, 广播失效
//	t3: 各实例收到失效消息, 删掉 L1(此时 L1 里本来就没有这个 key)
//	t4: t1 的回源返回, 把 V1 写进 L1 和 L2   <- 旧值复活, 且驻留一整个 TTL
//
// 失效消息到得再快也没用, 因为它到达时旧值**还没被写进来**。
// 解法是给失效动作留一个短暂的墓碑: 回填前比对「本次回源开始时的时钟」与
// 「失效时的时钟」, 失效更晚就说明这次拿到的可能是旧值, 直接丢弃这次回填。
//
// # 为什么用逻辑时钟而不是 time.Now
//
// 这里的判定需要的是**事件先后**, 而不是真实时间。用墙上时钟有个很容易踩的坑:
// Windows 与部分容器环境下 time.Now 的分辨率可能只有毫秒甚至更粗, 「失效」与
// 「紧随其后的读」会落在同一个时间戳上, 判定就会退化成「宁可错杀」, 把大量正常
// 回填也拦掉, 表现为缓存莫名其妙填不进去。
//
// 换成一个单调递增的计数器之后, 先后关系是精确的, 而且比取时间还便宜。
// 墙上时间只用于「墓碑保留多久」这种粗粒度判断。
type Tombstone struct {
	mu     sync.Mutex
	marks  map[string]mark
	window time.Duration

	// clock 是逻辑时钟, 每次失效自增一次
	clock atomic.Uint64
}

// mark 是一条墓碑记录。
type mark struct {
	seq uint64    // 失效时的逻辑时钟
	at  time.Time // 失效时的墙上时间, 只用于判断墓碑是否该被清理
}

// NewTombstone 创建墓碑记录器, window 是墓碑保留时长。
func NewTombstone(window time.Duration) (*Tombstone, error) {
	if window <= 0 {
		return nil, fmt.Errorf("墓碑保留时长必须大于 0, 当前 %s", window)
	}
	return &Tombstone{marks: make(map[string]mark), window: window}, nil
}

// Window 返回墓碑保留时长。
func (t *Tombstone) Window() time.Duration { return t.window }

// Ticket 返回当前逻辑时钟, 读请求应当在**发起回源之前**取一次并一路带下去。
func (t *Tombstone) Ticket() uint64 { return t.clock.Load() }

// Mark 记录一次失效, 返回本次失效的逻辑时钟。
//
// 必须在「删缓存之前」调用: 顺序反过来的话, 删除与打墓碑之间到达的回填会漏网。
func (t *Tombstone) Mark(key string) uint64 {
	seq := t.clock.Add(1)
	t.mu.Lock()
	defer t.mu.Unlock()
	t.marks[key] = mark{seq: seq, at: time.Now()}
	return seq
}

// MarkedAt 返回墓碑时间, 供排查接口展示。
func (t *Tombstone) MarkedAt(key string) (time.Time, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	m, ok := t.marks[key]
	if !ok || time.Since(m.at) > t.window {
		return time.Time{}, false
	}
	return m.at, true
}

// ShouldDropFill 判断一次回填是否应当被丢弃。
//
// ticket 是调用方在发起回源前通过 Ticket 取到的逻辑时钟。
//
// 完整流程:
//  1. 没有墓碑 -> 正常回填
//  2. 墓碑已超出保留窗口 -> 顺手清掉, 正常回填
//  3. 失效的逻辑时钟大于回源开始时的时钟 -> 说明失效发生在回源之后,
//     手里的值可能是旧的, 丢弃这次回填
//
// 第 3 步是保守判断: 被丢弃的回填只会让下一次读多回源一次, 代价远小于
// 让旧值在缓存里驻留一整个 TTL。
func (t *Tombstone) ShouldDropFill(key string, ticket uint64) bool {
	t.mu.Lock()
	defer t.mu.Unlock()

	m, ok := t.marks[key]
	if !ok {
		return false
	}
	if time.Since(m.at) > t.window {
		delete(t.marks, key)
		return false
	}
	return m.seq > ticket
}

// Sweep 清理过期墓碑, 返回清理数量。
func (t *Tombstone) Sweep() int {
	t.mu.Lock()
	defer t.mu.Unlock()

	now := time.Now()
	removed := 0
	for k, m := range t.marks {
		if now.Sub(m.at) > t.window {
			delete(t.marks, k)
			removed++
		}
	}
	return removed
}

// Len 返回当前墓碑数量。
func (t *Tombstone) Len() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.marks)
}

// StartJanitor 起一个后台协程定期清理墓碑, ctx 取消时退出。
func (t *Tombstone) StartJanitor(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		return
	}
	go func() {
		tk := time.NewTicker(interval)
		defer tk.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tk.C:
				t.Sweep()
			}
		}
	}()
}
