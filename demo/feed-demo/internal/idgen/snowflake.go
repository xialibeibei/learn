// Package idgen 提供一个精简版的雪花 ID 生成器。
//
// 时间线场景为什么必须用雪花 ID 而不是毫秒时间戳:
//   - 收件箱 ZSET 的 score 直接用 ID, 同一毫秒内发布的多条视频不会 score 相同,
//     翻页游标因此稳定, 不会出现「同 score 顺序抖动导致重复或漏读」
//   - ID 本身单调递增, 天然可以当作时间线游标, 不需要额外存排序字段
//   - float64 只能精确表示 2^53 以内的整数, 而 Redis 的 ZSET score 是 float64,
//     所以这里刻意把时间戳压缩到 41 位以内并整体控制在 2^53 内(见下方位宽分配)
package idgen

import (
	"fmt"
	"sync"
	"time"
)

// 位宽分配。
//
// 常见的雪花是 41 + 10 + 12 = 63 位, 但 Redis ZSET 的 score 是 float64,
// 超过 2^53 就会丢精度, 因此这里压缩为 38 + 6 + 8 = 52 位:
//
//	38 位毫秒时间戳: 从 epoch 起可用约 8.7 年, demo 足够
//	 6 位节点号:     最多 64 个节点
//	 8 位序列号:     单节点单毫秒最多 256 个 ID
const (
	timestampBits = 38
	nodeBits      = 6
	sequenceBits  = 8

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

// TimeOf 从 ID 中还原出生成时间, 便于排查「这条内容是什么时候发的」。
func TimeOf(id int64) time.Time {
	return time.UnixMilli(id>>timestampShift + epoch)
}
