// Package config 负责加载并校验 seckill demo 的配置。
//
// 加载优先级: 环境变量 > 配置文件 > 内置默认值。
// 所有可变参数都必须走这里, 代码中不允许硬编码地址、端口、超时。
package config

import (
	"fmt"
	"os"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// Duration 是 time.Duration 的包装类型。
//
// yaml.v3 无法直接把 "5s" 这样的字符串解析成 time.Duration,
// 因此这里实现 yaml.Unmarshaler, 让配置文件可以用人类可读的写法。
type Duration time.Duration

// UnmarshalYAML 把 "5s"、"30m" 这类字符串解析为 Duration。
func (d *Duration) UnmarshalYAML(value *yaml.Node) error {
	var s string
	if err := value.Decode(&s); err != nil {
		return fmt.Errorf("时长字段必须是字符串, 如 \"5s\": %w", err)
	}
	parsed, err := time.ParseDuration(s)
	if err != nil {
		return fmt.Errorf("无法解析时长 %q: %w", s, err)
	}
	*d = Duration(parsed)
	return nil
}

// Std 返回标准库的 time.Duration。
func (d Duration) Std() time.Duration { return time.Duration(d) }

// ServerConfig HTTP 服务配置。
type ServerConfig struct {
	Addr            string   `yaml:"addr"`
	ReadTimeout     Duration `yaml:"readTimeout"`
	WriteTimeout    Duration `yaml:"writeTimeout"`
	ShutdownTimeout Duration `yaml:"shutdownTimeout"`
}

// MySQLConfig 数据库连接配置。
type MySQLConfig struct {
	DSN             string   `yaml:"dsn"`
	MaxOpenConns    int      `yaml:"maxOpenConns"`
	MaxIdleConns    int      `yaml:"maxIdleConns"`
	ConnMaxLifetime Duration `yaml:"connMaxLifetime"`
}

// RedisConfig Redis 连接配置。
type RedisConfig struct {
	Addr         string   `yaml:"addr"`
	Password     string   `yaml:"password"`
	DB           int      `yaml:"db"`
	PoolSize     int      `yaml:"poolSize"`
	DialTimeout  Duration `yaml:"dialTimeout"`
	ReadTimeout  Duration `yaml:"readTimeout"`
	WriteTimeout Duration `yaml:"writeTimeout"`
}

// SeckillConfig 秒杀业务配置。
type SeckillConfig struct {
	ActivityID     int64    `yaml:"activityID"`
	SoldOutFlagTTL Duration `yaml:"soldOutFlagTTL"`
	RequestTimeout Duration `yaml:"requestTimeout"`
	// PayExpire 是下单后的支付时限, 超时即关单回补库存。
	//
	// 这个值直接决定库存的周转效率: 配得太长, 不付款的用户会长时间占住库存,
	// 真正想买的人抢不到; 配得太短, 正常用户来不及付款。
	// 电商普遍取 15~30 分钟, demo 里为了便于观察关单效果会配得很短。
	PayExpire Duration `yaml:"payExpire"`
}

// ClosingConfig 超时关单配置。
//
// 连接参数(nameServers、超时、重试)复用 rocketmq 段, 这里只描述关单自己的部分。
// 延迟消息通道额外要求 rocketmq.enabled 为 true; 只开 closing 时退化为
// 纯 ZSET 兜底扫描, 关单依然正确, 只是延迟等于 scanInterval。
type ClosingConfig struct {
	Enabled bool `yaml:"enabled"`
	// Topic 必须与下单 topic 分开: 两者的消费速率、重试策略、积压含义完全不同,
	// 混在一个 topic 里会让关单消息被下单洪峰堵住。
	Topic         string `yaml:"topic"`
	ProducerGroup string `yaml:"producerGroup"`
	ConsumerGroup string `yaml:"consumerGroup"`
	// ScanInterval 是兜底扫描间隔, 决定关单的最坏延迟
	ScanInterval Duration `yaml:"scanInterval"`
	// ScanBatch 是单批取出的任务数
	ScanBatch int `yaml:"scanBatch"`
	// ScanLease 是租约时长, 必须大于 ScanInterval
	ScanLease Duration `yaml:"scanLease"`
	// DBSweep 是第三条通道: 直接扫订单表, 修复前两条通道漏掉的订单
	DBSweep DBSweepConfig `yaml:"dbSweep"`
}

// DBSweepConfig 是 DB 扫表兜底的配置。
//
// 这条通道修复的是「订单已落库但关单任务两条通道都没登记上」的情况。
// 正常情况下它应该什么都扫不到, 所以间隔可以配得比 ZSET 扫描长得多。
type DBSweepConfig struct {
	Enabled bool `yaml:"enabled"`
	// Interval 是扫表间隔, 应明显长于 ScanInterval
	Interval Duration `yaml:"interval"`
	// Batch 是单页行数
	Batch int `yaml:"batch"`
	// Grace 是宽限期, 只处理到期超过这个时长仍未支付的订单。
	// 少了它, 每一轮都会扫出一堆正被前两条通道处理的订单
	Grace Duration `yaml:"grace"`
	// LockTTL 是扫表锁的有效期, 需略大于单轮扫描耗时
	LockTTL Duration `yaml:"lockTTL"`
}

// RocketMQConfig 异步削峰所用的消息队列配置。
//
// Enabled 为 false 时服务照常启动, 只是 mode=async 的请求会被拒绝,
// 这样没有 RocketMQ 环境也能跑同步模式与超卖对照实验。
type RocketMQConfig struct {
	Enabled       bool     `yaml:"enabled"`
	NameServers   []string `yaml:"nameServers"`
	Topic         string   `yaml:"topic"`
	ProducerGroup string   `yaml:"producerGroup"`
	ConsumerGroup string   `yaml:"consumerGroup"`
	SendTimeout   Duration `yaml:"sendTimeout"`
	SendRetry     int      `yaml:"sendRetry"`
	// ConsumeGoroutines 决定消费并发度, 也就是「峰被削成多平」
	ConsumeGoroutines int      `yaml:"consumeGoroutines"`
	ConsumeTimeout    Duration `yaml:"consumeTimeout"`
	MaxReconsumeTimes int32    `yaml:"maxReconsumeTimes"`
	// ResultTTL 是处理结果的保留时长, 客户端需在此窗口内完成轮询
	ResultTTL Duration `yaml:"resultTTL"`
	// StartupRetry 是启动时连接 broker 的重试次数, RocketMQ 容器启动较慢
	StartupRetry   int      `yaml:"startupRetry"`
	StartupBackoff Duration `yaml:"startupBackoff"`
	LogLevel       string   `yaml:"logLevel"`
}

// PaymentConfig 是支付链路的配置。
type PaymentConfig struct {
	Enabled bool `yaml:"enabled"`
	// NotifySecret 是回调验签密钥。
	//
	// 真实环境必须由环境变量注入并定期轮换, 绝不能写进代码仓库里的配置文件。
	// 这里给了默认值只是为了让 demo 能一键跑起来。
	NotifySecret string `yaml:"notifySecret"`
	// MaxSkew 是允许的回调时间偏差, 超出即当重放拒绝
	MaxSkew Duration `yaml:"maxSkew"`
	// ChannelTTL 是模拟渠道保留交易记录的时长
	ChannelTTL Duration `yaml:"channelTTL"`
	// CheckBeforeClose 决定关单前是否必须与渠道对账。
	//
	// 强烈建议开启。关掉之后本地「未支付」会被直接当成「用户没付钱」,
	// 而它真正的含义只是「我们没收到回调」。
	CheckBeforeClose bool `yaml:"checkBeforeClose"`
}

// Config 是全部配置的聚合。
type Config struct {
	Server   ServerConfig   `yaml:"server"`
	MySQL    MySQLConfig    `yaml:"mysql"`
	Redis    RedisConfig    `yaml:"redis"`
	Seckill  SeckillConfig  `yaml:"seckill"`
	RocketMQ RocketMQConfig `yaml:"rocketmq"`
	Closing  ClosingConfig  `yaml:"closing"`
	Payment  PaymentConfig  `yaml:"payment"`
}

// Load 从指定路径读取配置文件, 再用环境变量覆盖, 最后做合法性校验。
//
// 完整流程:
//  1. 填入内置默认值, 保证配置文件缺字段时也能启动
//  2. 读取并解析 yaml 文件
//  3. 用环境变量覆盖敏感项与部署相关项
//  4. 校验关键字段, 不合法直接返回错误而不是带病启动
func Load(path string) (*Config, error) {
	// 步骤 1: 内置默认值
	cfg := defaultConfig()

	// 步骤 2: 解析配置文件
	if path != "" {
		data, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("读取配置文件 %s 失败: %w", path, err)
		}
		if err := yaml.Unmarshal(data, cfg); err != nil {
			return nil, fmt.Errorf("解析配置文件 %s 失败: %w", path, err)
		}
	}

	// 步骤 3: 环境变量覆盖(优先级最高)
	overrideFromEnv(cfg)

	// 步骤 4: 校验
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	return cfg, nil
}

// defaultConfig 返回一份可直接运行的默认配置。
func defaultConfig() *Config {
	return &Config{
		Server: ServerConfig{
			Addr:            ":8080",
			ReadTimeout:     Duration(5 * time.Second),
			WriteTimeout:    Duration(5 * time.Second),
			ShutdownTimeout: Duration(10 * time.Second),
		},
		MySQL: MySQLConfig{
			MaxOpenConns:    128,
			MaxIdleConns:    32,
			ConnMaxLifetime: Duration(30 * time.Minute),
		},
		Redis: RedisConfig{
			Addr:         "127.0.0.1:6381",
			PoolSize:     128,
			DialTimeout:  Duration(2 * time.Second),
			ReadTimeout:  Duration(time.Second),
			WriteTimeout: Duration(time.Second),
		},
		Seckill: SeckillConfig{
			ActivityID:     1,
			SoldOutFlagTTL: Duration(3 * time.Second),
			RequestTimeout: Duration(3 * time.Second),
			PayExpire:      Duration(15 * time.Minute),
		},
		RocketMQ: RocketMQConfig{
			Enabled:           false,
			NameServers:       []string{"127.0.0.1:9876"},
			Topic:             "seckill_order",
			ProducerGroup:     "seckill_producer",
			ConsumerGroup:     "seckill_consumer",
			SendTimeout:       Duration(3 * time.Second),
			SendRetry:         2,
			ConsumeGoroutines: 16,
			ConsumeTimeout:    Duration(time.Minute),
			MaxReconsumeTimes: 3,
			ResultTTL:         Duration(10 * time.Minute),
			StartupRetry:      10,
			StartupBackoff:    Duration(3 * time.Second),
			LogLevel:          "warn",
		},
		Closing: ClosingConfig{
			Enabled:       true,
			Topic:         "seckill_close",
			ProducerGroup: "seckill_close_producer",
			ConsumerGroup: "seckill_close_consumer",
			ScanInterval:  Duration(5 * time.Second),
			ScanBatch:     200,
			ScanLease:     Duration(30 * time.Second),
			DBSweep: DBSweepConfig{
				Enabled:  true,
				Interval: Duration(time.Minute),
				Batch:    500,
				Grace:    Duration(2 * time.Minute),
				LockTTL:  Duration(2 * time.Minute),
			},
		},
		Payment: PaymentConfig{
			Enabled:          true,
			NotifySecret:     "demo-notify-secret-change-me",
			MaxSkew:          Duration(5 * time.Minute),
			ChannelTTL:       Duration(2 * time.Hour),
			CheckBeforeClose: true,
		},
	}
}

// overrideFromEnv 用环境变量覆盖配置。
//
// 生产环境中 DSN、密码这类敏感信息应当只通过环境变量或密钥管理系统注入,
// 不落在代码仓库的配置文件里。
func overrideFromEnv(cfg *Config) {
	if v := os.Getenv("SECKILL_SERVER_ADDR"); v != "" {
		cfg.Server.Addr = v
	}
	if v := os.Getenv("SECKILL_MYSQL_DSN"); v != "" {
		cfg.MySQL.DSN = v
	}
	if v := os.Getenv("SECKILL_REDIS_ADDR"); v != "" {
		cfg.Redis.Addr = v
	}
	if v := os.Getenv("SECKILL_REDIS_PASSWORD"); v != "" {
		cfg.Redis.Password = v
	}
	if v := os.Getenv("SECKILL_ROCKETMQ_NAMESERVERS"); v != "" {
		// 多个地址用逗号分隔
		var addrs []string
		for _, a := range strings.Split(v, ",") {
			if a = strings.TrimSpace(a); a != "" {
				addrs = append(addrs, a)
			}
		}
		if len(addrs) > 0 {
			cfg.RocketMQ.NameServers = addrs
		}
	}
	if v := os.Getenv("SECKILL_ROCKETMQ_ENABLED"); v != "" {
		cfg.RocketMQ.Enabled = v == "true" || v == "1"
	}
	if v := os.Getenv("SECKILL_PAYMENT_NOTIFY_SECRET"); v != "" {
		cfg.Payment.NotifySecret = v
	}
}

// validate 校验关键字段, 避免带着非法配置启动后在运行期才暴露问题。
func (c *Config) validate() error {
	if c.Server.Addr == "" {
		return fmt.Errorf("server.addr 不能为空")
	}
	if c.MySQL.DSN == "" {
		return fmt.Errorf("mysql.dsn 不能为空, 可通过 SECKILL_MYSQL_DSN 环境变量注入")
	}
	if c.MySQL.MaxOpenConns <= 0 {
		return fmt.Errorf("mysql.maxOpenConns 必须大于 0, 当前 %d", c.MySQL.MaxOpenConns)
	}
	if c.Redis.Addr == "" {
		return fmt.Errorf("redis.addr 不能为空")
	}
	if c.Seckill.ActivityID <= 0 {
		return fmt.Errorf("seckill.activityID 必须大于 0, 当前 %d", c.Seckill.ActivityID)
	}
	if c.Seckill.RequestTimeout.Std() <= 0 {
		return fmt.Errorf("seckill.requestTimeout 必须大于 0")
	}
	// 售罄标记的 TTL 过长会导致库存回补后仍然误判售罄, 这里给一个上限保护
	if ttl := c.Seckill.SoldOutFlagTTL.Std(); ttl < 0 || ttl > time.Minute {
		return fmt.Errorf("seckill.soldOutFlagTTL 应在 0~60s 之间, 当前 %s", ttl)
	}
	if c.Seckill.PayExpire.Std() <= 0 {
		return fmt.Errorf("seckill.payExpire 必须大于 0, 当前 %s", c.Seckill.PayExpire.Std())
	}
	if err := c.RocketMQ.validate(); err != nil {
		return err
	}
	if err := c.Closing.validate(); err != nil {
		return err
	}
	return c.Payment.validate()
}

// validate 校验支付配置, 未启用时跳过。
func (c *PaymentConfig) validate() error {
	if !c.Enabled {
		return nil
	}
	// 长度下限交给 payment.NewSigner 再判一次, 这里先给出配置项维度的报错
	if len(c.NotifySecret) < 16 {
		return fmt.Errorf("payment.notifySecret 长度不能小于 16, 当前 %d", len(c.NotifySecret))
	}
	// 偏差窗口开太大等于没有防重放, 开太小又会被正常的时钟误差误伤
	if skew := c.MaxSkew.Std(); skew < time.Minute || skew > time.Hour {
		return fmt.Errorf("payment.maxSkew 应在 1m~1h 之间, 当前 %s", skew)
	}
	if c.ChannelTTL.Std() <= 0 {
		return fmt.Errorf("payment.channelTTL 必须大于 0, 当前 %s", c.ChannelTTL.Std())
	}
	return nil
}

// validate 校验超时关单配置, 未启用时跳过。
func (c *ClosingConfig) validate() error {
	if !c.Enabled {
		return nil
	}
	if c.Topic == "" {
		return fmt.Errorf("closing.topic 不能为空")
	}
	if c.ProducerGroup == "" || c.ConsumerGroup == "" {
		return fmt.Errorf("closing.producerGroup 与 closing.consumerGroup 都不能为空")
	}
	if c.ScanInterval.Std() <= 0 {
		return fmt.Errorf("closing.scanInterval 必须大于 0, 当前 %s", c.ScanInterval.Std())
	}
	if c.ScanBatch <= 0 {
		return fmt.Errorf("closing.scanBatch 必须大于 0, 当前 %d", c.ScanBatch)
	}
	// 租约不长于扫描间隔, 上一轮还没处理完就会被下一轮重复取到, 白白浪费一次处理
	if c.ScanLease.Std() <= c.ScanInterval.Std() {
		return fmt.Errorf("closing.scanLease(%s) 必须大于 closing.scanInterval(%s)",
			c.ScanLease.Std(), c.ScanInterval.Std())
	}
	return c.DBSweep.validate(c.ScanInterval.Std())
}

// validate 校验 DB 扫表兜底配置, 未启用时跳过。
//
// scanInterval 传进来是为了校验两条通道的相对关系。
func (c *DBSweepConfig) validate(scanInterval time.Duration) error {
	if !c.Enabled {
		return nil
	}
	if c.Interval.Std() <= 0 {
		return fmt.Errorf("closing.dbSweep.interval 必须大于 0, 当前 %s", c.Interval.Std())
	}
	if c.Batch <= 0 {
		return fmt.Errorf("closing.dbSweep.batch 必须大于 0, 当前 %d", c.Batch)
	}
	if c.Grace.Std() <= 0 {
		return fmt.Errorf("closing.dbSweep.grace 必须大于 0, 当前 %s", c.Grace.Std())
	}
	if c.LockTTL.Std() <= 0 {
		return fmt.Errorf("closing.dbSweep.lockTTL 必须大于 0, 当前 %s", c.LockTTL.Std())
	}
	// 扫表比扫 ZSET 重得多, 它是修复通道不是主通道, 不该跑得比主通道还勤
	if c.Interval.Std() <= scanInterval {
		return fmt.Errorf("closing.dbSweep.interval(%s) 应大于 closing.scanInterval(%s), 扫表是兜底通道不该跑得更勤",
			c.Interval.Std(), scanInterval)
	}
	// 宽限期短于扫表间隔的话, 每轮都会扫出一批正被前两条通道处理的订单
	if c.Grace.Std() < c.Interval.Std() {
		return fmt.Errorf("closing.dbSweep.grace(%s) 不应小于 closing.dbSweep.interval(%s), 否则会扫出正在被正常关单的订单",
			c.Grace.Std(), c.Interval.Std())
	}
	return nil
}

// validate 校验消息队列配置, 未启用时跳过。
func (c *RocketMQConfig) validate() error {
	if !c.Enabled {
		return nil
	}
	if len(c.NameServers) == 0 {
		return fmt.Errorf("rocketmq.nameServers 不能为空, 可通过 SECKILL_ROCKETMQ_NAMESERVERS 注入")
	}
	if c.Topic == "" {
		return fmt.Errorf("rocketmq.topic 不能为空")
	}
	if c.ProducerGroup == "" || c.ConsumerGroup == "" {
		return fmt.Errorf("rocketmq.producerGroup 与 rocketmq.consumerGroup 都不能为空")
	}
	if c.ConsumeGoroutines <= 0 {
		return fmt.Errorf("rocketmq.consumeGoroutines 必须大于 0, 当前 %d", c.ConsumeGoroutines)
	}
	if c.SendTimeout.Std() <= 0 {
		return fmt.Errorf("rocketmq.sendTimeout 必须大于 0")
	}
	if c.ConsumeTimeout.Std() <= 0 {
		return fmt.Errorf("rocketmq.consumeTimeout 必须大于 0")
	}
	if c.ResultTTL.Std() <= 0 {
		return fmt.Errorf("rocketmq.resultTTL 必须大于 0")
	}
	if c.MaxReconsumeTimes < 0 {
		return fmt.Errorf("rocketmq.maxReconsumeTimes 不能为负, 当前 %d", c.MaxReconsumeTimes)
	}
	return nil
}

// String 实现 fmt.Stringer, 打印时屏蔽敏感字段, 避免密码泄露到日志。
func (c *Config) String() string {
	return fmt.Sprintf(
		"Config{server.addr=%s, mysql.dsn=%s, redis.addr=%s, activityID=%d}",
		c.Server.Addr, maskDSN(c.MySQL.DSN), c.Redis.Addr, c.Seckill.ActivityID,
	)
}

// maskDSN 把 DSN 中的密码替换成星号。
func maskDSN(dsn string) string {
	// DSN 形如 user:password@tcp(host:port)/db
	at := -1
	for i := len(dsn) - 1; i >= 0; i-- {
		if dsn[i] == '@' {
			at = i
			break
		}
	}
	if at <= 0 {
		return dsn
	}
	colon := -1
	for i := 0; i < at; i++ {
		if dsn[i] == ':' {
			colon = i
			break
		}
	}
	if colon < 0 {
		return dsn
	}
	return dsn[:colon+1] + "******" + dsn[at:]
}
