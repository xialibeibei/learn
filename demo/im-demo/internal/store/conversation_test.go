// Package store 已读位点事务测试
//
// ==================== 测试说明 ====================
// 本文件用 go-sqlmock 验证 Read ACK 事务里的加锁顺序与连接使用方式,
// 不需要连接真实 MySQL。
//
// 测试覆盖内容：
// 1. 两行会话严格按 user_id 升序更新, 与谁上报无关(防 ABBA 死锁)
// 2. 换算对方 seq 的只读查询发生在抢行锁之前, 缩短锁持有时间
// 3. 对方还没收到过我读过的消息时(peerSeq=0), 不发多余的 UPDATE
// 4. 我那行没更新到时的存在性复查走事务连接, 不另占连接池
//
// 运行测试：go test -v ./internal/store/ -run ReadSeq
// ==================================================
package store

import (
	"context"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
)

// convRows 造一行会话查询结果, 字段顺序要和 convCols 一致。
func convRows(userID int64, conversationID string, peerID, readSeq, unread int64) *sqlmock.Rows {
	return sqlmock.NewRows([]string{
		"user_id", "conversation_id", "peer_id", "last_msg_id",
		"last_seq", "read_seq", "peer_read_seq", "updated_at", "unread",
	}).AddRow(userID, conversationID, peerID, int64(100),
		int64(20), readSeq, int64(0), time.Now(), unread)
}

// TestUpdateReadSeqLocksInAscendingOrder 测试已读上报的加锁顺序
//
// 【功能点】验证无论谁上报已读, 两行会话都按 user_id 升序更新, 避免 ABBA 死锁
// 【测试流程】
// 1. 小 ID 上报已读, 断言先更新小 ID 那行(自己), 再更新大 ID 那行(对方)
// 2. 反过来大 ID 上报已读, 断言**先更新小 ID 那行**, 也就是先更新对方
// 3. 两个子用例合起来说明: 两个人同时互相已读时抢锁顺序一致, 不会成环
//
// 这是踩过的坑: 一次已读上报要动两个人的会话行, 按「先自己后对方」写,
// 双向并发就是标准的 ABBA 死锁, 和 Save 里分配 seq 是同一类问题。
func TestUpdateReadSeqLocksInAscendingOrder(t *testing.T) {
	const conv = "1_2"

	// 步骤 1: 用户 1 上报, 升序是 1、2, 先更新的是自己
	t.Run("小ID上报先更新自己", func(t *testing.T) {
		st, mock := newTestStore(t)

		mock.ExpectBegin()
		// 只读换算发生在任何 UPDATE 之前
		mock.ExpectQuery("SELECT COALESCE\\(MAX\\(peer.seq\\), 0\\)").
			WithArgs(int64(2), int64(1), conv, int64(8)).
			WillReturnRows(sqlmock.NewRows([]string{"peer_seq"}).AddRow(int64(5)))
		mock.ExpectExec("UPDATE t_im_conversation SET read_seq").
			WithArgs(int64(8), int64(1), conv).
			WillReturnResult(sqlmock.NewResult(0, 1))
		mock.ExpectExec("UPDATE t_im_conversation SET peer_read_seq").
			WithArgs(int64(5), int64(2), conv).
			WillReturnResult(sqlmock.NewResult(0, 1))
		mock.ExpectCommit()
		mock.ExpectQuery("SELECT c.user_id").WithArgs(int64(1), conv).
			WillReturnRows(convRows(1, conv, 2, 8, 0))

		if _, err := st.UpdateReadSeq(context.Background(), 1, conv, 8); err != nil {
			t.Fatalf("更新已读位点失败: %v", err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("SQL 调用顺序不符合预期: %v", err)
		}
	})

	// 步骤 2 & 3: 用户 2 上报, 升序仍是 1、2, 这次先更新的是**对方**那行
	t.Run("大ID上报先更新对方", func(t *testing.T) {
		st, mock := newTestStore(t)

		mock.ExpectBegin()
		mock.ExpectQuery("SELECT COALESCE\\(MAX\\(peer.seq\\), 0\\)").
			WithArgs(int64(1), int64(2), conv, int64(9)).
			WillReturnRows(sqlmock.NewRows([]string{"peer_seq"}).AddRow(int64(6)))
		// 先动 user_id=1 那行(对方的 peer_read_seq)
		mock.ExpectExec("UPDATE t_im_conversation SET peer_read_seq").
			WithArgs(int64(6), int64(1), conv).
			WillReturnResult(sqlmock.NewResult(0, 1))
		// 再动 user_id=2 那行(自己的 read_seq)
		mock.ExpectExec("UPDATE t_im_conversation SET read_seq").
			WithArgs(int64(9), int64(2), conv).
			WillReturnResult(sqlmock.NewResult(0, 1))
		mock.ExpectCommit()
		mock.ExpectQuery("SELECT c.user_id").WithArgs(int64(2), conv).
			WillReturnRows(convRows(2, conv, 1, 9, 0))

		if _, err := st.UpdateReadSeq(context.Background(), 2, conv, 9); err != nil {
			t.Fatalf("更新已读位点失败: %v", err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("SQL 调用顺序不符合预期: %v", err)
		}
	})
}

// TestUpdateReadSeqSkipsPeerWhenNothingToAck 测试无回执可推的情况
//
// 【功能点】验证对方收件箱里没有对应消息时不发多余的 UPDATE
// 【测试流程】
// 1. 让换算查询返回 0(对方还没收到过我读过的任何消息)
// 2. 断言只更新我自己那行, 没有针对对方的 UPDATE
func TestUpdateReadSeqSkipsPeerWhenNothingToAck(t *testing.T) {
	st, mock := newTestStore(t)
	const conv = "1_2"

	// 步骤 1
	mock.ExpectBegin()
	mock.ExpectQuery("SELECT COALESCE\\(MAX\\(peer.seq\\), 0\\)").
		WillReturnRows(sqlmock.NewRows([]string{"peer_seq"}).AddRow(int64(0)))
	// 步骤 2: 期望列表里没有 peer_read_seq 的 UPDATE, 多发一条就会被 sqlmock 拦下
	mock.ExpectExec("UPDATE t_im_conversation SET read_seq").
		WithArgs(int64(3), int64(1), conv).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()
	mock.ExpectQuery("SELECT c.user_id").WithArgs(int64(1), conv).
		WillReturnRows(convRows(1, conv, 2, 3, 2))

	if _, err := st.UpdateReadSeq(context.Background(), 1, conv, 3); err != nil {
		t.Fatalf("更新已读位点失败: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("SQL 调用顺序不符合预期: %v", err)
	}
}

// TestUpdateReadSeqRecheckUsesTx 测试存在性复查走事务连接
//
// 【功能点】验证我那行没更新到时, 复查用的是事务连接而不是新开一条
// 【测试流程】
// 1. 让我那行的 UPDATE 返回 affected=0
// 2. 断言随后的复查查询发生在 Commit **之前**(即在事务内)
// 3. 断言最终仍能正常提交并返回会话
//
// 拿 s.db 复查会在持有事务时再向连接池要一条连接, 池被打满时直接自锁死。
func TestUpdateReadSeqRecheckUsesTx(t *testing.T) {
	st, mock := newTestStore(t)
	const conv = "1_2"

	mock.ExpectBegin()
	mock.ExpectQuery("SELECT COALESCE\\(MAX\\(peer.seq\\), 0\\)").
		WillReturnRows(sqlmock.NewRows([]string{"peer_seq"}).AddRow(int64(0)))
	// 步骤 1: 位点没变化时 MySQL 也返回 0, 所以不能直接当成「会话不存在」
	mock.ExpectExec("UPDATE t_im_conversation SET read_seq").
		WillReturnResult(sqlmock.NewResult(0, 0))
	// 步骤 2: 复查排在 ExpectCommit 之前, 说明它走的是事务连接
	mock.ExpectQuery("SELECT c.user_id").WithArgs(int64(1), conv).
		WillReturnRows(convRows(1, conv, 2, 8, 0))
	mock.ExpectCommit()
	// 步骤 3: 提交后再查一次返回给调用方
	mock.ExpectQuery("SELECT c.user_id").WithArgs(int64(1), conv).
		WillReturnRows(convRows(1, conv, 2, 8, 0))

	if _, err := st.UpdateReadSeq(context.Background(), 1, conv, 8); err != nil {
		t.Fatalf("更新已读位点失败: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("SQL 调用顺序不符合预期: %v", err)
	}
}
