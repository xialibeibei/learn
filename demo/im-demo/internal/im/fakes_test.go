package im

import (
	"context"
	"fmt"
	"sort"
	"sync"
	"time"

	"im-demo/internal/gateway"
	"im-demo/internal/model"
	"im-demo/internal/store"
)

// fakeStore 是一份内存版存储, 复刻了 MySQL 实现的关键语义:
// 按用户维度自增的 seq、按 (sender, clientMsgId) 幂等、收发双方各一条收件箱记录。
//
// 用它而不是连真库, 是为了让 go test 零外部依赖; 真库特有的行为(行锁顺序、
// 唯一键冲突码)另有 sqlmock 测试覆盖。
type fakeStore struct {
	mu       sync.Mutex
	seq      map[int64]int64
	messages map[int64]*model.Message
	byClient map[string]int64
	inbox    map[int64][]*fakeRow
	convs    map[string]*model.Conversation

	// saveErr 用于注入落库失败, 验证「落库失败就不能回 Server ACK」
	saveErr error
}

// fakeRow 是内存收件箱的一行。
type fakeRow struct {
	Seq        int64
	MsgID      int64
	ConvID     string
	Delivered  bool
	PushCount  int
	LastPushAt *time.Time
}

func newFakeStore() *fakeStore {
	return &fakeStore{
		seq:      make(map[int64]int64),
		messages: make(map[int64]*model.Message),
		byClient: make(map[string]int64),
		inbox:    make(map[int64][]*fakeRow),
		convs:    make(map[string]*model.Conversation),
	}
}

func clientKey(senderID int64, clientMsgID string) string {
	return fmt.Sprintf("%d|%s", senderID, clientMsgID)
}

func convKey(userID int64, convID string) string {
	return fmt.Sprintf("%d|%s", userID, convID)
}

func (f *fakeStore) Save(_ context.Context, m *model.Message) (*store.SaveResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	if f.saveErr != nil {
		return nil, f.saveErr
	}

	// 幂等: 同一发送者的同一 clientMsgId 只落一条
	if existingID, ok := f.byClient[clientKey(m.SenderID, m.ClientMsgID)]; ok {
		existing := f.messages[existingID]
		return &store.SaveResult{
			Message:     existing,
			SenderSeq:   f.seqOfLocked(existing.SenderID, existingID),
			ReceiverSeq: f.seqOfLocked(existing.ReceiverID, existingID),
			Duplicated:  true,
		}, nil
	}

	if m.CreatedAt.IsZero() {
		m.CreatedAt = time.Now()
	}
	f.messages[m.MsgID] = m
	f.byClient[clientKey(m.SenderID, m.ClientMsgID)] = m.MsgID

	senderSeq := f.nextSeqLocked(m.SenderID)
	receiverSeq := f.nextSeqLocked(m.ReceiverID)
	f.inbox[m.SenderID] = append(f.inbox[m.SenderID],
		&fakeRow{Seq: senderSeq, MsgID: m.MsgID, ConvID: m.ConversationID, Delivered: true})
	f.inbox[m.ReceiverID] = append(f.inbox[m.ReceiverID],
		&fakeRow{Seq: receiverSeq, MsgID: m.MsgID, ConvID: m.ConversationID})

	f.touchConvLocked(m.SenderID, m.ReceiverID, m, senderSeq, true)
	f.touchConvLocked(m.ReceiverID, m.SenderID, m, receiverSeq, false)

	return &store.SaveResult{Message: m, SenderSeq: senderSeq, ReceiverSeq: receiverSeq}, nil
}

func (f *fakeStore) nextSeqLocked(userID int64) int64 {
	f.seq[userID]++
	return f.seq[userID]
}

func (f *fakeStore) seqOfLocked(userID, msgID int64) int64 {
	for _, row := range f.inbox[userID] {
		if row.MsgID == msgID {
			return row.Seq
		}
	}
	return 0
}

func (f *fakeStore) touchConvLocked(userID, peerID int64, m *model.Message, seq int64, isSender bool) {
	key := convKey(userID, m.ConversationID)
	c, ok := f.convs[key]
	if !ok {
		c = &model.Conversation{UserID: userID, ConversationID: m.ConversationID, PeerID: peerID}
		f.convs[key] = c
	}
	if !isSender {
		// 对方发了新消息, 说明他已经读完了我之前发的内容
		c.PeerReadSeq = c.LastSeq
	}
	c.LastMsgID = m.MsgID
	c.LastSeq = seq
	c.UpdatedAt = time.Now()
	if isSender {
		// 自己发言等同于把这个会话读完了
		c.ReadSeq = seq
	}
}

func (f *fakeStore) GetMessage(_ context.Context, msgID int64) (*model.Message, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	m, ok := f.messages[msgID]
	if !ok {
		return nil, store.ErrMessageNotFound
	}
	return m, nil
}

func (f *fakeStore) MarkRecalled(_ context.Context, msgID, operatorID int64) (*model.Message, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	m, ok := f.messages[msgID]
	if !ok {
		return nil, store.ErrMessageNotFound
	}
	if m.SenderID != operatorID {
		return nil, store.ErrNotSender
	}
	m.Status = model.MsgStatusRecalled
	return m, nil
}

func (f *fakeStore) ListHistory(_ context.Context, userID int64, convID string, cursor, limit int64) ([]*model.SyncItem, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	rows := append([]*fakeRow(nil), f.inbox[userID]...)
	sort.Slice(rows, func(i, j int) bool { return rows[i].Seq > rows[j].Seq })

	items := make([]*model.SyncItem, 0, limit)
	for _, row := range rows {
		if row.ConvID != convID {
			continue
		}
		if cursor > 0 && row.Seq >= cursor {
			continue
		}
		items = append(items, f.toItemLocked(row))
		if int64(len(items)) == limit {
			break
		}
	}
	return items, nil
}

func (f *fakeStore) Sync(_ context.Context, userID, lastSeq, limit int64) ([]*model.SyncItem, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	rows := append([]*fakeRow(nil), f.inbox[userID]...)
	sort.Slice(rows, func(i, j int) bool { return rows[i].Seq < rows[j].Seq })

	items := make([]*model.SyncItem, 0, limit)
	for _, row := range rows {
		if row.Seq <= lastSeq {
			continue
		}
		if int64(len(items)) == limit {
			return items, true, nil
		}
		items = append(items, f.toItemLocked(row))
	}
	return items, false, nil
}

func (f *fakeStore) toItemLocked(row *fakeRow) *model.SyncItem {
	return &model.SyncItem{Seq: row.Seq, Delivered: row.Delivered, Message: f.messages[row.MsgID]}
}

func (f *fakeStore) MaxSeq(_ context.Context, userID int64) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var max int64
	for _, row := range f.inbox[userID] {
		if row.Seq > max {
			max = row.Seq
		}
	}
	return max, nil
}

func (f *fakeStore) MarkDelivered(_ context.Context, userID int64, seqs []int64) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	want := make(map[int64]struct{}, len(seqs))
	for _, s := range seqs {
		want[s] = struct{}{}
	}

	var n int64
	for _, row := range f.inbox[userID] {
		if _, ok := want[row.Seq]; ok && !row.Delivered {
			row.Delivered = true
			n++
		}
	}
	return n, nil
}

func (f *fakeStore) MarkPushed(_ context.Context, keys []store.InboxKey) error {
	f.mu.Lock()
	defer f.mu.Unlock()

	now := time.Now()
	for _, k := range keys {
		for _, row := range f.inbox[k.UserID] {
			if row.Seq == k.Seq {
				row.PushCount++
				row.LastPushAt = &now
			}
		}
	}
	return nil
}

func (f *fakeStore) ListPendingPush(_ context.Context, before time.Time, maxPush int, limit int64) ([]*store.PendingPush, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	type pair struct {
		userID int64
		row    *fakeRow
	}
	var all []pair
	for userID, rows := range f.inbox {
		for _, row := range rows {
			if row.Delivered || row.PushCount >= maxPush {
				continue
			}
			if row.LastPushAt != nil && !row.LastPushAt.Before(before) {
				continue
			}
			all = append(all, pair{userID, row})
		}
	}
	// 没推过的排最前, 其余按上次推送时间升序
	sort.Slice(all, func(i, j int) bool {
		li, lj := all[i].row.LastPushAt, all[j].row.LastPushAt
		switch {
		case li == nil && lj == nil:
			return all[i].row.Seq < all[j].row.Seq
		case li == nil:
			return true
		case lj == nil:
			return false
		default:
			return li.Before(*lj)
		}
	})

	out := make([]*store.PendingPush, 0, limit)
	for _, p := range all {
		if int64(len(out)) == limit {
			break
		}
		out = append(out, &store.PendingPush{
			UserID:    p.userID,
			Seq:       p.row.Seq,
			PushCount: p.row.PushCount,
			Message:   f.messages[p.row.MsgID],
		})
	}
	return out, nil
}

func (f *fakeStore) ListConversations(_ context.Context, userID, limit int64) ([]*model.Conversation, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	list := make([]*model.Conversation, 0, len(f.convs))
	for _, c := range f.convs {
		if c.UserID == userID {
			f.fillUnreadLocked(c)
			list = append(list, c)
		}
	}
	sort.Slice(list, func(i, j int) bool { return list[i].UpdatedAt.After(list[j].UpdatedAt) })
	if int64(len(list)) > limit {
		list = list[:limit]
	}
	return list, nil
}

func (f *fakeStore) GetConversation(_ context.Context, userID int64, convID string) (*model.Conversation, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	c, ok := f.convs[convKey(userID, convID)]
	if !ok {
		return nil, store.ErrConversationNotFound
	}
	f.fillUnreadLocked(c)
	return c, nil
}

// fillUnreadLocked 现算未读数, 和 MySQL 实现里的相关子查询保持一致:
// 数「属于本会话且 seq 大于 readSeq」的行, 而不是拿两个位点相减。
func (f *fakeStore) fillUnreadLocked(c *model.Conversation) {
	var n int64
	for _, row := range f.inbox[c.UserID] {
		if row.ConvID == c.ConversationID && row.Seq > c.ReadSeq {
			n++
		}
	}
	c.Unread = n
}

func (f *fakeStore) UpdateReadSeq(_ context.Context, userID int64, convID string, readSeq int64) (*model.Conversation, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	c, ok := f.convs[convKey(userID, convID)]
	if !ok {
		return nil, store.ErrConversationNotFound
	}
	if readSeq > c.ReadSeq {
		c.ReadSeq = readSeq
	}

	// 换算到对方 seq 空间: 找出我读过的最后一条消息在对方收件箱里的位置
	var lastMsgID int64
	var bestSeq int64
	for _, row := range f.inbox[userID] {
		if row.ConvID == convID && row.Seq <= readSeq && row.Seq > bestSeq {
			bestSeq = row.Seq
			lastMsgID = row.MsgID
		}
	}
	if lastMsgID != 0 {
		peerSeq := f.seqOfLocked(c.PeerID, lastMsgID)
		if peer, ok := f.convs[convKey(c.PeerID, convID)]; ok && peerSeq > peer.PeerReadSeq {
			peer.PeerReadSeq = peerSeq
		}
	}
	f.fillUnreadLocked(c)
	return c, nil
}

// ---------------------------------------------------------------- 推送

// fakePusher 是内存版推送器, 可以精确控制谁在线。
type fakePusher struct {
	mu     sync.Mutex
	online map[int64]bool
	sent   map[int64][]*gateway.Envelope
	err    error
}

func newFakePusher() *fakePusher {
	return &fakePusher{online: make(map[int64]bool), sent: make(map[int64][]*gateway.Envelope)}
}

func (p *fakePusher) Push(_ context.Context, userID int64, env *gateway.Envelope) (gateway.PushResult, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	if p.err != nil {
		return gateway.PushResult{}, p.err
	}
	if !p.online[userID] {
		return gateway.PushResult{}, nil
	}
	p.sent[userID] = append(p.sent[userID], env)
	return gateway.PushResult{Online: 1, Local: 1}, nil
}

func (p *fakePusher) setOnline(userID int64, online bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.online[userID] = online
}

func (p *fakePusher) received(userID int64) []*gateway.Envelope {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]*gateway.Envelope(nil), p.sent[userID]...)
}

// ---------------------------------------------------------------- ID

// fakeIDs 生成可预测的 msgId, 让断言不依赖时间。
type fakeIDs struct {
	mu sync.Mutex
	n  int64
}

func (g *fakeIDs) Next() int64 {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.n++
	return 1000 + g.n
}
