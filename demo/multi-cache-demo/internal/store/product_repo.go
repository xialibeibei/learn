// Package store 负责数据库访问。
package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"multi-cache-demo/internal/model"
)

// ErrNotFound 表示记录不存在。
var ErrNotFound = errors.New("记录不存在")

// ProductRepo 是商品表的仓储。
type ProductRepo struct {
	db *sql.DB
	// extraLatency 是人为注入的查询延迟, 仅用于演示。
	//
	// 「回填覆盖」那个时序坑之所以在生产上偶发难复现, 就是因为它需要一次**慢回源**;
	// 把这个旋钮调到几百毫秒, 就能稳定复现出来, 进而验证墓碑确实拦住了它。
	//
	// 延迟必须注入在**读到行之后**: 一条真正的慢查询是「在 T0 读到当时的数据、
	// 在 T0+N 才把结果返回给调用方」, 旧值正是这样被带出来的。若把 sleep 放在
	// 查询之前, 查询实际发生在 T0+N, 读到的必然是最新数据, 那个时序坑根本造不出来。
	extraLatency time.Duration
}

// NewProductRepo 创建商品仓储。
func NewProductRepo(db *sql.DB, extraLatency time.Duration) (*ProductRepo, error) {
	if db == nil {
		return nil, errors.New("数据库连接不能为空")
	}
	if extraLatency < 0 {
		return nil, fmt.Errorf("模拟延迟不能为负, 当前 %s", extraLatency)
	}
	return &ProductRepo{db: db, extraLatency: extraLatency}, nil
}

// GetByID 按主键查询商品, 不存在时返回 ErrNotFound。
func (r *ProductRepo) GetByID(ctx context.Context, id int64) (*model.Product, error) {
	if id <= 0 {
		return nil, fmt.Errorf("商品 id 非法: %d", id)
	}

	const q = `SELECT id, name, price_cents, version, updated_at FROM products WHERE id = ?`
	var p model.Product
	err := r.db.QueryRowContext(ctx, q, id).Scan(&p.ID, &p.Name, &p.PriceCents, &p.Version, &p.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("查询商品 %d 失败: %w", id, err)
	}

	// 注意顺序: 先取到行再延迟, 这样返回的才是「查询开始那一刻」的数据
	if err := r.sleep(ctx); err != nil {
		return nil, err
	}
	return &p, nil
}

// Update 更新商品名称与价格, 并把版本号加一。
//
// 版本号在 demo 里的作用是让「读到的到底是第几版」一眼可见, 排查层间不一致时
// 比对版本号远比比对内容直观。
func (r *ProductRepo) Update(ctx context.Context, id int64, name string, priceCents int64) error {
	if id <= 0 {
		return fmt.Errorf("商品 id 非法: %d", id)
	}
	if name == "" {
		return errors.New("商品名称不能为空")
	}
	if priceCents < 0 {
		return fmt.Errorf("商品价格不能为负, 当前 %d", priceCents)
	}

	const q = `UPDATE products SET name = ?, price_cents = ?, version = version + 1 WHERE id = ?`
	res, err := r.db.ExecContext(ctx, q, name, priceCents, id)
	if err != nil {
		return fmt.Errorf("更新商品 %d 失败: %w", id, err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("获取更新影响行数失败: %w", err)
	}
	if affected == 0 {
		// 名称与价格都没变时 affected 也会是 0, 这里再确认一次记录是否存在,
		// 避免把「值没变」误报成「商品不存在」
		if _, gerr := r.GetByID(ctx, id); gerr != nil {
			return gerr
		}
	}
	return nil
}

// sleep 注入模拟延迟, 期间支持 ctx 取消。
func (r *ProductRepo) sleep(ctx context.Context) error {
	if r.extraLatency <= 0 {
		return nil
	}
	t := time.NewTimer(r.extraLatency)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
