// Package model 定义私信 demo 里跨层共享的领域实体。
//
// 三个 ID 的划分直接对应文档 short-video-platform.md §2.3「三个 ID，别搞混」,
// 那一节的表格和下面这三行是一一对应的。
//
// 这里刻意把三个 ID 分得很开, 它们是整套方案里最容易混淆的东西:
//
//	ClientMsgID  发送方客户端生成, 幂等键, 只在「同一发送者」范围内唯一
//	MsgID        服务端生成的雪花 ID, 消息的全局身份, 客户端据此去重
//	Seq          服务端按**用户维度**分配的单调序号, 排序、空洞检测、增量同步都靠它
package model

import (
	"fmt"
	"time"
)

// 消息类型。
const (
	MsgTypeText   = 1 // 文本
	MsgTypeImage  = 2 // 图片(只存 URL, 大文件直传对象存储)
	MsgTypeVideo  = 3 // 视频
	MsgTypeCard   = 4 // 卡片, 短视频平台里最常见的是「分享一条视频」
	MsgTypeRecall = 9 // 撤回指令, 本身也是一条正常消息
)

// 消息状态。
const (
	MsgStatusNormal   = 0
	MsgStatusRecalled = 1
	MsgStatusDeleted  = 2
)

// Message 是消息体, 全局只存一份。
type Message struct {
	MsgID          int64     `json:"msgId"`
	ConversationID string    `json:"conversationId"`
	SenderID       int64     `json:"senderId"`
	ReceiverID     int64     `json:"receiverId"`
	ClientMsgID    string    `json:"clientMsgId"`
	MsgType        int       `json:"msgType"`
	Content        string    `json:"content"`
	Status         int       `json:"status"`
	CreatedAt      time.Time `json:"createdAt"`
}

// Recalled 判断消息是否已被撤回。
//
// 撤回不做物理删除: 各端可能已经拉到过这条消息, 只有留着这行并把状态改掉,
// 客户端 sync 时才能知道「它被撤回了」, 从而把本地那条也改成撤回态。
func (m *Message) Recalled() bool { return m != nil && m.Status == MsgStatusRecalled }

// InboxEntry 是收件箱索引, 收发双方各一条。
type InboxEntry struct {
	UserID         int64      `json:"userId"`
	Seq            int64      `json:"seq"`
	MsgID          int64      `json:"msgId"`
	ConversationID string     `json:"conversationId"`
	Delivered      bool       `json:"delivered"`
	PushCount      int        `json:"pushCount"`
	LastPushAt     *time.Time `json:"lastPushAt,omitempty"`
	CreatedAt      time.Time  `json:"createdAt"`
}

// Conversation 是会话, 每个会话双方各一行, 各自维护自己的位点。
type Conversation struct {
	UserID         int64  `json:"userId"`
	ConversationID string `json:"conversationId"`
	PeerID         int64  `json:"peerId"`
	LastMsgID      int64  `json:"lastMsgId"`
	// LastSeq 是本会话最新一条消息在我收件箱中的位置
	LastSeq int64 `json:"lastSeq"`
	// ReadSeq 是我在本会话已读到的位置, 同样是我自己 seq 空间里的值
	ReadSeq int64 `json:"readSeq"`
	// PeerReadSeq 是对方已读到我的哪一条。
	// 注意它也在**我的** seq 空间里 —— 对方上报的是他自己的位点, 服务端换算过才存进来,
	// 否则这个数字拿到我这边渲染已读回执时毫无意义。
	PeerReadSeq int64 `json:"peerReadSeq"`
	// Unread 是本会话的未读条数, 由存储层在查询时现算, 不是一个单独维护的计数器。
	// 对应文档 §2.7 里「未读数要算出来」那一段。
	//
	// 这里有个很容易踩的坑: 直觉上未读数就是 lastSeq - readSeq, 但那只在
	// 「seq 按会话分配」时才成立。本 demo 的 seq 是**按用户**分配的(为的是一次
	// sync 就能拉齐所有会话), 两个位点之间夹着的还有别的会话的消息, 相减必然偏大。
	// 所以只能老老实实数 seq > readSeq 且属于本会话的行数。
	//
	// 至于为什么不用计数器: 计数器一旦和消息对不上(漏加、重复减、多端并发清零)
	// 就再也没法自愈, 而现算的结果永远和收件箱一致。
	Unread    int64     `json:"unread"`
	UpdatedAt time.Time `json:"updatedAt"`
}

// SyncItem 是增量同步返回的一条记录: 收件箱位点 + 消息体。
type SyncItem struct {
	Seq       int64    `json:"seq"`
	Delivered bool     `json:"delivered"`
	Message   *Message `json:"message"`
}

// ConversationID 生成单聊的会话 ID。
//
// 用「小的 uid _ 大的 uid」而不是「发送方_接收方」, 是为了让 A→B 和 B→A
// 落在同一个会话, 也让同一会话的消息在分库分表时落到同一分片。
func ConversationID(a, b int64) string {
	if a > b {
		a, b = b, a
	}
	return fmt.Sprintf("%d_%d", a, b)
}
