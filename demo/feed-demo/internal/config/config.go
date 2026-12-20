// Package config 负责加载并校验 feed demo 的配置。
//
// 加载优先级: 环境变量 > 配置文件 > 内置默认值。
// 所有可变参数都必须走这里, 代码中不允许硬编码地址、端口、阈值、超时。
//
// 其中「大 V 粉丝阈值」「收件箱长度上限」「扩散批大小与间隔」是本 demo 最值得
// 调的三个旋钮, 它们直接决定推拉结合的分界线、内存占用和扩散对 Redis 的冲击。
package config

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// Duration 是 time.Duration 的包装类型。
//
// yaml.v3 无法直接把 "5s" 这样的字符串解析成 time.Duration,
// 因此这里实现 yaml.Unmarshaler, 让配置文件可以用人类可读的写法。
type Duration time.Duration

// UnmarshalYAML 把 "5s"、"200ms" 这类字符串解析为 Duration。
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

// FeedConfig 时间线业务配置, 推拉结合的分界线就在这里。
type FeedConfig struct {
	// NodeID 是雪花 ID 的节点号, 多实例部署时必须各不相同
	NodeID int64 `yaml:"nodeID"`
	// BigVFansThreshold 是大 V 判定阈值: 粉丝数 >= 该值的作者不做写扩散,
	// 只写自己的发件箱, 由读取方在拉取时归并。
	// 调成一个极大值就退化成纯推模型, 调成 0 就退化成纯拉模型, 便于对照实验。
	BigVFansThreshold int64 `yaml:"bigVFansThreshold"`
	// InboxMaxLen 是单个用户收件箱保留的最大条数。
	// 这是防大 Key 的硬约束: 关注了几千人的重度用户, 收件箱不设上限会迅速膨胀。
	InboxMaxLen int64 `yaml:"inboxMaxLen"`
	// OutboxMaxLen 是单个作者发件箱保留的最大条数, 更早的内容回源 DB
	OutboxMaxLen int64 `yaml:"outboxMaxLen"`
	// BackfillCount 是关注瞬间给关注者回补的历史条数。
	// 没有它, 用户关注完刷不到任何内容, 体验极差。
	BackfillCount int64 `yaml:"backfillCount"`
	// PageSize 是一页时间线的条数
	PageSize int64 `yaml:"pageSize"`
	// MaxBigVPerRead 是单次读取最多归并多少个大 V 的发件箱。
	// 关注了 500 个大 V 的用户如果每次都全量归并, 读放大会失控, 必须设上限。
	MaxBigVPerRead int64 `yaml:"maxBigVPerRead"`
	// BigVCacheTTL 是「我关注的大 V 列表」的缓存时长。
	// 不缓存的话, 每刷新一次时间线就要 join 一次数据库, 这是读路径上最没必要的开销。
	// 关注/取关会主动失效, 所以 TTL 只是兜底, 不必设得很短。
	BigVCacheTTL Duration `yaml:"bigVCacheTTL"`
	// RequestTimeout 是单个请求的处理超时
	RequestTimeout Duration `yaml:"requestTimeout"`

	// ---- 已读去重 ----
	// SeenFilterEnabled 决定是否过滤掉用户已经刷过的内容
	SeenFilterEnabled bool `yaml:"seenFilterEnabled"`
	// SeenTTL 是曝光记录的保留时长, 超过之后同一条内容可以再次出现
	SeenTTL Duration `yaml:"seenTTL"`
	// SeenMaxLen 是单个用户保留的曝光记录条数上限, 同样是防大 Key 的约束
	SeenMaxLen int64 `yaml:"seenMaxLen"`

	// ---- 收件箱现场重建 ----
	// RebuildMaxAuthors 是重建时最多回源多少个作者的发件箱
	RebuildMaxAuthors int64 `yaml:"rebuildMaxAuthors"`
	// RebuildPerAuthor 是重建时每个作者取多少条内容
	RebuildPerAuthor int64 `yaml:"rebuildPerAuthor"`
}

// FanoutConfig 扩散 worker 配置。
type FanoutConfig struct {
	// Enabled 为 false 时不启动 worker, 便于观察「任务已入库但未扩散」的中间态
	Enabled bool `yaml:"enabled"`
	// Workers 是并发处理扩散任务的协程数
	Workers int `yaml:"workers"`
	// BatchSize 是每批拉取的粉丝数, 也是一次 pipeline 的命令批量
	BatchSize int64 `yaml:"batchSize"`
	// BatchInterval 是批与批之间的固定间隔, 这就是扩散限速。
	// 不限速时, 一个百万粉账号的扩散会瞬间打满 Redis 分片, 拖垮全站读取。
	BatchInterval Duration `yaml:"batchInterval"`
	// PollInterval 是无任务时的轮询间隔
	PollInterval Duration `yaml:"pollInterval"`
	// MaxRetry 是任务失败后的最大重试次数, 超过则置为失败并告警
	MaxRetry int `yaml:"maxRetry"`
	// OnlyActiveFans 决定是否只扩散给活跃粉丝。
	// 关掉它可以直观对比出「给僵尸粉丝白写」浪费了多少写入和内存。
	OnlyActiveFans bool `yaml:"onlyActiveFans"`
}

// Config 是全部配置的聚合。
type Config struct {
	Server ServerConfig `yaml:"server"`
	MySQL  MySQLConfig  `yaml:"mysql"`
	Redis  RedisConfig  `yaml:"redis"`
	Feed   FeedConfig   `yaml:"feed"`
	Fanout FanoutConfig `yaml:"fanout"`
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
			Addr:            ":8081",
			ReadTimeout:     Duration(5 * time.Second),
			WriteTimeout:    Duration(10 * time.Second),
			ShutdownTimeout: Duration(10 * time.Second),
		},
		MySQL: MySQLConfig{
			MaxOpenConns:    64,
			MaxIdleConns:    16,
			ConnMaxLifetime: Duration(30 * time.Minute),
		},
		Redis: RedisConfig{
			Addr:         "127.0.0.1:6382",
			PoolSize:     64,
			DialTimeout:  Duration(2 * time.Second),
			ReadTimeout:  Duration(time.Second),
			WriteTimeout: Duration(time.Second),
		},
		Feed: FeedConfig{
			NodeID:            1,
			BigVFansThreshold: 10000,
			InboxMaxLen:       300,
			OutboxMaxLen:      1000,
			BackfillCount:     20,
			PageSize:          20,
			MaxBigVPerRead:    50,
			BigVCacheTTL:      Duration(60 * time.Second),
			RequestTimeout:    Duration(3 * time.Second),
			SeenFilterEnabled: true,
			SeenTTL:           Duration(7 * 24 * time.Hour),
			SeenMaxLen:        2000,
			RebuildMaxAuthors: 200,
			RebuildPerAuthor:  20,
		},
		Fanout: FanoutConfig{
			Enabled:        true,
			Workers:        4,
			BatchSize:      1000,
			BatchInterval:  Duration(5 * time.Millisecond),
			PollInterval:   Duration(200 * time.Millisecond),
			MaxRetry:       3,
			OnlyActiveFans: true,
		},
	}
}

// overrideFromEnv 用环境变量覆盖配置。
//
// 生产环境中 DSN、密码这类敏感信息应当只通过环境变量或密钥管理系统注入,
// 不落在代码仓库的配置文件里。
func overrideFromEnv(cfg *Config) {
	if v := os.Getenv("FEED_SERVER_ADDR"); v != "" {
		cfg.Server.Addr = v
	}
	if v := os.Getenv("FEED_MYSQL_DSN"); v != "" {
		cfg.MySQL.DSN = v
	}
	if v := os.Getenv("FEED_REDIS_ADDR"); v != "" {
		cfg.Redis.Addr = v
	}
	if v := os.Getenv("FEED_REDIS_PASSWORD"); v != "" {
		cfg.Redis.Password = v
	}
	if v := os.Getenv("FEED_BIGV_THRESHOLD"); v != "" {
		if n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64); err == nil {
			cfg.Feed.BigVFansThreshold = n
		}
	}
	if v := os.Getenv("FEED_FANOUT_ENABLED"); v != "" {
		cfg.Fanout.Enabled = v == "true" || v == "1"
	}
}

// validate 校验关键字段, 避免带着非法配置启动后在运行期才暴露问题。
func (c *Config) validate() error {
	if c.Server.Addr == "" {
		return fmt.Errorf("server.addr 不能为空")
	}
	if c.MySQL.DSN == "" {
		return fmt.Errorf("mysql.dsn 不能为空, 可通过 FEED_MYSQL_DSN 环境变量注入")
	}
	if c.MySQL.MaxOpenConns <= 0 {
		return fmt.Errorf("mysql.maxOpenConns 必须大于 0, 当前 %d", c.MySQL.MaxOpenConns)
	}
	if c.Redis.Addr == "" {
		return fmt.Errorf("redis.addr 不能为空")
	}
	if err := c.Feed.validate(); err != nil {
		return err
	}
	return c.Fanout.validate()
}

// validate 校验时间线配置。
func (c *FeedConfig) validate() error {
	if c.NodeID < 0 || c.NodeID > 63 {
		return fmt.Errorf("feed.nodeID 必须在 0~63 之间, 当前 %d", c.NodeID)
	}
	if c.BigVFansThreshold < 0 {
		return fmt.Errorf("feed.bigVFansThreshold 不能为负, 当前 %d", c.BigVFansThreshold)
	}
	// 收件箱不设上限等于放任大 Key 生长, 这里强制要求配置一个正数
	if c.InboxMaxLen <= 0 {
		return fmt.Errorf("feed.inboxMaxLen 必须大于 0, 否则收件箱会无限膨胀成大 Key")
	}
	if c.OutboxMaxLen <= 0 {
		return fmt.Errorf("feed.outboxMaxLen 必须大于 0, 当前 %d", c.OutboxMaxLen)
	}
	if c.PageSize <= 0 || c.PageSize > c.InboxMaxLen {
		return fmt.Errorf("feed.pageSize 必须在 1~inboxMaxLen(%d) 之间, 当前 %d", c.InboxMaxLen, c.PageSize)
	}
	if c.BackfillCount < 0 {
		return fmt.Errorf("feed.backfillCount 不能为负, 当前 %d", c.BackfillCount)
	}
	if c.MaxBigVPerRead <= 0 {
		return fmt.Errorf("feed.maxBigVPerRead 必须大于 0, 否则读放大不可控")
	}
	if c.BigVCacheTTL.Std() <= 0 {
		return fmt.Errorf("feed.bigVCacheTTL 必须大于 0")
	}
	if c.RequestTimeout.Std() <= 0 {
		return fmt.Errorf("feed.requestTimeout 必须大于 0")
	}
	if c.SeenFilterEnabled {
		if c.SeenTTL.Std() <= 0 {
			return fmt.Errorf("feed.seenTTL 必须大于 0")
		}
		// 曝光记录同样是每个用户一个 ZSET, 不设上限就是又一处大 Key
		if c.SeenMaxLen <= 0 {
			return fmt.Errorf("feed.seenMaxLen 必须大于 0, 否则曝光记录会无限膨胀")
		}
	}
	if c.RebuildMaxAuthors <= 0 {
		return fmt.Errorf("feed.rebuildMaxAuthors 必须大于 0, 当前 %d", c.RebuildMaxAuthors)
	}
	if c.RebuildPerAuthor <= 0 {
		return fmt.Errorf("feed.rebuildPerAuthor 必须大于 0, 当前 %d", c.RebuildPerAuthor)
	}
	return nil
}

// validate 校验扩散配置, 未启用时仍然校验, 避免开关一打开就炸。
func (c *FanoutConfig) validate() error {
	if c.Workers <= 0 {
		return fmt.Errorf("fanout.workers 必须大于 0, 当前 %d", c.Workers)
	}
	if c.BatchSize <= 0 {
		return fmt.Errorf("fanout.batchSize 必须大于 0, 当前 %d", c.BatchSize)
	}
	// 一批上万个粉丝会让单次 pipeline 过大, 既占内存又阻塞 Redis
	if c.BatchSize > 5000 {
		return fmt.Errorf("fanout.batchSize 不宜超过 5000, 当前 %d", c.BatchSize)
	}
	if c.BatchInterval.Std() < 0 {
		return fmt.Errorf("fanout.batchInterval 不能为负")
	}
	if c.PollInterval.Std() <= 0 {
		return fmt.Errorf("fanout.pollInterval 必须大于 0")
	}
	if c.MaxRetry < 0 {
		return fmt.Errorf("fanout.maxRetry 不能为负, 当前 %d", c.MaxRetry)
	}
	return nil
}

// String 实现 fmt.Stringer, 打印时屏蔽敏感字段, 避免密码泄露到日志。
func (c *Config) String() string {
	return fmt.Sprintf(
		"Config{server.addr=%s, mysql.dsn=%s, redis.addr=%s, bigVThreshold=%d, inboxMaxLen=%d, fanout.enabled=%t}",
		c.Server.Addr, maskDSN(c.MySQL.DSN), c.Redis.Addr,
		c.Feed.BigVFansThreshold, c.Feed.InboxMaxLen, c.Fanout.Enabled,
	)
}

// maskDSN 把 DSN 中的密码替换成星号。
func maskDSN(dsn string) string {
	// DSN 形如 user:password@tcp(host:port)/db
	at := strings.LastIndex(dsn, "@")
	if at <= 0 {
		return dsn
	}
	colon := strings.Index(dsn[:at], ":")
	if colon < 0 {
		return dsn
	}
	return dsn[:colon+1] + "******" + dsn[at:]
}
