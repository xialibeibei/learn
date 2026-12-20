// Command server 启动秒杀 demo 的 HTTP 服务。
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
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/apache/rocketmq-client-go/v2/rlog"
	_ "github.com/go-sql-driver/mysql"
	"github.com/redis/go-redis/v9"

	"seckill-demo/internal/api"
	"seckill-demo/internal/config"
	"seckill-demo/internal/mq"
	"seckill-demo/internal/payment"
	"seckill-demo/internal/seckill"
	"seckill-demo/internal/store"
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
//  4. 预热库存, 失败只告警不阻断(可通过 /admin/preheat 手动补)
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
	stock, err := store.NewRedisStock(rdb)
	if err != nil {
		return err
	}
	repo, err := store.NewOrderRepo(db)
	if err != nil {
		return err
	}
	svc, err := seckill.NewService(stock, repo, seckill.Options{
		SoldOutFlagTTL: cfg.Seckill.SoldOutFlagTTL.Std(),
		PayExpire:      cfg.Seckill.PayExpire.Std(),
	}, logger)
	if err != nil {
		return err
	}
	// 装配异步削峰链路(未启用时跳过, 同步与对照模式仍可用)
	stopAsync, err := setupAsync(cfg, svc, rdb, logger)
	if err != nil {
		return err
	}
	defer stopAsync()

	// 关单队列在这里创建而不是在 setupClosing 里, 因为支付链路也要用它:
	// 支付成功后要顺手把关单任务摘掉
	queue, err := store.NewClosingQueue(rdb)
	if err != nil {
		return err
	}

	// 装配支付链路。它必须早于关单链路: 关单前要拿它去跟渠道对账
	paySvc, chaos, err := setupPayment(cfg, db, repo, rdb, queue, logger)
	if err != nil {
		return err
	}

	// 装配超时关单链路。必须在 setupAsync 之后: 消费端落库成功后要登记关单任务
	stopClosing, err := setupClosing(cfg, svc, repo, rdb, queue, paySvc, logger)
	if err != nil {
		return err
	}
	defer stopClosing()

	handler := api.NewHandler(svc, cfg.Seckill.ActivityID, cfg.Seckill.RequestTimeout.Std(), logger)
	if paySvc != nil {
		handler.EnablePayment(paySvc, chaos)
	}

	// 步骤 4: 预热库存
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	if _, err := svc.Preheat(ctx, cfg.Seckill.ActivityID); err != nil {
		// 预热失败不阻断启动: 服务起来后可以调 /admin/preheat 补,
		// 而且此时下单会因 STOCK_NOT_INIT 被拒绝, 不会超卖
		logger.Warn("库存预热失败, 请稍后手动调用 /admin/preheat",
			slog.String("err", err.Error()))
	}
	cancel()

	// 步骤 5: 启动服务并等待退出信号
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
	logger.Info("服务已退出")
	return nil
}

// setupAsync 装配 MQ 削峰链路, 返回用于释放资源的函数。
//
// 这里是 mq 包与 seckill 包唯一的交汇点: mq 不认识业务, 业务也不认识 RocketMQ,
// 两边都只依赖各自定义的小接口, 在这里被拼起来。
//
// 完整流程:
//  1. 未启用则直接返回空操作
//  2. 调低客户端日志级别, 避免压测时刷屏
//  3. 创建结果存储与生产者, 生产者带启动重试(RocketMQ 容器启动慢)
//  4. 开启服务的异步能力
//  5. 创建并启动消费者, 把业务 Ack 翻译成 MQ 的消费结论
func setupAsync(cfg *config.Config, svc *seckill.Service, rdb *redis.Client, logger *slog.Logger) (func(), error) {
	noop := func() {}

	// 步骤 1: 未启用
	if !cfg.RocketMQ.Enabled {
		logger.Warn("RocketMQ 未启用, mode=async 的请求将被拒绝")
		return noop, nil
	}

	// 步骤 2: 收敛客户端日志
	rlog.SetLogLevel(cfg.RocketMQ.LogLevel)

	// 步骤 3: 结果存储与生产者
	results, err := store.NewResultStore(rdb, cfg.RocketMQ.ResultTTL.Std())
	if err != nil {
		return noop, err
	}

	producer, err := startProducerWithRetry(cfg, mq.ProducerConfig{
		NameServers: cfg.RocketMQ.NameServers,
		Group:       cfg.RocketMQ.ProducerGroup,
		Topic:       cfg.RocketMQ.Topic,
		SendTimeout: cfg.RocketMQ.SendTimeout.Std(),
		Retry:       cfg.RocketMQ.SendRetry,
	}, logger)
	if err != nil {
		return noop, err
	}

	// 步骤 4: 开启异步能力
	if err := svc.EnableAsync(producer, results); err != nil {
		_ = producer.Close()
		return noop, err
	}

	// 步骤 5: 消费者
	worker, err := seckill.NewWorker(svc, cfg.RocketMQ.MaxReconsumeTimes, logger)
	if err != nil {
		_ = producer.Close()
		return noop, err
	}

	consumer, err := mq.NewConsumer(mq.ConsumerConfig{
		NameServers:       cfg.RocketMQ.NameServers,
		Group:             cfg.RocketMQ.ConsumerGroup,
		Topic:             cfg.RocketMQ.Topic,
		Goroutines:        cfg.RocketMQ.ConsumeGoroutines,
		MaxReconsumeTimes: cfg.RocketMQ.MaxReconsumeTimes,
		ConsumeTimeout:    cfg.RocketMQ.ConsumeTimeout.Std(),
	}, func(ctx context.Context, body []byte, reconsumeTimes int32) mq.Ack {
		if worker.Handle(ctx, body, reconsumeTimes) == seckill.AckRetry {
			return mq.AckRetry
		}
		return mq.AckSuccess
	})
	if err != nil {
		_ = producer.Close()
		return noop, err
	}
	if err := consumer.Start(); err != nil {
		_ = producer.Close()
		return noop, err
	}

	logger.Info("MQ 削峰链路已就绪",
		slog.String("topic", cfg.RocketMQ.Topic),
		slog.Int("consumeGoroutines", cfg.RocketMQ.ConsumeGoroutines))

	return func() {
		// 先停消费者再停生产者: 反过来会让已投递的消息暂时无人消费
		if err := consumer.Close(); err != nil {
			logger.Warn("关闭消费者失败", slog.String("err", err.Error()))
		}
		if err := producer.Close(); err != nil {
			logger.Warn("关闭生产者失败", slog.String("err", err.Error()))
		}
	}, nil
}

// setupClosing 装配超时关单链路, 返回用于释放资源的函数。
//
// 关单有两条通道, 这里把它们都拉起来:
//
//	延迟消息  到期即触发, 及时, 但依赖 MQ 可靠
//	ZSET 扫描 不依赖 MQ, 是正确性的最终保证
//
// 只有 rocketmq.enabled 为 true 时才会有延迟消息通道; 否则只剩扫描通道,
// 关单依然正确, 只是延迟等于 closing.scanInterval。
//
// 完整流程:
//  1. 未启用则直接返回空操作
//  2. 创建 ZSET 关单队列, 这是必需的兜底通道
//  3. rocketmq 启用时创建关单专用生产者(独立 topic, 不与下单混用)
//  4. 开启服务的关单能力, 让落库成功后自动登记关单任务
//  5. 创建关单执行器, 它是两条通道共用的核心逻辑
//  6. rocketmq 启用时挂上延迟消息消费者
//  7. 启动兜底扫描协程
func setupClosing(
	cfg *config.Config, svc *seckill.Service, repo *store.OrderRepo,
	rdb *redis.Client, queue *store.ClosingQueue,
	paySvc *seckill.PaymentService, logger *slog.Logger,
) (func(), error) {
	noop := func() {}

	// 步骤 1: 未启用
	if !cfg.Closing.Enabled {
		logger.Warn("超时关单未启用, 未支付订单占用的库存不会被回补")
		return noop, nil
	}

	// 步骤 3: 关单专用生产者
	var closeProducer *mq.Producer
	var err error
	if cfg.RocketMQ.Enabled {
		closeProducer, err = startProducerWithRetry(cfg, mq.ProducerConfig{
			NameServers: cfg.RocketMQ.NameServers,
			Group:       cfg.Closing.ProducerGroup,
			Topic:       cfg.Closing.Topic,
			SendTimeout: cfg.RocketMQ.SendTimeout.Std(),
			Retry:       cfg.RocketMQ.SendRetry,
		}, logger)
		if err != nil {
			return noop, err
		}
	}

	// 步骤 4: 开启关单能力
	//
	// closeProducer 为 nil 时这里传的接口值也必须是 nil, 不能是「装了 nil 指针的接口」,
	// 否则 s.closePublisher != nil 会成立, 调用时 panic —— Go 里的经典陷阱。
	var publisher seckill.ClosePublisher
	if closeProducer != nil {
		publisher = closeProducer
	}
	if err := svc.EnableClosing(queue, publisher); err != nil {
		closeQuietly(closeProducer, logger)
		return noop, err
	}

	// 步骤 5: 关单执行器
	closer, err := seckill.NewCloser(svc, queue, logger)
	if err != nil {
		closeQuietly(closeProducer, logger)
		return noop, err
	}

	// 关单前与渠道对账。本地「未支付」只代表我们没收到回调,
	// 不查渠道就关单, 迟早会把用户已经付过钱的订单关掉
	if paySvc != nil && cfg.Payment.CheckBeforeClose {
		if err := closer.EnableChannelCheck(paySvc); err != nil {
			closeQuietly(closeProducer, logger)
			return noop, err
		}
	} else {
		logger.Warn("关单前未开启渠道对账, 可能误关用户已支付的订单")
	}

	// 步骤 6: 延迟消息消费者
	var closeConsumer *mq.Consumer
	if closeProducer != nil {
		worker, err := seckill.NewCloseWorker(closer, closeProducer, cfg.RocketMQ.MaxReconsumeTimes, logger)
		if err != nil {
			closeQuietly(closeProducer, logger)
			return noop, err
		}
		closeConsumer, err = mq.NewConsumer(mq.ConsumerConfig{
			NameServers:       cfg.RocketMQ.NameServers,
			Group:             cfg.Closing.ConsumerGroup,
			Topic:             cfg.Closing.Topic,
			Goroutines:        cfg.RocketMQ.ConsumeGoroutines,
			MaxReconsumeTimes: cfg.RocketMQ.MaxReconsumeTimes,
			ConsumeTimeout:    cfg.RocketMQ.ConsumeTimeout.Std(),
		}, func(ctx context.Context, body []byte, reconsumeTimes int32) mq.Ack {
			if worker.Handle(ctx, body, reconsumeTimes) == seckill.AckRetry {
				return mq.AckRetry
			}
			return mq.AckSuccess
		})
		if err != nil {
			closeQuietly(closeProducer, logger)
			return noop, err
		}
		if err := closeConsumer.Start(); err != nil {
			closeQuietly(closeProducer, logger)
			return noop, err
		}
	}

	// 步骤 7: 兜底扫描
	scanner, err := seckill.NewScanner(closer, queue, seckill.ScannerConfig{
		ActivityID: cfg.Seckill.ActivityID,
		Interval:   cfg.Closing.ScanInterval.Std(),
		Batch:      cfg.Closing.ScanBatch,
		Lease:      cfg.Closing.ScanLease.Std(),
	}, logger)
	if err != nil {
		if closeConsumer != nil {
			_ = closeConsumer.Close()
		}
		closeQuietly(closeProducer, logger)
		return noop, err
	}

	// 步骤 8: DB 扫表兜底
	sweeper, err := buildSweeper(cfg, closer, repo, rdb, logger)
	if err != nil {
		if closeConsumer != nil {
			_ = closeConsumer.Close()
		}
		closeQuietly(closeProducer, logger)
		return noop, err
	}

	scanCtx, stopScan := context.WithCancel(context.Background())
	scanDone := make(chan struct{})
	go func() {
		defer close(scanDone)
		scanner.Run(scanCtx)
	}()

	sweepDone := make(chan struct{})
	go func() {
		defer close(sweepDone)
		if sweeper != nil {
			sweeper.Run(scanCtx)
		}
	}()

	logger.Info("超时关单链路已就绪",
		slog.String("payExpire", cfg.Seckill.PayExpire.Std().String()),
		slog.String("scanInterval", cfg.Closing.ScanInterval.Std().String()),
		slog.Bool("delayMessage", closeProducer != nil),
		slog.Bool("dbSweep", sweeper != nil))

	return func() {
		// 先停扫描再停 MQ: 扫描协程正在用 Redis 和 DB, 但不依赖 MQ,
		// 所以顺序上先让它退出, 避免它在收尾时又去投续投消息
		stopScan()
		<-scanDone
		<-sweepDone
		if closeConsumer != nil {
			if err := closeConsumer.Close(); err != nil {
				logger.Warn("关闭关单消费者失败", slog.String("err", err.Error()))
			}
		}
		closeQuietly(closeProducer, logger)
	}, nil
}

// setupPayment 装配支付链路, 未启用时返回 nil。
//
// 完整流程:
//  1. 未启用则直接返回, 支付相关接口会统一返回 501
//  2. 建支付流水仓储
//  3. 建回调签名器, 密钥太短会在这里直接拦下
//  4. 建模拟支付渠道
//  5. 组装支付服务
//
// 返回的第二个值是故障注入句柄, 只有模拟渠道才有, 用于演示「渠道查不通时不关单」。
func setupPayment(
	cfg *config.Config, db *sql.DB, repo *store.OrderRepo,
	rdb *redis.Client, queue *store.ClosingQueue, logger *slog.Logger,
) (*seckill.PaymentService, api.ChannelChaos, error) {
	// 步骤 1: 未启用
	if !cfg.Payment.Enabled {
		logger.Warn("支付链路未启用, 订单只能靠超时关单结束")
		return nil, nil, nil
	}

	// 步骤 2: 支付流水仓储
	payments, err := store.NewPaymentRepo(db)
	if err != nil {
		return nil, nil, err
	}

	// 步骤 3: 签名器
	signer, err := payment.NewSigner(cfg.Payment.NotifySecret)
	if err != nil {
		return nil, nil, err
	}
	if cfg.Payment.NotifySecret == "demo-notify-secret-change-me" {
		logger.Warn("正在使用内置的演示用验签密钥, 生产环境务必通过 SECKILL_PAYMENT_NOTIFY_SECRET 覆盖")
	}

	// 步骤 4: 模拟渠道
	gateway, err := payment.NewMockGateway(rdb, cfg.Payment.ChannelTTL.Std())
	if err != nil {
		return nil, nil, err
	}

	// 步骤 5: 支付服务
	paySvc, err := seckill.NewPaymentService(seckill.PaymentServiceConfig{
		Payments: payments,
		Orders:   repo,
		Gateway:  gateway,
		Signer:   signer,
		Queue:    queue,
		MaxSkew:  cfg.Payment.MaxSkew.Std(),
		Logger:   logger,
	})
	if err != nil {
		return nil, nil, err
	}

	logger.Info("支付链路已就绪",
		slog.String("channel", gateway.Name()),
		slog.Bool("checkBeforeClose", cfg.Payment.CheckBeforeClose))
	return paySvc, gateway, nil
}

// buildSweeper 构造 DB 扫表兜底器, 未启用时返回 nil。
//
// 这是关单的第三条通道, 修复前两条通道都没登记上的订单。它需要一把
// 扫表锁来避免多实例重复扫同一张表 —— 那只是负载优化, 关单的正确性
// 仍然由 CloseOrder 的条件更新保证。
func buildSweeper(cfg *config.Config, closer *seckill.Closer, repo *store.OrderRepo, rdb *redis.Client, logger *slog.Logger) (*seckill.DBSweeper, error) {
	if !cfg.Closing.DBSweep.Enabled {
		logger.Warn("关单 DB 扫表兜底未启用, 两条通道都登记失败的订单不会被修复")
		return nil, nil
	}

	lock, err := store.NewSweepLock(rdb, cfg.Seckill.ActivityID, cfg.Closing.DBSweep.LockTTL.Std())
	if err != nil {
		return nil, err
	}
	return seckill.NewDBSweeper(closer, repo, lock, seckill.SweeperConfig{
		ActivityID: cfg.Seckill.ActivityID,
		Interval:   cfg.Closing.DBSweep.Interval.Std(),
		Batch:      cfg.Closing.DBSweep.Batch,
		Grace:      cfg.Closing.DBSweep.Grace.Std(),
		LockTTL:    cfg.Closing.DBSweep.LockTTL.Std(),
	}, logger)
}

// closeQuietly 关闭生产者并把失败降级为告警。
func closeQuietly(p *mq.Producer, logger *slog.Logger) {
	if p == nil {
		return
	}
	if err := p.Close(); err != nil {
		logger.Warn("关闭生产者失败", slog.String("err", err.Error()))
	}
}

// startProducerWithRetry 带重试地启动生产者。
//
// RocketMQ 的 broker 从容器启动到能对外服务通常要几十秒, 而 docker-compose
// 的 depends_on 只能保证容器起来、保证不了服务可用, 所以这里必须自己重试。
func startProducerWithRetry(cfg *config.Config, pcfg mq.ProducerConfig, logger *slog.Logger) (*mq.Producer, error) {
	attempts := cfg.RocketMQ.StartupRetry
	if attempts < 1 {
		attempts = 1
	}
	backoff := cfg.RocketMQ.StartupBackoff.Std()

	var lastErr error
	for i := 1; i <= attempts; i++ {
		p, err := mq.NewProducer(pcfg)
		if err == nil {
			return p, nil
		}
		lastErr = err
		logger.Warn("连接 RocketMQ 失败, 稍后重试",
			slog.Int("attempt", i),
			slog.Int("maxAttempts", attempts),
			slog.String("err", err.Error()))
		if i < attempts {
			time.Sleep(backoff)
		}
	}
	return nil, fmt.Errorf("连接 RocketMQ 失败, 已重试 %d 次: %w", attempts, lastErr)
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
