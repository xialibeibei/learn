// Package idgen 提供一个精简版的雪花 ID 生成器, 用于生成 msg_id。
//
// 私信场景为什么用雪花 ID 而不是数据库自增:
//   - msg_id 要全局唯一且分库分表后仍然唯一, 自增主键做不到
//   - ID 自带时间且单调递增, 同一会话在各端的展示顺序天然一致
//   - 撤回、引用回复都要靠它定位原消息, 必须稳定不可变
//
// 注意它和 seq 是两码事: msg_id 是消息的身份, seq 是「这条消息在某个人收件箱里
// 的位置」。同一条消息有一个 msg_id, 但在收发双方各有一个不同的 seq。
package idgen

import (
	"fmt"
	"sync"
	"time"
)

// 位宽分配。
//
// 常见的雪花是 41 + 10 + 12 = 63 位, 这里压缩为 38 + 6 + 8 = 52 位:
//
//	38 位毫秒时间戳: 从 epoch 起可用约 8.7 年, demo 足够
//	 6 位节点号:     最多 64 个节点
//	 8 位序列号:     单节点单毫秒最多 256 个 ID
//
// 压到 52 位是为了落在 2^53 以内 —— JSON 里的数字到了浏览器就是 float64,
// 超过 2^53 的 msg_id 在 Web 端会被悄悄改写, 这类 bug 极难排查。
// 想用完整 63 位雪花的话, API 必须把 ID 序列化成字符串。
const (
	nodeBits     = 6
	sequenceBits = 8

	maxNode     = -1 ^ (-1 << nodeBits)     // 63
	maxSequence = -1 ^ (-1 << sequenceBits) // 255

	nodeShift      = sequenceBits
	timestampShift = sequenceBits + nodeBits
)

// epoch 是自定义纪元 2024-01-01 00:00:00 UTC 的毫秒值。
// 用自定义纪元而不是 Unix 纪元, 是为了把 38 位时间戳的可用年限留给未来。
const epoch int64 = 1704067200000

// Generator 是并发安全的 ID 生成器。
type Generator struct {
	mu       sync.Mutex
	nodeID   int64
	lastMs   int64
	sequence int64
}

// New 创建一个生成器, nodeID 取值范围 [0, 63]。
func New(nodeID int64) (*Generator, error) {
	if nodeID < 0 || nodeID > maxNode {
		return nil, fmt.Errorf("节点号必须在 0~%d 之间, 当前 %d", maxNode, nodeID)
	}
	return &Generator{nodeID: nodeID}, nil
}

// Next 生成下一个 ID。
//
// 完整流程:
//  1. 取当前毫秒
//  2. 时钟回拨时自旋等待, 绝不生成可能重复的 ID
//  3. 同一毫秒内递增序列号, 用满则等待下一毫秒
//  4. 按位宽拼装
func (g *Generator) Next() int64 {
	g.mu.Lock()
	defer g.mu.Unlock()

	// 步骤 1
	now := time.Now().UnixMilli()

	// 步骤 2: 时钟回拨。回拨幅度小时自旋等待即可, demo 不做跨进程协调
	for now < g.lastMs {
		time.Sleep(time.Millisecond)
		now = time.Now().UnixMilli()
	}

	// 步骤 3
	if now == g.lastMs {
		g.sequence = (g.sequence + 1) & maxSequence
		if g.sequence == 0 {
			// 本毫秒的序列号用尽, 自旋到下一毫秒
			for now <= g.lastMs {
				now = time.Now().UnixMilli()
			}
		}
	} else {
		g.sequence = 0
	}
	g.lastMs = now

	// 步骤 4
	return (now-epoch)<<timestampShift | g.nodeID<<nodeShift | g.sequence
}

// TimeOf 从 ID 中还原出生成时间, 便于排查「这条消息是什么时候发的」。
func TimeOf(id int64) time.Time {
	return time.UnixMilli(id>>timestampShift + epoch)
}
