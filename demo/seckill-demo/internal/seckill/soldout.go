package seckill

import (
	"sync/atomic"
	"time"
)

// soldOutFlag 是进程内的售罄标记, 对应漏斗架构里最便宜的那一刀。
//
// 库存卖完之后, 后续请求如果还去执行 Redis Lua 脚本, 单个分片一样会被打满。
// 打上标记后, 请求在进程内就直接返回, 连一次网络往返都不用发。
//
// 之所以带 TTL 而不是永久标记, 是因为库存可能被回补(下单失败、超时关单),
// 标记必须能自动失效, 否则会把「其实还有货」误判成售罄, 变成少卖。
//
// 用 atomic 而非互斥锁: 这是秒杀主链路上每个请求都要读的字段, 读多写极少。
type soldOutFlag struct {
	// untilUnixNano 保存标记的过期时间点; 0 表示当前未售罄
	untilUnixNano atomic.Int64
}

// mark 打上售罄标记, 有效期为 ttl。ttl <= 0 时不做任何事。
func (f *soldOutFlag) mark(ttl time.Duration) {
	if ttl <= 0 {
		return
	}
	f.untilUnixNano.Store(time.Now().Add(ttl).UnixNano())
}

// active 返回售罄标记当前是否生效。
func (f *soldOutFlag) active() bool {
	until := f.untilUnixNano.Load()
	if until == 0 {
		return false
	}
	if time.Now().UnixNano() >= until {
		// 已过期, 顺手清理; 用 CAS 避免覆盖掉其他协程刚写入的新标记
		f.untilUnixNano.CompareAndSwap(until, 0)
		return false
	}
	return true
}

// clear 立即清除售罄标记, 库存被回补或活动重置时调用。
func (f *soldOutFlag) clear() {
	f.untilUnixNano.Store(0)
}
