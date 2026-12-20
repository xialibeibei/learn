package cache

import "errors"

var (
	// ErrNotFound 表示数据在数据源中不存在。
	//
	// 它同时是「空值缓存」的触发条件: 回源确认不存在后, 会往缓存里写一个短 TTL 的
	// 空值哨兵, 否则不存在的 key 每次都会穿透到 DB。
	ErrNotFound = errors.New("数据不存在")

	// ErrDegradeBusy 表示 L2 故障降级期间, 回源 DB 的并发额度已满。
	//
	// 这是刻意的快速失败: L2 整体宕机时 L1 只能挡住一部分读, 剩下的全部落到 DB。
	// 如果不限流, DB 会在几秒内被打穿, 故障从「缓存不可用」升级成「全站不可用」。
	ErrDegradeBusy = errors.New("降级回源并发已满, 请稍后重试")
)
