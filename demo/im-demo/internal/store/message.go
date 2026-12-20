package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"im-demo/internal/model"
)

// GetMessage 按 msgId 查一条消息。
func (s *Store) GetMessage(ctx context.Context, msgID int64) (*model.Message, error) {
	const q = `SELECT msg_id, conversation_id, sender_id, receiver_id, client_msg_id,
	                  msg_type, content, status, created_at
	           FROM t_im_message WHERE msg_id = ?`

	var m model.Message
	err := s.db.QueryRowContext(ctx, q, msgID).Scan(
		&m.MsgID, &m.ConversationID, &m.SenderID, &m.ReceiverID, &m.ClientMsgID,
		&m.MsgType, &m.Content, &m.Status, &m.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrMessageNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("查询消息 %d 失败: %w", msgID, err)
	}
	return &m, nil
}

// ListHistory 按会话翻历史消息, 从 cursor 往前倒序取。
//
// 翻页不用 offset 的理由和文档 §1.6 讲关注流翻页时是同一条: 数据是动态的,
// offset 会在新内容插入头部时整体偏移, 翻着翻着就重复或跳过。私信这边更甚,
// 因为收件箱一直在追加。
//
// 翻页游标用的是**我自己收件箱里的 seq**, 不是 msgId 也不是 offset:
//   - offset 在有新消息插入时会整体偏移, 翻着翻着就重复或漏掉
//   - msgId 是全局的, 而每个人能看到的消息范围不同(比如单向删除),
//     用自己的 seq 才能保证「我这一侧的历史」是连续的
//
// cursor 传 0 表示从最新一条开始。
func (s *Store) ListHistory(ctx context.Context, userID int64, conversationID string, cursor, limit int64) ([]*model.SyncItem, error) {
	if limit <= 0 {
		return nil, fmt.Errorf("limit 必须大于 0, 当前 %d", limit)
	}

	q := `SELECT ` + scanCols + `
	      FROM t_im_inbox i JOIN t_im_message m ON m.msg_id = i.msg_id
	      WHERE i.user_id = ? AND i.conversation_id = ?`
	args := []any{userID, conversationID}
	if cursor > 0 {
		q += ` AND i.seq < ?`
		args = append(args, cursor)
	}
	q += ` ORDER BY i.seq DESC LIMIT ?`
	args = append(args, limit)

	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("查询会话 %s 的历史消息失败: %w", conversationID, err)
	}
	defer func() { _ = rows.Close() }()

	items := make([]*model.SyncItem, 0, limit)
	for rows.Next() {
		item, err := scanSyncItem(rows)
		if err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("遍历历史消息结果集失败: %w", err)
	}
	return items, nil
}

// MarkRecalled 把消息标记为已撤回。
//
// 对应文档 §2.10「私信的其他必备能力」表格里的「撤回」一行:
// 「发一条 type=recall 的系统消息, 带被撤回的 msg_id; 原消息标 status=1, 不物理删」。
// 这里只做后半句(标状态), 前半句那条系统消息由 [im.Service.Recall] 接着发。
//
// 只改状态, 不物理删除, 原因有两个:
//  1. 各端可能已经拉到过这条消息, 只有留着这一行, 客户端 sync 时才知道
//     「它被撤回了」, 从而把本地那条也改成撤回态
//  2. 内容审核、纠纷取证都需要原文还在
//
// 带上 sender_id 与 status 的前置条件, 保证只有本人能撤回、且重复撤回不会成功。
func (s *Store) MarkRecalled(ctx context.Context, msgID, operatorID int64) (*model.Message, error) {
	const q = `UPDATE t_im_message SET status = ?
	           WHERE msg_id = ? AND sender_id = ? AND status = ?`

	res, err := s.db.ExecContext(ctx, q, model.MsgStatusRecalled, msgID, operatorID, model.MsgStatusNormal)
	if err != nil {
		return nil, fmt.Errorf("撤回消息 %d 失败: %w", msgID, err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return nil, fmt.Errorf("读取影响行数失败: %w", err)
	}
	if affected == 0 {
		// affected = 0 有三种可能, 得查一下才知道该报哪个错
		m, err := s.GetMessage(ctx, msgID)
		if err != nil {
			return nil, err
		}
		if m.SenderID != operatorID {
			return nil, ErrNotSender
		}
		// 已经是撤回态, 视为幂等成功
		return m, nil
	}
	return s.GetMessage(ctx, msgID)
}
