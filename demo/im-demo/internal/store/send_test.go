// Package store 消息落库事务测试
//
// ==================== 测试说明 ====================
// 本文件用 go-sqlmock 验证发消息事务里那些「只有真库才有」的行为,
// 不需要连接真实 MySQL。
//
// 测试覆盖内容：
// 1. seq 分配严格按 user_id 升序抢行锁, 与收发方向无关(防死锁)
// 2. seq 在事务内分配, 且落在消息体写入之后、提交之前
// 3. 发送方的收件箱记录建的时候就是已送达, 接收方的是未送达
// 4. 唯一键冲突(错误码 1062)时回滚并返回首次的 msgId 与 seq
//
// 运行测试：go test -v ./internal/store/ -run Save
// ==================================================
package store

import (
	"context"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	mysqldriver "github.com/go-sql-driver/mysql"

	"im-demo/internal/model"
)

// expectSaveSuccess 摆出一次成功落库所期望的全部 SQL。
//
// sqlmock 默认按顺序校验, 所以这些期望的先后关系本身就是断言的一部分:
// 只要实现里换了顺序(比如把 seq 分配提到事务外), 测试立刻失败。
func expectSaveSuccess(mock sqlmock.Sqlmock, m *model.Message, firstUser, secondUser, firstSeq, secondSeq int64, senderSeq, receiverSeq int64) {
	mock.ExpectBegin()

	// 消息体先写, 唯一键冲突要在拿锁之前就暴露出来
	mock.ExpectExec("INSERT INTO t_im_message").
		WithArgs(m.MsgID, m.ConversationID, m.SenderID, m.ReceiverID,
			m.ClientMsgID, m.MsgType, m.Content, model.MsgStatusNormal).
		WillReturnResult(sqlmock.NewResult(0, 1))

	// 按 user_id 升序抢锁
	mock.ExpectExec("INSERT INTO t_im_user_seq").WithArgs(firstUser).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectQuery("SELECT seq FROM t_im_user_seq").WithArgs(firstUser).
		WillReturnRows(sqlmock.NewRows([]string{"seq"}).AddRow(firstSeq))
	mock.ExpectExec("INSERT INTO t_im_user_seq").WithArgs(secondUser).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectQuery("SELECT seq FROM t_im_user_seq").WithArgs(secondUser).
		WillReturnRows(sqlmock.NewRows([]string{"seq"}).AddRow(secondSeq))

	// 双方收件箱各一条: 发送方 delivered=1, 接收方 delivered=0
	mock.ExpectExec("INSERT INTO t_im_inbox").
		WithArgs(m.SenderID, senderSeq, m.MsgID, m.ConversationID, 1).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec("INSERT INTO t_im_inbox").
		WithArgs(m.ReceiverID, receiverSeq, m.MsgID, m.ConversationID, 0).
		WillReturnResult(sqlmock.NewResult(0, 1))

	// 双方会话摘要
	mock.ExpectExec("INSERT INTO t_im_conversation").
		WithArgs(m.SenderID, m.ConversationID, m.ReceiverID, m.MsgID, senderSeq, senderSeq).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec("INSERT INTO t_im_conversation").
		WithArgs(m.ReceiverID, m.ConversationID, m.SenderID, m.MsgID, receiverSeq).
		WillReturnResult(sqlmock.NewResult(0, 1))

	mock.ExpectCommit()
}

// newTestStore 创建一个挂着 sqlmock 的存储。
func newTestStore(t *testing.T) (*Store, sqlmock.Sqlmock) {
	t.Helper()

	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("创建 sqlmock 失败: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	st, err := New(db)
	if err != nil {
		t.Fatalf("创建存储失败: %v", err)
	}
	return st, mock
}

// TestSaveLocksUserSeqInAscendingOrder 测试 seq 分配的加锁顺序
//
// 【功能点】验证无论谁给谁发, 都按 user_id 升序抢行锁, 从根上避免死锁
// 【测试流程】
// 1. 小 ID 给大 ID 发消息, 断言先锁小 ID
// 2. 反过来大 ID 给小 ID 发消息, 断言**仍然**先锁小 ID
// 3. 断言两种方向下 senderSeq/receiverSeq 都被正确地对应回各自的人
func TestSaveLocksUserSeqInAscendingOrder(t *testing.T) {
	// 步骤 1: 1 -> 2, 升序也是 1、2, 发送方先拿锁
	t.Run("小ID发给大ID", func(t *testing.T) {
		st, mock := newTestStore(t)
		m := &model.Message{
			MsgID: 100, ConversationID: model.ConversationID(1, 2),
			SenderID: 1, ReceiverID: 2, ClientMsgID: "c-1",
			MsgType: model.MsgTypeText, Content: "hi",
		}
		// 先锁 1(拿到 seq 7), 再锁 2(拿到 seq 9)
		expectSaveSuccess(mock, m, 1, 2, 7, 9, 7, 9)

		res, err := st.Save(context.Background(), m)
		if err != nil {
			t.Fatalf("落库失败: %v", err)
		}
		if res.SenderSeq != 7 || res.ReceiverSeq != 9 {
			t.Fatalf("seq 归属错了: %+v", res)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("SQL 调用顺序不符合预期: %v", err)
		}
	})

	// 步骤 2 & 3: 2 -> 1, 升序仍是 1、2, 这次先拿锁的是**接收方**。
	// 两个方向的加锁顺序一致, A 给 B 发和 B 给 A 发同时发生也不会死锁。
	t.Run("大ID发给小ID", func(t *testing.T) {
		st, mock := newTestStore(t)
		m := &model.Message{
			MsgID: 101, ConversationID: model.ConversationID(1, 2),
			SenderID: 2, ReceiverID: 1, ClientMsgID: "c-2",
			MsgType: model.MsgTypeText, Content: "hi",
		}
		// 先锁 1(接收方, seq 8), 再锁 2(发送方, seq 10)
		expectSaveSuccess(mock, m, 1, 2, 8, 10, 10, 8)

		res, err := st.Save(context.Background(), m)
		if err != nil {
			t.Fatalf("落库失败: %v", err)
		}
		if res.SenderSeq != 10 || res.ReceiverSeq != 8 {
			t.Fatalf("加锁顺序变了但 seq 归属必须跟着人走, 实际 %+v", res)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("SQL 调用顺序不符合预期: %v", err)
		}
	})
}

// TestSaveReturnsFirstResultOnDuplicate 测试幂等落库
//
// 【功能点】验证唯一键冲突时回滚并返回首次那条的 msgId 与双方 seq
// 【测试流程】
// 1. 让消息体的 INSERT 返回 MySQL 错误码 1062
// 2. 断言事务被回滚
// 3. 断言随后按幂等键回查, 返回的是**首次**的 msgId 而不是本次生成的
// 4. 断言 Duplicated 为 true
func TestSaveReturnsFirstResultOnDuplicate(t *testing.T) {
	st, mock := newTestStore(t)

	// 步骤 1
	mock.ExpectBegin()
	mock.ExpectExec("INSERT INTO t_im_message").
		WillReturnError(&mysqldriver.MySQLError{Number: mysqlErrDupEntry, Message: "Duplicate entry"})
	// 步骤 2: 冲突时事务里什么都没干成, 先回滚再去读, 不占着锁做查询
	mock.ExpectRollback()

	// 步骤 3: 只回一个「已存在」是不够的 —— 客户端拿不到 msgId 就没法把本地
	// 那条从「发送中」改成「已发送」, 界面会一直转圈
	mock.ExpectQuery("SELECT m.msg_id").
		WithArgs(int64(1), "c-1").
		WillReturnRows(sqlmock.NewRows([]string{
			"msg_id", "conversation_id", "sender_id", "receiver_id", "client_msg_id",
			"msg_type", "content", "status", "created_at", "sender_seq", "receiver_seq",
		}).AddRow(int64(99), "1_2", int64(1), int64(2), "c-1",
			model.MsgTypeText, "hi", model.MsgStatusNormal, time.Now(), int64(3), int64(4)))

	res, err := st.Save(context.Background(), &model.Message{
		MsgID: 12345, ConversationID: "1_2", SenderID: 1, ReceiverID: 2,
		ClientMsgID: "c-1", MsgType: model.MsgTypeText, Content: "hi",
	})
	if err != nil {
		t.Fatalf("命中幂等不应报错: %v", err)
	}

	// 步骤 4
	if !res.Duplicated {
		t.Fatal("应当标记为命中幂等")
	}
	if res.Message.MsgID != 99 {
		t.Fatalf("应当返回首次的 msgId 99, 实际 %d", res.Message.MsgID)
	}
	if res.SenderSeq != 3 || res.ReceiverSeq != 4 {
		t.Fatalf("应当返回首次的双方 seq, 实际 sender=%d receiver=%d", res.SenderSeq, res.ReceiverSeq)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("SQL 调用顺序不符合预期: %v", err)
	}
}
