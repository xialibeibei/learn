// Package im 是私信的业务编排层。
//
// 对应文档 short-video-platform.md 第 2 节「私信如何确保消息不丢」, 其中:
//   - §2.1 先把「不丢」拆开     本包的总原则, 见下面这段
//   - §2.2 完整时序            [Service.Send] 是那张时序图的服务端主干
//   - §2.4 逐段兜底            三段链路分别由下面三个方法承载
//
// 整个包围绕一条主线展开: **推送只是加速手段, 真正保证不丢的是客户端的补偿拉取**。
// 所以这里的每个方法都遵循同一个原则 —— 先把状态安全地落进数据库并回 ACK,
// 再去做那些「做不成也没关系」的事(推送、重推)。
//
// 三个 ACK 对应文档 §2.1 拆出来的三段链路, 分别由三个方法承载:
//
//	Server ACK    [Service.Send]        持久化成功后才回, 发送方据此把小转圈变成对勾
//	Delivery ACK  [Service.AckDelivery] 接收方写入本地库后回, 服务端据此停止重推
//	Read ACK      [Service.AckRead]     接收方打开会话后上报, 用于未读数与已读回执
package im

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"time"
	"unicode/utf8"

	"im-demo/internal/gateway"
	"im-demo/internal/model"
	"im-demo/internal/store"
)

// Messages 是消息体存储依赖。
type Messages interface {
	Save(ctx context.Context, m *model.Message) (*store.SaveResult, error)
	GetMessage(ctx context.Context, msgID int64) (*model.Message, error)
	MarkRecalled(ctx context.Context, msgID, operatorID int64) (*model.Message, error)
	ListHistory(ctx context.Context, userID int64, conversationID string, cursor, limit int64) ([]*model.SyncItem, error)
}

// Inboxes 是收件箱存储依赖。
type Inboxes interface {
	Sync(ctx context.Context, userID, lastSeq, limit int64) ([]*model.SyncItem, bool, error)
	MaxSeq(ctx context.Context, userID int64) (int64, error)
	MarkDelivered(ctx context.Context, userID int64, seqs []int64) (int64, error)
	MarkPushed(ctx context.Context, keys []store.InboxKey) error
}

// Conversations 是会话存储依赖。
type Conversations interface {
	ListConversations(ctx context.Context, userID, limit int64) ([]*model.Conversation, error)
	GetConversation(ctx context.Context, userID int64, conversationID string) (*model.Conversation, error)
	UpdateReadSeq(ctx context.Context, userID int64, conversationID string, readSeq int64) (*model.Conversation, error)
}

// Pusher 是长连接推送依赖。
type Pusher interface {
	Push(ctx context.Context, userID int64, env *gateway.Envelope) (gateway.PushResult, error)
}

// IDGenerator 生成 msgId。
type IDGenerator interface {
	Next() int64
}

// Options 是业务参数。
type Options struct {
	MaxContentLen   int
	SyncPageSize    int64
	HistoryPageSize int64
}

// Service 编排私信的收发。
type Service struct {
	messages      Messages
	inboxes       Inboxes
	conversations Conversations
	pusher        Pusher
	ids           IDGenerator
	opts          Options
	logger        *slog.Logger
}

// NewService 创建服务。
func NewService(
	messages Messages,
	inboxes Inboxes,
	conversations Conversations,
	pusher Pusher,
	ids IDGenerator,
	opts Options,
	logger *slog.Logger,
) (*Service, error) {
	if messages == nil || inboxes == nil || conversations == nil {
		return nil, errors.New("存储依赖不能为空")
	}
	if pusher == nil {
		return nil, errors.New("推送依赖不能为空")
	}
	if ids == nil {
		return nil, errors.New("ID 生成器不能为空")
	}
	if opts.MaxContentLen <= 0 {
		opts.MaxContentLen = 2000
	}
	if opts.SyncPageSize <= 0 {
		opts.SyncPageSize = 200
	}
	if opts.HistoryPageSize <= 0 {
		opts.HistoryPageSize = 20
	}
	if logger == nil {
		logger = slog.Default()
	}
	return &Service{
		messages:      messages,
		inboxes:       inboxes,
		conversations: conversations,
		pusher:        pusher,
		ids:           ids,
		opts:          opts,
		logger:        logger,
	}, nil
}

// SendRequest 是发送私信的入参。
type SendRequest struct {
	SenderID   int64
	ReceiverID int64
	// ClientMsgID 由发送方客户端生成, 是幂等键。
	// 重发时必须原样带回同一个值 —— 每次重发都换新 ID 的话, 对方会收到好几条。
	ClientMsgID string
	MsgType     int
	Content     string
}

// SendResult 是 Server ACK 的内容。
type SendResult struct {
	MsgID     int64     `json:"msgId"`
	CreatedAt time.Time `json:"createdAt"`
	// SenderSeq 是这条消息在发送方自己收件箱里的位置, 发送方多端同步时会用到
	SenderSeq int64 `json:"senderSeq"`
	// ReceiverSeq 是在接收方收件箱里的位置。生产环境不该把它暴露给发送方,
	// 这里返回只是为了让实验里能直接对照两个人各自的 seq 空间。
	ReceiverSeq int64 `json:"receiverSeq"`
	// Duplicated 为 true 表示命中幂等, 返回的是第一次那条消息
	Duplicated bool `json:"duplicated"`
	// Push 是这次推送的去向。推不出去完全不影响本次发送成功
	Push gateway.PushResult `json:"push"`
}

// Send 发送一条私信。
//
// 对应文档 §2.2 完整时序图里从「GW->>S: 转发」到「S-->>A: ① Server ACK」
// 再到「S->>Q: 投递任务」这一整段, 也是 §2.4「② 服务端 -> 存储」的第一条:
// **必须持久化成功后才回 Server ACK**。
//
// 完整流程:
//  1. 校验入参(内容长度、不能发给自己)
//  2. 生成 msgId 与会话 ID
//  3. 落库: 消息体 + 双方收件箱 + 双方会话, 一个事务完成
//  4. 落库成功后才算发送成功, 这就是 Server ACK
//  5. 再做推送。推送失败不回滚、不报错, 交给重推与 sync
//
// 步骤 4 和 5 的顺序是整个方法的要害。反过来写 —— 先回 ACK 再异步落库 ——
// 是丢消息最常见的方式: 发送方已经看到对勾了, 结果服务端在落库前重启,
// 这条消息从此人间蒸发, 而且**双方都不知道它丢了**。
func (s *Service) Send(ctx context.Context, req SendRequest) (*SendResult, error) {
	// 步骤 1
	if err := s.validateSend(&req); err != nil {
		return nil, err
	}

	// 步骤 2
	msg := &model.Message{
		MsgID:          s.ids.Next(),
		ConversationID: model.ConversationID(req.SenderID, req.ReceiverID),
		SenderID:       req.SenderID,
		ReceiverID:     req.ReceiverID,
		ClientMsgID:    req.ClientMsgID,
		MsgType:        req.MsgType,
		Content:        req.Content,
		CreatedAt:      time.Now(),
	}

	// 步骤 3
	saved, err := s.messages.Save(ctx, msg)
	if err != nil {
		return nil, err
	}

	// 步骤 4: 到这里才算发送成功
	res := &SendResult{
		MsgID:       saved.Message.MsgID,
		CreatedAt:   saved.Message.CreatedAt,
		SenderSeq:   saved.SenderSeq,
		ReceiverSeq: saved.ReceiverSeq,
		Duplicated:  saved.Duplicated,
	}

	// 命中幂等说明这是一次重发, 消息早就推过了, 不需要再推一次
	if saved.Duplicated {
		s.logger.Info("命中幂等, 返回首次结果",
			slog.Int64("msgId", res.MsgID), slog.String("clientMsgId", req.ClientMsgID))
		return res, nil
	}

	// 步骤 5
	res.Push = s.deliver(ctx, saved)
	return res, nil
}

// deliver 把消息推给收发双方的在线设备。
//
// 为什么发送方也要推: 用户可能同时开着手机和网页版, 在手机上发的消息,
// 网页版也得立刻出现。每一端拿到的都是**自己 seq 空间**里的位置, 这也是
// seq 必须按用户维度而不是会话维度分配的原因之一。
//
// 只有真正写出去的那些才累加推送次数。对方离线时不累加, 否则一个离线三天的用户
// 会在几轮扫描内把重推次数耗光, 等他上线时反而收不到主动推送了。
func (s *Service) deliver(ctx context.Context, saved *store.SaveResult) gateway.PushResult {
	m := saved.Message
	now := time.Now().UnixMilli()

	receiverRes := s.pushOne(ctx, m.ReceiverID, &gateway.Envelope{
		Type: gateway.EventMessage, Seq: saved.ReceiverSeq, Message: m, SentAt: now,
	})
	// 发送方自己那条收件箱记录建的时候就是已送达, 所以推送结果不参与统计
	s.pushOne(ctx, m.SenderID, &gateway.Envelope{
		Type: gateway.EventMessage, Seq: saved.SenderSeq, Message: m, SentAt: now,
	})

	if receiverRes.Delivered() {
		keys := []store.InboxKey{{UserID: m.ReceiverID, Seq: saved.ReceiverSeq}}
		if err := s.inboxes.MarkPushed(ctx, keys); err != nil {
			// 记不上推送次数只会让重推多试几轮, 不影响正确性
			s.logger.Warn("更新推送次数失败", slog.String("err", err.Error()))
		}
	}
	return receiverRes
}

// pushOne 推给一个用户, 失败只记日志。
func (s *Service) pushOne(ctx context.Context, userID int64, env *gateway.Envelope) gateway.PushResult {
	res, err := s.pusher.Push(ctx, userID, env)
	if err != nil {
		// 推送是加速手段, 挂了不影响消息安全, 记一笔就够了
		s.logger.Warn("推送失败, 转由重推与 sync 兜底",
			slog.Int64("userId", userID), slog.String("err", err.Error()))
	}
	return res
}

// validateSend 校验发送入参。
func (s *Service) validateSend(req *SendRequest) error {
	if req.SenderID <= 0 || req.ReceiverID <= 0 {
		return fmt.Errorf("%w: senderId 与 receiverId 必须为正", ErrInvalidArgument)
	}
	if req.SenderID == req.ReceiverID {
		return ErrSendToSelf
	}
	if req.ClientMsgID == "" {
		// 没有幂等键就没法做重发去重, 这个字段必须由客户端提供
		return fmt.Errorf("%w: clientMsgId 不能为空, 它是重发时的幂等键", ErrInvalidArgument)
	}
	if len(req.ClientMsgID) > 64 {
		return fmt.Errorf("%w: clientMsgId 不能超过 64 字符", ErrInvalidArgument)
	}
	if req.MsgType == 0 {
		req.MsgType = model.MsgTypeText
	}
	if req.Content == "" {
		return fmt.Errorf("%w: content 不能为空", ErrInvalidArgument)
	}
	// 按字符数而不是字节数限制, 否则一条中文消息的可写长度只有英文的三分之一
	if utf8.RuneCountInString(req.Content) > s.opts.MaxContentLen {
		return fmt.Errorf("%w: 最多 %d 个字符", ErrContentTooLong, s.opts.MaxContentLen)
	}
	return nil
}

// SyncResult 是一次增量同步的结果。
type SyncResult struct {
	Items []*model.SyncItem `json:"items"`
	// NextSeq 是客户端应当记为新水位的值。
	// 即使这次一条都没拉到, 它也不会倒退, 客户端可以放心覆盖本地值。
	NextSeq int64 `json:"nextSeq"`
	// HasMore 为 true 时客户端要接着用 NextSeq 再拉一次
	HasMore bool `json:"hasMore"`
}

// Sync 拉取增量消息, 这是「消息不丢」的最终保障。
//
// 对应文档 §2.1 的结论句「把可靠性押在推送上的设计, 一定会在弱网用户身上翻车」,
// 以及 §2.2 时序图末尾那句注解「补齐(这才是不丢的根本保障)」。
//
// 客户端应当在这四个时机调用它:
//   - 每次登录
//   - 长连接重连成功后
//   - 网络从断到通
//   - App 从后台切回前台
//
// 只要这四个时机都拉一次, 推送丢多少条都无所谓 —— 丢失从「永久损失」
// 变成了「延迟到下次同步」。这就是为什么可靠性不能押在推送上。
func (s *Service) Sync(ctx context.Context, userID, lastSeq, limit int64) (*SyncResult, error) {
	if userID <= 0 {
		return nil, fmt.Errorf("%w: userId 必须为正", ErrInvalidArgument)
	}
	if lastSeq < 0 {
		return nil, fmt.Errorf("%w: lastSeq 不能为负", ErrInvalidArgument)
	}
	if limit <= 0 || limit > s.opts.SyncPageSize {
		limit = s.opts.SyncPageSize
	}

	items, hasMore, err := s.inboxes.Sync(ctx, userID, lastSeq, limit)
	if err != nil {
		return nil, err
	}

	next := lastSeq
	if n := len(items); n > 0 {
		next = items[n-1].Seq
	}
	return &SyncResult{Items: items, NextSeq: next, HasMore: hasMore}, nil
}

// MaxSeq 返回用户收件箱当前的最大 seq。
func (s *Service) MaxSeq(ctx context.Context, userID int64) (int64, error) {
	if userID <= 0 {
		return 0, fmt.Errorf("%w: userId 必须为正", ErrInvalidArgument)
	}
	return s.inboxes.MaxSeq(ctx, userID)
}

// AckDelivery 处理 Delivery ACK。
//
// 对应文档 §2.2 时序图里的「② Delivery ACK」, 前置动作是图中那句
// 「B->>B: 按 msg_id 去重, 写本地库」—— 顺序不能反, 理由见下。
//
// 客户端必须在**写完本地数据库之后**才上报: 收到了但还没落地就回 ACK,
// 一旦这时候进程崩溃, 服务端以为送到了不再重推, 客户端本地又没有,
// 这条消息就只能等下次 sync 才能回来了。
//
// 重复 ACK 是常态而不是异常: 推送和 sync 拉取必然会重叠, 同一条消息被 ACK
// 两三次很正常, 所以这个接口天然幂等。
func (s *Service) AckDelivery(ctx context.Context, userID int64, seqs []int64) (int64, error) {
	if userID <= 0 {
		return 0, fmt.Errorf("%w: userId 必须为正", ErrInvalidArgument)
	}
	if len(seqs) == 0 {
		return 0, nil
	}
	if len(seqs) > 1000 {
		return 0, fmt.Errorf("%w: 一次最多 ACK 1000 条", ErrInvalidArgument)
	}
	return s.inboxes.MarkDelivered(ctx, userID, seqs)
}

// AckRead 处理 Read ACK, 推进已读位点。
//
// 对应文档 §2.2 时序图最后一步「④ 上报已读位点 read_seq」,
// 具体的两个位点语义与 seq 空间换算见 §2.7 和 [store.Store.UpdateReadSeq]。
func (s *Service) AckRead(ctx context.Context, userID int64, conversationID string, readSeq int64) (*model.Conversation, error) {
	if userID <= 0 || conversationID == "" {
		return nil, fmt.Errorf("%w: userId 与 conversationId 都不能为空", ErrInvalidArgument)
	}
	if readSeq < 0 {
		return nil, fmt.Errorf("%w: readSeq 不能为负", ErrInvalidArgument)
	}
	return s.conversations.UpdateReadSeq(ctx, userID, conversationID, readSeq)
}

// ListConversations 拉会话列表, 每一项都带着现算出来的未读数。
//
// 未读数为什么必须现算、又为什么不能用相减, 见文档 §2.7 与 [model.Conversation.Unread]。
func (s *Service) ListConversations(ctx context.Context, userID, limit int64) ([]*model.Conversation, error) {
	if userID <= 0 {
		return nil, fmt.Errorf("%w: userId 必须为正", ErrInvalidArgument)
	}
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	return s.conversations.ListConversations(ctx, userID, limit)
}

// History 按会话翻历史消息。
func (s *Service) History(ctx context.Context, userID int64, conversationID string, cursor, limit int64) ([]*model.SyncItem, error) {
	if userID <= 0 || conversationID == "" {
		return nil, fmt.Errorf("%w: userId 与 conversationId 都不能为空", ErrInvalidArgument)
	}
	if limit <= 0 || limit > s.opts.HistoryPageSize {
		limit = s.opts.HistoryPageSize
	}
	return s.messages.ListHistory(ctx, userID, conversationID, cursor, limit)
}

// RecallResult 是撤回的结果。
type RecallResult struct {
	// MsgID 是被撤回的那条消息
	MsgID int64 `json:"msgId"`
	// NoticeMsgID 是随之发出的撤回通知, 它本身也是一条正常消息
	NoticeMsgID int64 `json:"noticeMsgId"`
}

// Recall 撤回一条自己发的消息。
//
// 对应文档 §2.10 表格里的「撤回」一行, 那一行的两个要点在这里各占一步:
// 原消息标 status=1 不物理删(步骤 1), 再发一条 type=recall 的系统消息(步骤 2)。
//
// 完整流程:
//  1. 把原消息标记为已撤回(只改状态, 不物理删除)
//  2. 再发一条 type=recall 的消息, 内容是被撤回的 msgId
//
// 为什么要多发一条而不是只改状态: 客户端可能正好离线, 它下次 sync 时只会拉到
// **seq 比本地大**的记录, 而原消息的 seq 没有变化, 改状态这件事根本传不过去。
// 撤回通知作为一条新消息拿到新的 seq, 才能顺着同一条增量通道到达每一端。
func (s *Service) Recall(ctx context.Context, operatorID, msgID int64) (*RecallResult, error) {
	if operatorID <= 0 || msgID <= 0 {
		return nil, fmt.Errorf("%w: operatorId 与 msgId 必须为正", ErrInvalidArgument)
	}

	// 步骤 1
	original, err := s.messages.MarkRecalled(ctx, msgID, operatorID)
	if err != nil {
		return nil, err
	}

	// 步骤 2
	notice, err := s.Send(ctx, SendRequest{
		SenderID:   original.SenderID,
		ReceiverID: original.ReceiverID,
		// 幂等键由 msgId 派生, 重复调用撤回不会刷出一堆通知
		ClientMsgID: "recall-" + strconv.FormatInt(msgID, 10),
		MsgType:     model.MsgTypeRecall,
		Content:     strconv.FormatInt(msgID, 10),
	})
	if err != nil {
		return nil, err
	}
	return &RecallResult{MsgID: msgID, NoticeMsgID: notice.MsgID}, nil
}
