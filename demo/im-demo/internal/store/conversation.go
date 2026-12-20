package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"im-demo/internal/model"
)

// convCols 是会话查询的字段列表。
//
// 对应文档 §2.7「多端同步与已读位点」里那段「未读数要算出来」以及紧跟着的陷阱。
// 文档最初写的就是 lastSeq - readSeq 相减, 是 TestReadSeqAndUnread 跑出错才
// 发现不对、反过来把文档改了 —— 那里现在贴的 COUNT(*) 就是下面这个子查询。
//
// 未读数用相关子查询现算, 而不是相减 lastSeq - readSeq。
// 原因见 [model.Conversation.Unread] 的注释: seq 是按用户分配的, 两个位点之间
// 还夹着其他会话的消息, 相减出来的数字必然偏大。
//
// 这个子查询靠 t_im_inbox 上的 idx_user_conv(user_id, conversation_id, seq)
// 走范围扫描, 只扫本会话未读的那几行, 不会退化成全表。
const convCols = `c.user_id, c.conversation_id, c.peer_id, c.last_msg_id,
	c.last_seq, c.read_seq, c.peer_read_seq, c.updated_at,
	(SELECT COUNT(*) FROM t_im_inbox i
	 WHERE i.user_id = c.user_id AND i.conversation_id = c.conversation_id
	   AND i.seq > c.read_seq) AS unread`

// queryer 抽出 *sql.DB 与 *sql.Tx 的公共部分。
//
// 事务里要查东西时必须用 tx 而不是 s.db: 后者会另外占一条连接, 在连接池被打满
// 的时刻, 持有事务的那条连接正等着一条永远拿不到的新连接, 直接把自己锁死。
type queryer interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// ListConversations 拉会话列表, 按最近活跃倒序。
func (s *Store) ListConversations(ctx context.Context, userID, limit int64) ([]*model.Conversation, error) {
	if limit <= 0 {
		return nil, fmt.Errorf("limit 必须大于 0, 当前 %d", limit)
	}

	q := `SELECT ` + convCols + `
	      FROM t_im_conversation c WHERE c.user_id = ?
	      ORDER BY c.updated_at DESC LIMIT ?`

	rows, err := s.db.QueryContext(ctx, q, userID, limit)
	if err != nil {
		return nil, fmt.Errorf("查询用户 %d 的会话列表失败: %w", userID, err)
	}
	defer func() { _ = rows.Close() }()

	list := make([]*model.Conversation, 0, limit)
	for rows.Next() {
		var c model.Conversation
		if err := rows.Scan(&c.UserID, &c.ConversationID, &c.PeerID,
			&c.LastMsgID, &c.LastSeq, &c.ReadSeq, &c.PeerReadSeq, &c.UpdatedAt, &c.Unread); err != nil {
			return nil, fmt.Errorf("扫描会话行失败: %w", err)
		}
		list = append(list, &c)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("遍历会话结果集失败: %w", err)
	}
	return list, nil
}

// GetConversation 查单个会话。
func (s *Store) GetConversation(ctx context.Context, userID int64, conversationID string) (*model.Conversation, error) {
	return getConversation(ctx, s.db, userID, conversationID)
}

// getConversation 查单个会话, 可以在事务内外复用。
func getConversation(ctx context.Context, q queryer, userID int64, conversationID string) (*model.Conversation, error) {
	query := `SELECT ` + convCols + `
	      FROM t_im_conversation c WHERE c.user_id = ? AND c.conversation_id = ?`

	var c model.Conversation
	err := q.QueryRowContext(ctx, query, userID, conversationID).Scan(
		&c.UserID, &c.ConversationID, &c.PeerID,
		&c.LastMsgID, &c.LastSeq, &c.ReadSeq, &c.PeerReadSeq, &c.UpdatedAt, &c.Unread)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrConversationNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("查询会话 %s 失败: %w", conversationID, err)
	}
	return &c, nil
}

// UpdateReadSeq 处理 Read ACK: 推进我的已读位点, 并同步更新对方的已读回执。
//
// 对应文档 §2.7「多端同步与已读位点」的那张两位点表格:
//   - read_seq(我方)      我已读到哪条, 多端未读数靠它同步
//   - peer_read_seq(对方) 对方已读到哪条, 用来渲染已读回执
//
// 以及该节最后一段: peer_read_seq 存的必须是**我自己 seq 空间里的值**,
// 直接抄对方上报的数字, 渲染出来的已读回执是错的。步骤 2 就是那次换算。
//
// 完整流程:
//  1. 从会话 ID 解析出对方是谁
//  2. 把我读到的位置换算成对方 seq 空间里的位置(只读, 放在加锁之前)
//  3. 按 user_id 升序更新两行会话: 我的 read_seq 与对方的 peer_read_seq
//  4. 我那行没更新到时再查一次, 区分「会话不存在」和「位点没变化」
//
// 第 2 步是这里唯一的业务难点。read_seq 是**我的**收件箱位点, 对方拿着这个数字
// 毫无意义 —— 同一条消息在两个人收件箱里的 seq 完全不同。要让对方看到「已读」,
// 必须换算成他自己的 seq: 找出我读过的最后一条消息, 再查它在对方收件箱里的位置。
//
// 第 3 步的顺序是防死锁的要害, 和 [Store.Save] 里分配 seq 时是同一套规矩。
// 一次已读上报要动**两个人**的会话行, 两个人同时打开对话框互相已读时,
// 一个事务按 (我, 对方) 的顺序抢锁、另一个按 (对方, 我) 抢, 就是标准的 ABBA 死锁。
// 固定成 user_id 升序之后, 两个事务抢锁顺序一致, 只会排队不会成环。
//
// 取 GREATEST 而不是直接赋值, 是因为已读位点只能前进不能后退:
// 用户在手机上读到 100, 又在 Pad 上补了个 80 的上报, 不能把红点又变出来。
func (s *Store) UpdateReadSeq(ctx context.Context, userID int64, conversationID string, readSeq int64) (*model.Conversation, error) {
	// 步骤 1: 放在开事务之前, 参数不合法就不必占着事务了
	peerID, err := peerOf(conversationID, userID)
	if err != nil {
		return nil, err
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("开启事务失败: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	// 步骤 2: 换算到对方的 seq 空间。这是纯读操作, 先做完再去抢行锁, 锁的持有时间更短
	const translate = `SELECT COALESCE(MAX(peer.seq), 0)
	                   FROM t_im_inbox mine
	                   JOIN t_im_inbox peer ON peer.msg_id = mine.msg_id AND peer.user_id = ?
	                   WHERE mine.user_id = ? AND mine.conversation_id = ? AND mine.seq <= ?`
	var peerSeq int64
	if err := tx.QueryRowContext(ctx, translate, peerID, userID, conversationID, readSeq).Scan(&peerSeq); err != nil {
		return nil, fmt.Errorf("换算对方已读位点失败: %w", err)
	}

	// 步骤 3: 按 user_id 升序更新, 顺序固定才不会和反向的那次已读上报形成死锁
	updateMine := func() (int64, error) {
		const q = `UPDATE t_im_conversation SET read_seq = GREATEST(read_seq, ?)
		           WHERE user_id = ? AND conversation_id = ?`
		res, err := tx.ExecContext(ctx, q, readSeq, userID, conversationID)
		if err != nil {
			return 0, fmt.Errorf("更新已读位点失败: %w", err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return 0, fmt.Errorf("读取影响行数失败: %w", err)
		}
		return n, nil
	}
	updatePeer := func() error {
		// peerSeq 为 0 说明对方还没收到过我读过的任何消息, 没有回执可推
		if peerSeq <= 0 {
			return nil
		}
		const q = `UPDATE t_im_conversation SET peer_read_seq = GREATEST(peer_read_seq, ?)
		           WHERE user_id = ? AND conversation_id = ?`
		if _, err := tx.ExecContext(ctx, q, peerSeq, peerID, conversationID); err != nil {
			return fmt.Errorf("更新对方已读回执失败: %w", err)
		}
		return nil
	}

	var mineAffected int64
	if userID < peerID {
		if mineAffected, err = updateMine(); err != nil {
			return nil, err
		}
		if err = updatePeer(); err != nil {
			return nil, err
		}
	} else {
		if err = updatePeer(); err != nil {
			return nil, err
		}
		if mineAffected, err = updateMine(); err != nil {
			return nil, err
		}
	}

	// 步骤 4: 会话不存在时 affected 是 0; 位点没变化时 MySQL 同样返回 0,
	// 所以必须再查一次才能区分, 不能直接当成错误。
	// 这次查询要走 tx —— 拿 s.db 会在持有事务时再去连接池要一条连接, 池满即死锁。
	if mineAffected == 0 {
		if _, err := getConversation(ctx, tx, userID, conversationID); err != nil {
			return nil, err
		}
	}

	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("提交事务失败: %w", err)
	}
	return s.GetConversation(ctx, userID, conversationID)
}

// peerOf 从会话 ID 里解析出对方的 userId。
//
// 单聊的会话 ID 形如 "小的uid_大的uid", 所以对方就是两段里不等于我的那个。
func peerOf(conversationID string, userID int64) (int64, error) {
	a, b, ok := parseConversationID(conversationID)
	if !ok {
		return 0, fmt.Errorf("会话 ID %q 格式不合法, 单聊应为 {小的uid}_{大的uid}", conversationID)
	}
	if a == userID {
		return b, nil
	}
	if b == userID {
		return a, nil
	}
	return 0, fmt.Errorf("用户 %d 不属于会话 %s", userID, conversationID)
}

// parseConversationID 解析单聊会话 ID。
func parseConversationID(id string) (a, b int64, ok bool) {
	left, right, found := strings.Cut(id, "_")
	if !found {
		return 0, 0, false
	}
	x, err1 := strconv.ParseInt(left, 10, 64)
	y, err2 := strconv.ParseInt(right, 10, 64)
	if err1 != nil || err2 != nil {
		return 0, 0, false
	}
	return x, y, true
}
