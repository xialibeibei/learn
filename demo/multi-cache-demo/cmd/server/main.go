// Command server 启动 multi-cache demo 的 HTTP 服务。
//
// 用法:
//
//	go run ./cmd/server -config ./config.yaml
//
// 起第二个实例(用来观察层间一致性)只需要覆盖两个环境变量:
//
//	MC_SERVER_ADDR=:8084 MC_NODE_ID=node-2 go run ./cmd/server -config ./config.yaml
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

	"multi-cache-demo/internal/api"
	"multi-cache-demo/internal/cache"
	"multi-cache-demo/internal/config"
	"multi-cache-demo/internal/localcache"
	"multi-cache-demo/internal/product"
	"multi-cache-demo/internal/store"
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
//  1. 解析参数并加载配置
//  2. 初始化 MySQL 与 Redis, 做连通性探测
//  3. 初始化 L1 本地缓存与墓碑, 并启动各自的定期清理协程
//  4. 组装 repo -> loader -> broadcaster -> 多级缓存 -> service -> handler
//  5. 订阅失效广播
//  6. 启动 HTTP 服务并监听退出信号, 做优雅关闭
func run() error {
	// 步骤 1
	configPath := flag.String("config", "./config.yaml", "配置文件路径")
	flag.Parse()

	logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))
	slog.SetDefault(logger)

	cfg, err := config.Load(*configPath)
	if err != nil {
		return err
	}
	logger = logger.With(slog.String("node", cfg.Cache.NodeID))
	logger.Info("配置加载完成", slog.String("config", cfg.String()))

	// 步骤 2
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

	bgCtx, stopBackground := context.WithCancel(context.Background())
	defer stopBackground()

	// 步骤 3
	l1, err := localcache.New(localcache.Options{
		MaxEntries: cfg.Cache.L1MaxEntries,
		Shards:     cfg.Cache.L1Shards,
		DefaultTTL: cfg.Cache.L1TTL.Std(),
	})
	if err != nil {
		return err
	}
	tomb, err := localcache.NewTombstone(cfg.Cache.TombstoneWindow.Std())
	if err != nil {
		return err
	}
	// 惰性删除只在 key 被再次访问时触发, 冷 key 过期后会一直占内存,
	// 所以还需要定期清理 —— 和 Redis 需要两套过期机制是同一个道理。
	l1.StartJanitor(bgCtx, cfg.Cache.JanitorInterval.Std())
	tomb.StartJanitor(bgCtx, cfg.Cache.JanitorInterval.Std())

	// 步骤 4
	repo, err := store.NewProductRepo(db, cfg.Demo.DBLatency.Std())
	if err != nil {
		return err
	}
	if cfg.Demo.DBLatency.Std() > 0 {
		logger.Warn("已注入数据库模拟延迟, 仅用于复现慢回源时序问题",
			slog.String("latency", cfg.Demo.DBLatency.Std().String()))
		// 墓碑窗口短于回源耗时的话, 慢回源返回时墓碑已被当作过期清掉,
		// 旧值会直接绕过墓碑写回缓存 —— 墓碑等于没设。
		// 生产上这个窗口应当按回源耗时的 p99 来定, 而不是拍一个「几百毫秒」。
		if cfg.Cache.TombstoneWindow.Std() <= cfg.Demo.DBLatency.Std() {
			logger.Warn("墓碑窗口不足以覆盖回源耗时, 慢回源的旧值会绕过墓碑写回缓存",
				slog.String("tombstoneWindow", cfg.Cache.TombstoneWindow.Std().String()),
				slog.String("dbLatency", cfg.Demo.DBLatency.Std().String()))
		}
	}

	loader, err := product.NewLoader(repo)
	if err != nil {
		return err
	}

	var bc cache.Broadcaster
	if cfg.Cache.BroadcastEnabled {
		bc, err = cache.NewRedisBroadcaster(rdb, cfg.Cache.InvalidateChannel, cfg.Cache.ShardedPubSub, logger)
		if err != nil {
			return err
		}
		defer func() { _ = bc.Close() }()
	} else {
		logger.Warn("失效广播未启用, 其他实例的本地缓存只能等 L1 TTL 到期才会收敛",
			slog.String("l1TTL", cfg.Cache.L1TTL.Std().String()))
	}

	mc, err := cache.New(l1, tomb, rdb, loader, bc, cache.Options{
		NodeID:                cfg.Cache.NodeID,
		L1TTL:                 cfg.Cache.L1TTL.Std(),
		L2TTL:                 cfg.Cache.L2TTL.Std(),
		L2TTLJitter:           cfg.Cache.L2TTLJitter.Std(),
		NullTTL:               cfg.Cache.NullTTL.Std(),
		LoadTimeout:           cfg.Cache.LoadTimeout.Std(),
		DegradeMaxConcurrency: cfg.Cache.DegradeMaxConcurrency,
		L1Enabled:             cfg.Cache.L1Enabled,
		BroadcastEnabled:      cfg.Cache.BroadcastEnabled,
	}, logger)
	if err != nil {
		return err
	}

	svc, err := product.NewService(repo, mc, logger)
	if err != nil {
		return err
	}

	// 步骤 5
	if err := mc.StartInvalidateSubscriber(bgCtx); err != nil {
		return err
	}

	// 步骤 6
	handler, err := api.NewHandler(svc, mc, cfg.Server.RequestTimeout.Std(), logger)
	if err != nil {
		return err
	}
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
	// 先停 HTTP 再停后台协程: 反过来的话, 关闭窗口内的写请求会广播不出去
	stopBackground()
	logger.Info("服务已退出")
	return nil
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
