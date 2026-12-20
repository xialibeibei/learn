// Package model 定义 demo 用到的领域对象。
package model

import "time"

// Product 商品。
//
// 刻意选「商品基础信息」这种读多写少、可以容忍秒级旧值的数据做演示 ——
// 它正是文档里判定「适合放 L1 本地缓存」的典型；而库存、余额这类需要原子判断的
// 数据不在此列，缓存里读到的值不能用来做扣减决策。
type Product struct {
	ID         int64     `json:"id"`
	Name       string    `json:"name"`
	PriceCents int64     `json:"priceCents"`
	Version    int64     `json:"version"`
	UpdatedAt  time.Time `json:"updatedAt"`
}
