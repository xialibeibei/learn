// Package store 是私信 demo 的存储层。
//
// 分工非常明确:
//   - MySQL 存一切「丢了就找不回来」的东西: 消息体、收件箱索引、seq 水位、已读位点
//   - Redis 只存长连接路由表, 一份丢了也能自愈的软状态
//
// 消息体、收件箱索引、会话位点分属四张表, 但它们必须一起成功或一起失败,
// 所以写入路径集中在 Store 这一个类型上, 由它统一开事务, 而不是拆成
// 四个各自持有 *sql.DB 的 repo —— 那样就没法把它们放进同一个事务了。
package store

import (
	"database/sql"
	"errors"

	mysqldriver "github.com/go-sql-driver/mysql"
)

// mysqlErrDupEntry 是 MySQL 唯一键冲突的错误码。
const mysqlErrDupEntry = 1062

// Store 是 MySQL 存储。
type Store struct {
	db *sql.DB
}

// New 创建存储。
func New(db *sql.DB) (*Store, error) {
	if db == nil {
		return nil, errors.New("数据库连接不能为空")
	}
	return &Store{db: db}, nil
}

// isDuplicate 判断错误是不是唯一键冲突。
//
// 幂等落库靠的就是它: 客户端超时重发时, 唯一键 (sender_id, client_msg_id)
// 会挡下第二次写入, 这里识别出冲突后转而返回第一次的结果, 对客户端表现为成功。
func isDuplicate(err error) bool {
	var me *mysqldriver.MySQLError
	if errors.As(err, &me) {
		return me.Number == mysqlErrDupEntry
	}
	return false
}

// placeholders 生成 "?,?,?" 形式的占位符, 用于 IN 查询。
func placeholders(n int) string {
	if n <= 0 {
		return ""
	}
	buf := make([]byte, 0, 2*n-1)
	for i := 0; i < n; i++ {
		if i > 0 {
			buf = append(buf, ',')
		}
		buf = append(buf, '?')
	}
	return string(buf)
}
