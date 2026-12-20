// Command server 启动私信 demo 的 HTTP 服务。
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

	"im-demo/internal/api"
	"im-demo/internal/config"
	"im-demo/internal/gateway"
	"im-demo/internal/idgen"
	"im-demo/internal/im"
	"im-demo/internal/store"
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
//  3. 组装 store / gateway / service / handler 各层
//  4. 启动重推 worker(配置关闭时跳过, 便于观察「只靠推送会不会丢」)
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
	st, err := store.New(db)
	if err != nil {
		return err
	}
	routes, err := store.NewRouteTable(rdb, cfg.Gateway.RouteTTL.Std())
	if err != nil {
		return err
	}
	gw, err := gateway.New(routes, gateway.Options{
		InstanceID:        cfg.Gateway.InstanceID,
		HeartbeatInterval: cfg.Gateway.HeartbeatInterval.Std(),
		SendBuffer:        cfg.Gateway.SendBuffer,
	}, logger)
	if err != nil {
		return err
	}
	ids, err := idgen.New(cfg.IM.NodeID)
	if err != nil {
		return err
	}
	svc, err := im.NewService(st, st, st, gw, ids, im.Options{
		MaxContentLen:   cfg.IM.MaxContentLen,
		SyncPageSize:    cfg.IM.SyncPageSize,
		HistoryPageSize: cfg.IM.HistoryPageSize,
	}, logger)
	if err != nil {
		return err
	}

	// 步骤 4: 重推 worker
	workerCtx, stopWorkers := context.WithCancel(context.Background())
	defer stopWorkers()
	redeliver, err := startRedeliver(workerCtx, cfg, st, gw, logger)
	if err != nil {
		return err
	}

	// 步骤 5: 启动服务并等待退出信号
	handler := api.NewHandler(svc, gw, routes, st, cfg.IM.RequestTimeout.Std(), logger)
	srv := &http.Server{
		Addr:        cfg.Server.Addr,
		Handler:     handler.Routes(),
		ReadTimeout: cfg.Server.ReadTimeout.Std(),
		// 这里刻意不设 WriteTimeout: /connect 是 SSE 长连接, 一旦设了写超时,
		// 连接会被 net/http 定期掐断, 客户端就得不停重连。
		// 想防慢客户端的话, 该用 ReadHeaderTimeout 加 IdleTimeout, 而不是 WriteTimeout。
		IdleTimeout: 120 * time.Second,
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
		// SSE 长连接不会自己结束, Shutdown 多半会等到超时, 这属于预期行为。
		// 没关系: 客户端重连后 sync 一次就能对齐, 关闭期间的消息一条都不会少。
		logger.Warn("优雅关闭超时, 长连接被强制断开", slog.String("err", err.Error()))
	}

	stopWorkers()
	if redeliver != nil {
		redeliver.Wait()
	}
	logger.Info("服务已退出")
	return nil
}

// startRedeliver 启动重推 worker, 未启用时返回 nil。
func startRedeliver(
	ctx context.Context,
	cfg *config.Config,
	pending im.PendingStore,
	pusher im.Pusher,
	logger *slog.Logger,
) (*im.Redeliver, error) {
	if !cfg.Redeliver.Enabled {
		logger.Warn("重推 worker 未启用, 推送丢失的消息只能等客户端 sync 时补齐")
		return nil, nil
	}

	r, err := im.NewRedeliver(pending, pusher, im.RedeliverOptions{
		Interval:     cfg.Redeliver.Interval.Std(),
		AckTimeout:   cfg.Redeliver.AckTimeout.Std(),
		MaxPushCount: cfg.Redeliver.MaxPushCount,
		BatchSize:    cfg.Redeliver.BatchSize,
	}, logger)
	if err != nil {
		return nil, err
	}
	r.Start(ctx)
	return r, nil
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
