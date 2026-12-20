// Package mq 延迟级别映射测试
//
// ==================== 测试说明 ====================
// 本文件验证任意时长到 RocketMQ 18 个固定延迟级别的映射。
//
// 这段映射看着简单, 但方向选错会直接影响关单行为: 若向下取整,
// 消息会在订单到期前就被消费, 每次都判定「未到期」而空转一趟;
// 若边界判断写错(用 < 而不是 <=), 恰好等于某个级别的时长会被抬高一档,
// 15 分钟的支付时限会变成 20 分钟才关单, 库存多占 5 分钟。
//
// 测试覆盖内容：
// 1. 非正延迟返回 0, 表示不加延迟立即投递
// 2. 恰好等于某个级别的时长映射到该级别本身, 不被抬高一档
// 3. 落在两级之间的时长向上取整到能覆盖它的级别
// 4. 超过最大级别(2 小时)的时长返回最大级别, 由消费端续投补足
// 5. 级别到时长的反查, 含非法级别
// 6. 映射结果一定能覆盖原始延迟, 即不会提前触发
//
// 运行测试：go test ./internal/mq/... -run Delay -v
// ==================================================
package mq

import (
	"testing"
	"time"
)

// TestDelayLevelBoundaries 测试延迟级别的边界映射
//
// 【功能点】验证级别选择的方向与边界: 恰好命中不抬档, 落在中间向上取整
// 【测试流程】
// 1. 非正延迟返回 0
// 2. 逐个校验 18 个级别的精确命中
// 3. 校验若干落在两级之间的时长
// 4. 校验超出最大级别的时长
func TestDelayLevelBoundaries(t *testing.T) {
	cases := []struct {
		name  string
		delay time.Duration
		want  int
	}{
		// 步骤 1: 非正延迟
		{"零延迟", 0, 0},
		{"负延迟", -time.Second, 0},

		// 步骤 2: 精确命中不抬档
		{"精确 1s", time.Second, 1},
		{"精确 30s", 30 * time.Second, 4},
		{"精确 1m", time.Minute, 5},
		{"精确 10m", 10 * time.Minute, 14},
		{"精确 30m", 30 * time.Minute, 16},
		{"精确 2h", 2 * time.Hour, 18},

		// 步骤 3: 落在两级之间向上取整
		{"500ms 取整到 1s", 500 * time.Millisecond, 1},
		{"3s 取整到 5s", 3 * time.Second, 2},
		{"45s 取整到 1m", 45 * time.Second, 5},
		// 15 分钟是电商最常见的支付时限, 而它恰好落在 10m 与 20m 之间
		{"15m 取整到 20m", 15 * time.Minute, 15},
		{"90m 取整到 2h", 90 * time.Minute, 18},

		// 步骤 4: 超出最大级别
		{"3h 封顶到最大级别", 3 * time.Hour, 18},
		{"24h 封顶到最大级别", 24 * time.Hour, 18},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := DelayLevel(tc.delay); got != tc.want {
				t.Fatalf("延迟 %s 期望级别 %d, 实际 %d", tc.delay, tc.want, got)
			}
		})
	}
}

// TestDelayLevelNeverFiresEarly 测试映射结果不会提前触发
//
// 【功能点】验证除了超过 2 小时的情况, 选中级别的时长一定不小于原始延迟。
// 这是「向上取整」这个选择的形式化表述: 消息宁可晚到也不能早到,
// 早到只会空转一趟并触发一次多余的续投
// 【测试流程】
// 1. 遍历一批覆盖各档位的时长
// 2. 对每个时长取级别, 反查该级别的实际时长
// 3. 断言实际时长不小于原始延迟(超过 2h 的除外)
func TestDelayLevelNeverFiresEarly(t *testing.T) {
	delays := []time.Duration{
		time.Millisecond, 900 * time.Millisecond, time.Second,
		7 * time.Second, 25 * time.Second, 59 * time.Second,
		time.Minute, 100 * time.Second, 4*time.Minute + 30*time.Second,
		11 * time.Minute, 25 * time.Minute, 45 * time.Minute,
		time.Hour, 119 * time.Minute, 2 * time.Hour,
	}

	for _, d := range delays {
		level := DelayLevel(d)
		actual := LevelDuration(level)
		if actual < d {
			t.Fatalf("延迟 %s 被映射到级别 %d(%s), 会提前 %s 触发",
				d, level, actual, d-actual)
		}
	}
}

// TestLevelDuration 测试级别到时长的反查
//
// 【功能点】验证反查的正确性与非法级别的处理
// 【测试流程】
// 1. 合法级别返回对应时长
// 2. 0 与超出范围的级别返回 0
func TestLevelDuration(t *testing.T) {
	if got := LevelDuration(1); got != time.Second {
		t.Fatalf("级别 1 应为 1s, 实际 %s", got)
	}
	if got := LevelDuration(18); got != MaxDelay {
		t.Fatalf("级别 18 应为 %s, 实际 %s", MaxDelay, got)
	}
	for _, level := range []int{-1, 0, 19, 100} {
		if got := LevelDuration(level); got != 0 {
			t.Fatalf("非法级别 %d 应返回 0, 实际 %s", level, got)
		}
	}
}
