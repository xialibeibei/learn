package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"im-demo/internal/model"
)

// SaveResult 是一次消息落库的结果。
type SaveResult struct {
	// Message 是最终生效的消息。命中幂等时它是**第一次**那条, msgId 与本次请求带的不同
	Message *model.Message
	// SenderSeq 是这条消息在发送者收件箱中的位置
	SenderSeq int64
	// ReceiverSeq 是这条消息在接收者收件箱中的位置
	ReceiverSeq int64
	// Duplicated 表示命中了幂等, 本次没有产生新消息
	Duplicated bool
}

// Save 在一个事务里完成一条私信的全部落库工作。
//
// 对应文档 short-video-platform.md:
//   - §2.2 完整时序里「开事务 -> 幂等校验 -> 分配 seq -> 写三张表 -> 提交」那一段
//   - §2.4 逐段兜底「② 服务端 -> 存储」: 消息体与双方收件箱索引必须在同一事务
//   - §2.6 不重复与有序: client_msg_id 唯一索引, 冲突时返回已有的 msg_id
//   - §2.8 存储模型: 单聊走写扩散, 扇出只有 2
//
// 事务里做四件事, 缺一不可:
//  1. 写消息体, 靠唯一键 (sender_id, client_msg_id) 实现幂等
//  2. 给收发双方各分配一个 seq(在事务内自增, 行锁持有到提交)
//  3. 给收发双方各写一条收件箱索引 —— 单聊扇出只有 2, 写扩散代价极小
//  4. 更新双方的会话摘要与位点
//
// 为什么必须是同一个事务: 只要消息体和收件箱索引有可能只成功一半,
// 就会出现「消息在库里但谁的收件箱都查不到」或者反过来, 两种都是丢消息。
//
// 为什么 seq 一定要在事务内分配, 见 [Store.nextSeq] 的注释。
func (s *Store) Save(ctx context.Context, m *model.Message) (*SaveResult, error) {
	if m == nil || m.MsgID <= 0 || m.SenderID <= 0 || m.ReceiverID <= 0 || m.ClientMsgID == "" {
		return nil, fmt.Errorf("消息参数非法: %+v", m)
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("开启事务失败: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	// 步骤 1: 写消息体。唯一键冲突说明这是一次重发, 直接返回第一次的结果
	const insertMsg = `INSERT INTO t_im_message
		(msg_id, conversation_id, sender_id, receiver_id, client_msg_id, msg_type, content, status)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)`
	_, err = tx.ExecContext(ctx, insertMsg,
		m.MsgID, m.ConversationID, m.SenderID, m.ReceiverID,
		m.ClientMsgID, m.MsgType, m.Content, model.MsgStatusNormal)
	if err != nil {
		if isDuplicate(err) {
			// 事务里什么都没干成, 先回滚再去读, 避免占着锁做查询
			_ = tx.Rollback()
			return s.loadByClientMsgID(ctx, m.SenderID, m.ClientMsgID)
		}
		return nil, fmt.Errorf("写入消息体失败: %w", err)
	}

	// 步骤 2: 分配双方 seq。
	// 必须按 user_id 升序抢锁: A 给 B 发、B 同时给 A 发时, 两个事务要锁同样的
	// 两行, 顺序不一致就会互相等待形成死锁。固定顺序是最省事的防死锁手段。
	first, second := m.SenderID, m.ReceiverID
	if first > second {
		first, second = second, first
	}
	seqFirst, err := s.nextSeq(ctx, tx, first)
	if err != nil {
		return nil, err
	}
	seqSecond, err := s.nextSeq(ctx, tx, second)
	if err != nil {
		return nil, err
	}
	senderSeq, receiverSeq := seqFirst, seqSecond
	if m.SenderID > m.ReceiverID {
		senderSeq, receiverSeq = seqSecond, seqFirst
	}

	// 步骤 3: 双方收件箱各写一条。
	// 发送方那条直接标成已送达: 消息就是他自己发的, 没有「送不到」这回事,
	// 这行的意义是让他的**其他设备**能通过 sync 拉到自己发过的消息。
	if err := s.insertInbox(ctx, tx, m.SenderID, senderSeq, m, true); err != nil {
		return nil, err
	}
	if err := s.insertInbox(ctx, tx, m.ReceiverID, receiverSeq, m, false); err != nil {
		return nil, err
	}

	// 步骤 4: 更新双方会话
	if err := s.upsertSenderConversation(ctx, tx, m, senderSeq); err != nil {
		return nil, err
	}
	if err := s.upsertReceiverConversation(ctx, tx, m, receiverSeq); err != nil {
		return nil, err
	}

	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("提交事务失败: %w", err)
	}

	return &SaveResult{Message: m, SenderSeq: senderSeq, ReceiverSeq: receiverSeq}, nil
}

// nextSeq 在事务内给指定用户分配下一个 seq。
//
// 对应文档 short-video-platform.md §2.3「三个 ID，别搞混」里那段加粗的警告
// ——「最容易踩的坑: seq 在事务外分配」。文档最初推荐的是 Redis INCR,
// 写这个 demo 时发现那样会丢消息, 反过来把文档改了, 下面就是当时的推演。
//
// 这是整个 demo 最关键的一处设计, 值得展开说。
//
// 直觉写法是在事务外用 Redis `INCR im:seq:{uid}` 分配, 快且不占数据库。
// 但那样会丢消息, 场景是这样的:
//
//	事务 A 拿到 seq=5, 事务 B 拿到 seq=6
//	B 先提交, A 还没提交
//	此时接收方发起 sync(lastSeq=4) -> 只查到 6, 客户端把 lastSeq 记成 6
//	A 随后提交, seq=5 落库
//	客户端下次 sync(6), 永远不会再查到 5 —— 这条消息就此丢失
//
// 根因是「seq 的分配顺序」和「事务的提交顺序」不一致。
// 放进事务内自增就没这个问题: 行锁一直持有到提交, 拿到 seq 5 的事务不提交,
// 拿 6 的事务根本走不到分配这一步, 提交顺序必然等于分配顺序。
//
// 代价是每条消息要对收发双方各加一次行锁。单聊场景下同一个人的收消息
// QPS 很低, 完全扛得住; 真正扛不住的是万人群, 那种场景本就该走读扩散,
// 用「群维度的 seq」代替「每个成员的 seq」。
func (s *Store) nextSeq(ctx context.Context, tx *sql.Tx, userID int64) (int64, error) {
	const upsert = `INSERT INTO t_im_user_seq (user_id, seq) VALUES (?, 1)
	                ON DUPLICATE KEY UPDATE seq = seq + 1`
	if _, err := tx.ExecContext(ctx, upsert, userID); err != nil {
		return 0, fmt.Errorf("推进用户 %d 的 seq 失败: %w", userID, err)
	}

	var seq int64
	// 同一事务内能读到自己刚写的值, 且行锁未释放, 别人插不进来
	if err := tx.QueryRowContext(ctx, `SELECT seq FROM t_im_user_seq WHERE user_id = ?`, userID).Scan(&seq); err != nil {
		return 0, fmt.Errorf("读取用户 %d 的 seq 失败: %w", userID, err)
	}
	return seq, nil
}

// insertInbox 写一条收件箱索引。
//
// 对应文档 §2.8「单聊写扩散」: 消息体全局只存一份, 收件箱索引给双方各写一条。
// 扇出恒定为 2, 所以写扩散的代价极小, 换来的是读取时不用做任何归并。
func (s *Store) insertInbox(ctx context.Context, tx *sql.Tx, userID, seq int64, m *model.Message, delivered bool) error {
	const q = `INSERT INTO t_im_inbox (user_id, seq, msg_id, conversation_id, delivered)
	           VALUES (?, ?, ?, ?, ?)`
	d := 0
	if delivered {
		d = 1
	}
	if _, err := tx.ExecContext(ctx, q, userID, seq, m.MsgID, m.ConversationID, d); err != nil {
		return fmt.Errorf("写入用户 %d 的收件箱失败: %w", userID, err)
	}
	return nil
}

// upsertSenderConversation 更新发送方的会话行。
//
// 顺手把 read_seq 推到自己这条消息上: 人在这个会话里说了话, 自然是把之前的
// 都看过了。少了这一步, 用户回复完对方, 自己的未读红点还挂着, 很别扭。
func (s *Store) upsertSenderConversation(ctx context.Context, tx *sql.Tx, m *model.Message, seq int64) error {
	const q = `INSERT INTO t_im_conversation
	           (user_id, conversation_id, peer_id, last_msg_id, last_seq, read_seq, peer_read_seq)
	           VALUES (?, ?, ?, ?, ?, ?, 0)
	           ON DUPLICATE KEY UPDATE
	             last_msg_id = VALUES(last_msg_id),
	             last_seq    = VALUES(last_seq),
	             read_seq    = VALUES(read_seq)`
	if _, err := tx.ExecContext(ctx, q,
		m.SenderID, m.ConversationID, m.ReceiverID, m.MsgID, seq, seq); err != nil {
		return fmt.Errorf("更新发送方 %d 的会话失败: %w", m.SenderID, err)
	}
	return nil
}

// upsertReceiverConversation 更新接收方的会话行。
//
// 这里有一处容易被忽略的赋值: `peer_read_seq = last_seq`。
// 对方既然发了新消息, 就说明他已经读完了我之前发的所有内容, 于是把
// 「对方已读到我的哪一条」推到我更新前的 last_seq 上, 我这边的已读回执才准。
// MySQL 的 ON DUPLICATE KEY UPDATE 按书写顺序赋值, 所以这一行必须写在
// last_seq 被覆盖之前, 否则读到的就是新值了。
func (s *Store) upsertReceiverConversation(ctx context.Context, tx *sql.Tx, m *model.Message, seq int64) error {
	const q = `INSERT INTO t_im_conversation
	           (user_id, conversation_id, peer_id, last_msg_id, last_seq, read_seq, peer_read_seq)
	           VALUES (?, ?, ?, ?, ?, 0, 0)
	           ON DUPLICATE KEY UPDATE
	             peer_read_seq = last_seq,
	             last_msg_id   = VALUES(last_msg_id),
	             last_seq      = VALUES(last_seq)`
	if _, err := tx.ExecContext(ctx, q,
		m.ReceiverID, m.ConversationID, m.SenderID, m.MsgID, seq); err != nil {
		return fmt.Errorf("更新接收方 %d 的会话失败: %w", m.ReceiverID, err)
	}
	return nil
}

// loadByClientMsgID 按幂等键读回已经落库的那条消息及其双方 seq。
//
// 对应文档 §2.6「不重复与有序」第一行: 服务端重复落库, 靠 client_msg_id
// 唯一索引拦下, **冲突时返回已有的 msg_id, 视为成功**。后半句是重点。
//
// 幂等的完整语义不只是「不重复写」, 还得把第一次的 msgId 和 seq 原样还给客户端。
// 只回一个「已存在」是不够的: 客户端拿不到 msgId 就没法把本地那条从「发送中」
// 改成「已发送」, 界面上会一直转圈。
func (s *Store) loadByClientMsgID(ctx context.Context, senderID int64, clientMsgID string) (*SaveResult, error) {
	const q = `SELECT m.msg_id, m.conversation_id, m.sender_id, m.receiver_id, m.client_msg_id,
	                  m.msg_type, m.content, m.status, m.created_at,
	                  si.seq, ri.seq
	           FROM t_im_message m
	           JOIN t_im_inbox si ON si.msg_id = m.msg_id AND si.user_id = m.sender_id
	           JOIN t_im_inbox ri ON ri.msg_id = m.msg_id AND ri.user_id = m.receiver_id
	           WHERE m.sender_id = ? AND m.client_msg_id = ?`

	var m model.Message
	var senderSeq, receiverSeq int64
	err := s.db.QueryRowContext(ctx, q, senderID, clientMsgID).Scan(
		&m.MsgID, &m.ConversationID, &m.SenderID, &m.ReceiverID, &m.ClientMsgID,
		&m.MsgType, &m.Content, &m.Status, &m.CreatedAt, &senderSeq, &receiverSeq)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrMessageNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("按幂等键读取消息失败: %w", err)
	}
	return &SaveResult{Message: &m, SenderSeq: senderSeq, ReceiverSeq: receiverSeq, Duplicated: true}, nil
}
