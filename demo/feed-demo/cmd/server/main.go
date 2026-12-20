// Command server 启动 feed demo 的 HTTP 服务。
//
// 用法:
//
//	go run ./cmd/server -config ./config.yaml
package main

import (
	"context"
	"database/sql"
	"errors"
	"flag"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	_ "github.com/go-sql-driver/mysql"
	"github.com/redis/go-redis/v9"

	"feed-demo/internal/api"
	"feed-demo/internal/config"
	"feed-demo/internal/feed"
	"feed-demo/internal/idgen"
	"feed-demo/internal/store"
)

func main() {
	if err := run(); err != nil {
		slog.Error("服务启动失败", slog.String("err", err.Error()))
		os.Exit(1)
	}
}

// run 完成服务的装配与启动。
//
// 完整流程:
//  1. 解析命令行参数并加载配置
//  2. 初始化 MySQL 与 Redis 连接, 并做连通性探测
//  3. 组装 store / service / handler 三层
//  4. 启动扩散 worker(配置关闭时跳过, 便于观察「任务已入库但未扩散」的中间态)
//  5. 启动 HTTP 服务并监听退出信号, 做优雅关闭
func run() error {
	// 步骤 1: 参数与配置
	configPath := flag.String("config", "./config.yaml", "配置文件路径")
	flag.Parse()

	logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))
	slog.SetDefault(logger)

	cfg, err := config.Load(*configPath)
	if err != nil {
		return err
	}
	logger.Info("配置加载完成", slog.String("config", cfg.String()))

	// 步骤 2: 初始化依赖
	db, err := openMySQL(cfg)
	if err != nil {
		return err
	}
	defer func() { _ = db.Close() }()

	rdb, err := openRedis(cfg)
	if err != nil {
		return err
	}
	defer func() { _ = rdb.Close() }()

	// 步骤 3: 组装各层
	timeline, err := store.NewTimeline(rdb, cfg.Feed.InboxMaxLen, cfg.Feed.OutboxMaxLen)
	if err != nil {
		return err
	}
	relationRepo, err := store.NewRelationRepo(db)
	if err != nil {
		return err
	}
	// 「我关注的大 V 列表」是读时间线路径上唯一一次数据库访问, 给它套一层缓存。
	// 关注/取关会主动失效, 所以这里的 TTL 只是兜底。
	relations, err := store.NewCachedRelation(relationRepo, rdb, cfg.Feed.BigVCacheTTL.Std())
	if err != nil {
		return err
	}
	videos, err := store.NewVideoRepo(db)
	if err != nil {
		return err
	}
	tasks, err := store.NewTaskRepo(db)
	if err != nil {
		return err
	}
	ids, err := idgen.New(cfg.Feed.NodeID)
	if err != nil {
		return err
	}

	svc, err := feed.NewService(timeline, relations, videos, tasks, ids, feed.Options{
		BigVFansThreshold: cfg.Feed.BigVFansThreshold,
		PageSize:          cfg.Feed.PageSize,
		MaxBigVPerRead:    cfg.Feed.MaxBigVPerRead,
		BackfillCount:     cfg.Feed.BackfillCount,
		InboxMaxLen:       cfg.Feed.InboxMaxLen,
		RebuildMaxAuthors: cfg.Feed.RebuildMaxAuthors,
		RebuildPerAuthor:  cfg.Feed.RebuildPerAuthor,
	}, logger)
	if err != nil {
		return err
	}

	// 已读去重是可插拔能力: 关掉之后时间线照常工作, 只是用户会反复刷到同一批内容
	var seen *store.SeenStore
	if cfg.Feed.SeenFilterEnabled {
		seen, err = store.NewSeenStore(rdb, cfg.Feed.SeenTTL.Std(), cfg.Feed.SeenMaxLen)
		if err != nil {
			return err
		}
		if err := svc.EnableSeenFilter(seen); err != nil {
			return err
		}
		logger.Info("已读去重已启用",
			slog.String("ttl", cfg.Feed.SeenTTL.Std().String()),
			slog.Int64("maxLen", cfg.Feed.SeenMaxLen))
	} else {
		logger.Warn("已读去重未启用, 下拉刷新会反复刷到同一批内容")
	}

	// 步骤 4: 扩散 worker
	workerCtx, stopWorkers := context.WithCancel(context.Background())
	defer stopWorkers()
	fanout, err := startFanout(workerCtx, cfg, timeline, relations, tasks, logger)
	if err != nil {
		return err
	}

	// 步骤 5: 启动服务并等待退出信号
	handler := api.NewHandler(svc, timeline, seenCleaner(seen), cfg.Feed.RequestTimeout.Std(), logger)
	srv := &http.Server{
		Addr:         cfg.Server.Addr,
		Handler:      handler.Routes(),
		ReadTimeout:  cfg.Server.ReadTimeout.Std(),
		WriteTimeout: cfg.Server.WriteTimeout.Std(),
	}

	errCh := make(chan error, 1)
	go func() {
		logger.Info("HTTP 服务已启动", slog.String("addr", cfg.Server.Addr))
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
	}()

	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)

	select {
	case err := <-errCh:
		return err
	case sig := <-quit:
		logger.Info("收到退出信号, 开始优雅关闭", slog.String("signal", sig.String()))
	}

	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), cfg.Server.ShutdownTimeout.Std())
	defer shutdownCancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		return err
	}

	// 先停 HTTP 再停 worker: 反过来的话, 关闭窗口内新审核的视频会没人扩散。
	// worker 退出时进行中的任务会停在断点上, 由 staleAfter 机制在重启后回收续跑。
	stopWorkers()
	if fanout != nil {
		fanout.Wait()
	}
	logger.Info("服务已退出")
	return nil
}

// seenCleaner 把可能为 nil 的具体类型安全地转成接口。
//
// 直接把 nil 的 *store.SeenStore 赋给接口, 得到的是「非 nil 接口包着 nil 指针」,
// 后续的 `if h.seen == nil` 判断会失效, 这是 Go 里很经典的一个坑。
func seenCleaner(s *store.SeenStore) api.SeenCleaner {
	if s == nil {
		return nil
	}
	return s
}

// startFanout 启动扩散 worker, 未启用时返回 nil。
func startFanout(
	ctx context.Context,
	cfg *config.Config,
	timeline feed.FanoutTimeline,
	relations feed.FanoutRelation,
	tasks feed.FanoutTasks,
	logger *slog.Logger,
) (*feed.Fanout, error) {
	if !cfg.Fanout.Enabled {
		logger.Warn("扩散 worker 未启用, 审核通过的视频只会进作者发件箱, 不会进粉丝收件箱")
		return nil, nil
	}

	f, err := feed.NewFanout(timeline, relations, tasks, feed.FanoutOptions{
		Workers:        cfg.Fanout.Workers,
		BatchSize:      cfg.Fanout.BatchSize,
		BatchInterval:  cfg.Fanout.BatchInterval.Std(),
		PollInterval:   cfg.Fanout.PollInterval.Std(),
		MaxRetry:       cfg.Fanout.MaxRetry,
		OnlyActiveFans: cfg.Fanout.OnlyActiveFans,
		// 僵尸任务回收阈值取轮询间隔的若干倍, 太短会让正常运行的长任务被反复抢走
		StaleAfter: 30 * time.Second,
	}, logger)
	if err != nil {
		return nil, err
	}
	f.Start(ctx)
	return f, nil
}

// openMySQL 建立数据库连接池并做连通性探测。
func openMySQL(cfg *config.Config) (*sql.DB, error) {
	db, err := sql.Open("mysql", cfg.MySQL.DSN)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(cfg.MySQL.MaxOpenConns)
	db.SetMaxIdleConns(cfg.MySQL.MaxIdleConns)
	db.SetConnMaxLifetime(cfg.MySQL.ConnMaxLifetime.Std())

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, err
	}
	return db, nil
}

// openRedis 建立 Redis 连接并做连通性探测。
func openRedis(cfg *config.Config) (*redis.Client, error) {
	rdb := redis.NewClient(&redis.Options{
		Addr:         cfg.Redis.Addr,
		Password:     cfg.Redis.Password,
		DB:           cfg.Redis.DB,
		PoolSize:     cfg.Redis.PoolSize,
		DialTimeout:  cfg.Redis.DialTimeout.Std(),
		ReadTimeout:  cfg.Redis.ReadTimeout.Std(),
		WriteTimeout: cfg.Redis.WriteTimeout.Std(),
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := rdb.Ping(ctx).Err(); err != nil {
		_ = rdb.Close()
		return nil, err
	}
	return rdb, nil
}
