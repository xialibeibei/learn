package store

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"im-demo/internal/model"
)

// scanCols 是收件箱与消息体联查的固定字段列表。
const scanCols = `i.seq, i.delivered,
	m.msg_id, m.conversation_id, m.sender_id, m.receiver_id, m.client_msg_id,
	m.msg_type, m.content, m.status, m.created_at`

// Sync 拉取用户 seq 大于 lastSeq 的增量消息, 按 seq 升序。
//
// 对应文档 short-video-platform.md:
//   - §2.1「先把不丢拆开」的结论: 可靠性不能押在推送上, 补偿拉取才是根本
//   - §2.2 完整时序图最后那一段 「③ 拉增量: sync(last_seq)」
//   - §2.4「③ 服务端 -> 接收方」最后一条: 长连接断开时不删存量消息, 一切靠 sync 补齐
//
// 这个方法才是「消息不丢」的真正保障。
// 推送会丢、长连接会断、客户端会在渲染前崩溃, 但只要每次上线、每次网络恢复、
// 每次切回前台都拿本地最大 seq 来这里拉一次, 中间漏掉的就一定会被补回来。
//
// 返回的 hasMore 为 true 时客户端要接着拉: 离线三天的用户增量可能上万条,
// 一次全返回会同时压垮服务端内存和客户端解析。
func (s *Store) Sync(ctx context.Context, userID, lastSeq, limit int64) (items []*model.SyncItem, hasMore bool, err error) {
	if limit <= 0 {
		return nil, false, fmt.Errorf("limit 必须大于 0, 当前 %d", limit)
	}

	q := `SELECT ` + scanCols + `
	      FROM t_im_inbox i JOIN t_im_message m ON m.msg_id = i.msg_id
	      WHERE i.user_id = ? AND i.seq > ?
	      ORDER BY i.seq ASC LIMIT ?`

	// 多取一条用来判断还有没有下一页, 省掉一次 count 查询
	rows, err := s.db.QueryContext(ctx, q, userID, lastSeq, limit+1)
	if err != nil {
		return nil, false, fmt.Errorf("增量同步查询失败: %w", err)
	}
	defer func() { _ = rows.Close() }()

	items = make([]*model.SyncItem, 0, limit)
	for rows.Next() {
		item, err := scanSyncItem(rows)
		if err != nil {
			return nil, false, err
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, false, fmt.Errorf("遍历增量结果集失败: %w", err)
	}

	if int64(len(items)) > limit {
		return items[:limit], true, nil
	}
	return items, false, nil
}

// MaxSeq 返回用户收件箱当前的最大 seq。
//
// 服务于文档 §2.5「空洞检测」: 客户端靠「本地水位 + 1 != 收到的 seq」发现漏消息,
// 而刚上线时本地水位无从比对, 所以建连的 hello 事件要先把这个值告诉它。
//
// 长连接建立时先把它告诉客户端, 客户端一比对本地水位就知道自己落后了多少,
// 该不该立刻发起一次 sync。没有这个值的话, 客户端只能盲目地每次上线全量对齐。
func (s *Store) MaxSeq(ctx context.Context, userID int64) (int64, error) {
	var seq sql.NullInt64
	err := s.db.QueryRowContext(ctx,
		`SELECT MAX(seq) FROM t_im_inbox WHERE user_id = ?`, userID).Scan(&seq)
	if err != nil {
		return 0, fmt.Errorf("查询用户 %d 的最大 seq 失败: %w", userID, err)
	}
	if !seq.Valid {
		return 0, nil
	}
	return seq.Int64, nil
}

// MarkDelivered 处理 Delivery ACK, 把指定 seq 标记为已送达。
//
// 对应文档 §2.4「③ 服务端 -> 接收方」第一条里的「推送后等 Delivery ACK」,
// 以及 §2.6 第二行「客户端收到重复推送」—— 重复 ACK 和重复推送是同一件事的两面。
//
// 带上 delivered = 0 的条件是刻意的: 重复 ACK 是常态(推送和 sync 必然重叠),
// 加了条件后 affected 才准确反映「这次真正推进了几条」, 便于观察。
func (s *Store) MarkDelivered(ctx context.Context, userID int64, seqs []int64) (int64, error) {
	if len(seqs) == 0 {
		return 0, nil
	}

	q := fmt.Sprintf(
		`UPDATE t_im_inbox SET delivered = 1
		 WHERE user_id = ? AND delivered = 0 AND seq IN (%s)`, placeholders(len(seqs)))

	args := make([]any, 0, len(seqs)+1)
	args = append(args, userID)
	for _, seq := range seqs {
		args = append(args, seq)
	}

	res, err := s.db.ExecContext(ctx, q, args...)
	if err != nil {
		return 0, fmt.Errorf("标记用户 %d 的消息已送达失败: %w", userID, err)
	}
	return res.RowsAffected()
}

// PendingPush 是一条等待重推的消息。
type PendingPush struct {
	UserID    int64
	Seq       int64
	PushCount int
	Message   *model.Message
}

// ListPendingPush 捞出需要重推的消息。
//
// 对应文档 §2.4「③ 服务端 -> 接收方」的第一条:
// 「推送后等 Delivery ACK, 超时未收到则重推(有限次), 仍失败就等对方主动拉」。
// 三个筛选条件正好是这句话的三个限定词: 未收到 ACK、有限次、超时。
//
// 筛选条件对应三种失败:
//   - delivered = 0            推出去了但没等到 Delivery ACK, 或者压根没推出去
//   - push_count < maxPush     推了几次都没回音, 不再无休止地推
//   - last_push_at 早于截止时间 给客户端留出回 ACK 的时间, 不然刚推完就重推
//
// last_push_at 为 NULL 表示从没推过(投递时对方不在线), MySQL 升序排列时
// NULL 排在最前, 正好优先处理这批。
//
// 超过 maxPush 之后消息**不会被删掉**, 只是不再主动推。它安静地躺在收件箱里,
// 等客户端下次 sync 时被捞走 —— 这才是不丢消息的底线。
func (s *Store) ListPendingPush(ctx context.Context, before time.Time, maxPush int, limit int64) ([]*PendingPush, error) {
	if limit <= 0 {
		return nil, fmt.Errorf("limit 必须大于 0, 当前 %d", limit)
	}

	q := `SELECT i.user_id, i.push_count, ` + scanCols + `
	      FROM t_im_inbox i JOIN t_im_message m ON m.msg_id = i.msg_id
	      WHERE i.delivered = 0 AND i.push_count < ?
	        AND (i.last_push_at IS NULL OR i.last_push_at < ?)
	      ORDER BY i.last_push_at ASC
	      LIMIT ?`

	rows, err := s.db.QueryContext(ctx, q, maxPush, before, limit)
	if err != nil {
		return nil, fmt.Errorf("查询待重推消息失败: %w", err)
	}
	defer func() { _ = rows.Close() }()

	list := make([]*PendingPush, 0, limit)
	for rows.Next() {
		var p PendingPush
		var item model.SyncItem
		var m model.Message
		var delivered int
		if err := rows.Scan(&p.UserID, &p.PushCount,
			&item.Seq, &delivered,
			&m.MsgID, &m.ConversationID, &m.SenderID, &m.ReceiverID, &m.ClientMsgID,
			&m.MsgType, &m.Content, &m.Status, &m.CreatedAt); err != nil {
			return nil, fmt.Errorf("扫描待重推消息失败: %w", err)
		}
		p.Seq = item.Seq
		p.Message = &m
		list = append(list, &p)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("遍历待重推结果集失败: %w", err)
	}
	return list, nil
}

// InboxKey 定位收件箱里的一行。
type InboxKey struct {
	UserID int64
	Seq    int64
}

// MarkPushed 累加推送次数并刷新推送时间。
//
// 只在推送**真正发出去**之后才调用。对方不在线时不累加次数, 否则一个离线三天
// 的用户会在三次扫描内就把重推次数耗光, 等他上线时反而不会收到主动推送了。
func (s *Store) MarkPushed(ctx context.Context, keys []InboxKey) error {
	if len(keys) == 0 {
		return nil
	}

	// (user_id, seq) 是主键, 用行构造器 IN 可以一条 SQL 打完一批
	pairs := make([]byte, 0, 6*len(keys))
	args := make([]any, 0, 2*len(keys))
	for i, k := range keys {
		if i > 0 {
			pairs = append(pairs, ',')
		}
		pairs = append(pairs, "(?,?)"...)
		args = append(args, k.UserID, k.Seq)
	}

	q := fmt.Sprintf(
		`UPDATE t_im_inbox SET push_count = push_count + 1, last_push_at = NOW(3)
		 WHERE (user_id, seq) IN (%s)`, pairs)
	if _, err := s.db.ExecContext(ctx, q, args...); err != nil {
		return fmt.Errorf("更新推送次数失败: %w", err)
	}
	return nil
}

// UndeliveredCount 统计某个用户还有多少条未送达, 供 demo 观察用。
func (s *Store) UndeliveredCount(ctx context.Context, userID int64) (int64, error) {
	var n int64
	err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM t_im_inbox WHERE user_id = ? AND delivered = 0`, userID).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("统计用户 %d 未送达消息失败: %w", userID, err)
	}
	return n, nil
}

// scanSyncItem 扫描一行 收件箱 + 消息体 的联查结果。
func scanSyncItem(rows *sql.Rows) (*model.SyncItem, error) {
	var item model.SyncItem
	var m model.Message
	var delivered int
	if err := rows.Scan(&item.Seq, &delivered,
		&m.MsgID, &m.ConversationID, &m.SenderID, &m.ReceiverID, &m.ClientMsgID,
		&m.MsgType, &m.Content, &m.Status, &m.CreatedAt); err != nil {
		return nil, fmt.Errorf("扫描消息行失败: %w", err)
	}
	item.Delivered = delivered == 1
	item.Message = &m
	return &item, nil
}
