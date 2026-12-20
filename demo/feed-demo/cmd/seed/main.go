// Command seed 为 feed demo 造一批可复现的实验数据。
//
// 用法:
//
//	go run ./cmd/seed -config ./config.yaml -fans 5000 -active-ratio 0.6
//
// 造出来的数据结构:
//
//	1        观众, 关注了下面两个作者, 用它来看关注流
//	1001     普通作者, 真实粉丝数 = -fans, 走写扩散
//	2001     大 V,    粉丝数被人为写成 -bigv-fans(远超阈值), 走读扩散
//	100001.. 粉丝, 其中 -active-ratio 比例被标记为活跃
//
// 大 V 的 fans_count 与真实粉丝行数刻意不一致, 这样既能让它被判定为大 V,
// 又不用真的插入两千万行数据。
package main

import (
	"context"
	"database/sql"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"time"

	_ "github.com/go-sql-driver/mysql"

	"feed-demo/internal/config"
)

// 固定的实验用 ID, 与 README 中的验证步骤一一对应。
const (
	viewerID       int64 = 1
	normalAuthorID int64 = 1001
	bigVAuthorID   int64 = 2001
	fanIDBase      int64 = 100000
)

// batchRows 是单条 INSERT 携带的行数。
//
// 太小则往返次数多, 太大则单条 SQL 超过 max_allowed_packet, 500 是个稳妥值。
const batchRows = 500

func main() {
	if err := run(); err != nil {
		slog.Error("造数失败", slog.String("err", err.Error()))
		os.Exit(1)
	}
}

// run 执行造数。
//
// 完整流程:
//  1. 加载配置并连接数据库
//  2. 清空历史数据(可关闭)
//  3. 批量插入用户
//  4. 批量插入关注关系与粉丝关系
//  5. 修正粉丝数, 让大 V 越过阈值
func run() error {
	// 步骤 1
	configPath := flag.String("config", "./config.yaml", "配置文件路径")
	fans := flag.Int64("fans", 5000, "每个作者的真实粉丝数")
	activeRatio := flag.Float64("active-ratio", 0.6, "活跃粉丝占比, 用于演示扩散时的僵尸粉丝过滤")
	bigVFans := flag.Int64("bigv-fans", 20_000_000, "大 V 的粉丝数(仅写进计数字段, 不真的造这么多行)")
	truncate := flag.Bool("truncate", true, "造数前是否清空历史数据")
	flag.Parse()

	if *fans <= 0 {
		return fmt.Errorf("-fans 必须大于 0, 当前 %d", *fans)
	}
	if *activeRatio < 0 || *activeRatio > 1 {
		return fmt.Errorf("-active-ratio 必须在 0~1 之间, 当前 %v", *activeRatio)
	}

	logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))
	cfg, err := config.Load(*configPath)
	if err != nil {
		return err
	}

	db, err := sql.Open("mysql", cfg.MySQL.DSN)
	if err != nil {
		return fmt.Errorf("连接数据库失败: %w", err)
	}
	defer func() { _ = db.Close() }()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	if err := db.PingContext(ctx); err != nil {
		return fmt.Errorf("数据库不可达: %w", err)
	}

	// 步骤 2
	if *truncate {
		for _, t := range []string{"t_fanout_task", "t_video", "t_fan", "t_follow", "t_user"} {
			if _, err := db.ExecContext(ctx, "TRUNCATE TABLE "+t); err != nil {
				return fmt.Errorf("清空表 %s 失败: %w", t, err)
			}
		}
		logger.Info("已清空历史数据")
	}

	start := time.Now()

	// 步骤 3
	if err := insertUsers(ctx, db, *fans, *activeRatio); err != nil {
		return err
	}
	logger.Info("用户已写入", slog.Int64("fans", *fans), slog.Float64("activeRatio", *activeRatio))

	// 步骤 4
	activeFans, err := insertRelations(ctx, db, *fans, *activeRatio)
	if err != nil {
		return err
	}
	logger.Info("关系链已写入", slog.Int64("activeFans", activeFans))

	// 步骤 5
	if err := fixFansCount(ctx, db, *fans, *bigVFans); err != nil {
		return err
	}

	logger.Info("造数完成",
		slog.String("cost", time.Since(start).String()),
		slog.Int64("viewer", viewerID),
		slog.Int64("normalAuthor", normalAuthorID),
		slog.Int64("bigVAuthor", bigVAuthorID),
		slog.Int64("normalAuthorFans", *fans+1),
		slog.Int64("bigVFansCount", *bigVFans),
		slog.Int64("activeFans", activeFans))
	logger.Info("接下来可以试试",
		slog.String("1", `curl -X POST localhost:8081/videos -d '{"authorId":1001,"title":"普通作者"}'`),
		slog.String("2", `curl -X POST localhost:8081/videos/approve -d '{"videoId":<上一步返回的 id>}'`),
		slog.String("3", `curl "localhost:8081/feed?userId=1"`))
	return nil
}

// insertUsers 批量插入观众、两个作者和全部粉丝。
func insertUsers(ctx context.Context, db *sql.DB, fans int64, activeRatio float64) error {
	fixed := []struct {
		id   int64
		name string
	}{
		{viewerID, "观众"},
		{normalAuthorID, "普通作者"},
		{bigVAuthorID, "大V作者"},
	}
	for _, u := range fixed {
		if _, err := db.ExecContext(ctx,
			`INSERT IGNORE INTO t_user (id, nickname, fans_count, active_flag) VALUES (?, ?, 0, 1)`,
			u.id, u.name); err != nil {
			return fmt.Errorf("写入用户 %d 失败: %w", u.id, err)
		}
	}

	// 活跃标记按比例分配: 前 activeRatio 比例的粉丝为活跃, 其余为僵尸粉丝。
	// 用固定规则而不是随机数, 是为了让实验结果可复现。
	activeUntil := int64(float64(fans) * activeRatio)

	return inBatches(fans, func(from, to int64) error {
		var b strings.Builder
		b.WriteString(`INSERT IGNORE INTO t_user (id, nickname, fans_count, active_flag) VALUES `)
		args := make([]any, 0, (to-from+1)*3)
		for i := from; i <= to; i++ {
			if i > from {
				b.WriteByte(',')
			}
			b.WriteString("(?,?,0,?)")
			active := 0
			if i <= activeUntil {
				active = 1
			}
			args = append(args, fanIDBase+i, fmt.Sprintf("粉丝%d", i), active)
		}
		if _, err := db.ExecContext(ctx, b.String(), args...); err != nil {
			return fmt.Errorf("批量写入粉丝用户失败: %w", err)
		}
		return nil
	})
}

// insertRelations 批量写入关注表与粉丝表, 返回活跃粉丝数。
//
// 两张表都要写: t_follow 回答「我关注了谁」, t_fan 回答「谁关注了我」,
// 它们的分片键正好相反, 少写一张就会有一侧查询变成跨分片扫描。
func insertRelations(ctx context.Context, db *sql.DB, fans int64, activeRatio float64) (int64, error) {
	// 观众关注两个作者, 它是验证推拉结合的主视角
	for _, author := range []int64{normalAuthorID, bigVAuthorID} {
		if _, err := db.ExecContext(ctx,
			`INSERT IGNORE INTO t_follow (follower_id, followee_id) VALUES (?, ?)`,
			viewerID, author); err != nil {
			return 0, fmt.Errorf("写入观众关注关系失败: %w", err)
		}
		if _, err := db.ExecContext(ctx,
			`INSERT IGNORE INTO t_fan (followee_id, follower_id, active_flag) VALUES (?, ?, 1)`,
			author, viewerID); err != nil {
			return 0, fmt.Errorf("写入观众粉丝关系失败: %w", err)
		}
	}

	activeUntil := int64(float64(fans) * activeRatio)
	activeCount := activeUntil + 1 // 加上观众

	err := inBatches(fans, func(from, to int64) error {
		var follow, fan strings.Builder
		follow.WriteString(`INSERT IGNORE INTO t_follow (follower_id, followee_id) VALUES `)
		fan.WriteString(`INSERT IGNORE INTO t_fan (followee_id, follower_id, active_flag) VALUES `)
		followArgs := make([]any, 0, (to-from+1)*4)
		fanArgs := make([]any, 0, (to-from+1)*6)

		for i := from; i <= to; i++ {
			active := 0
			if i <= activeUntil {
				active = 1
			}
			uid := fanIDBase + i
			for j, author := range []int64{normalAuthorID, bigVAuthorID} {
				if i > from || j > 0 {
					follow.WriteByte(',')
					fan.WriteByte(',')
				}
				follow.WriteString("(?,?)")
				fan.WriteString("(?,?,?)")
				followArgs = append(followArgs, uid, author)
				fanArgs = append(fanArgs, author, uid, active)
			}
		}

		if _, err := db.ExecContext(ctx, follow.String(), followArgs...); err != nil {
			return fmt.Errorf("批量写入关注表失败: %w", err)
		}
		if _, err := db.ExecContext(ctx, fan.String(), fanArgs...); err != nil {
			return fmt.Errorf("批量写入粉丝表失败: %w", err)
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return activeCount, nil
}

// fixFansCount 修正两个作者的粉丝数。
//
// 普通作者用真实行数, 大 V 直接写一个远超阈值的数字:
// 判定大 V 靠的是计数字段, 没必要真的造两千万行关系数据。
func fixFansCount(ctx context.Context, db *sql.DB, fans, bigVFans int64) error {
	if _, err := db.ExecContext(ctx,
		`UPDATE t_user SET fans_count = ? WHERE id = ?`, fans+1, normalAuthorID); err != nil {
		return fmt.Errorf("修正普通作者粉丝数失败: %w", err)
	}
	if _, err := db.ExecContext(ctx,
		`UPDATE t_user SET fans_count = ? WHERE id = ?`, bigVFans, bigVAuthorID); err != nil {
		return fmt.Errorf("修正大 V 粉丝数失败: %w", err)
	}
	return nil
}

// inBatches 把 1..total 按 batchRows 切片后逐批执行 fn。
func inBatches(total int64, fn func(from, to int64) error) error {
	for from := int64(1); from <= total; from += batchRows {
		to := from + batchRows - 1
		if to > total {
			to = total
		}
		if err := fn(from, to); err != nil {
			return err
		}
	}
	return nil
}
