// Package config 负责加载并校验 multi-cache demo 的配置。
//
// 加载优先级: 环境变量 > 配置文件 > 内置默认值。
// 所有可变参数都走这里, 代码中不允许硬编码地址、端口、TTL、阈值。
//
// 本 demo 最值得调的四个旋钮:
//   - cache.l1Enabled        关掉就退化成「只有 Redis」的单层缓存, 用于对照实验
//   - cache.broadcastEnabled 关掉就只能靠 L1 TTL 被动收敛, 用于观察不一致窗口
//   - cache.l1TTL            层间不一致窗口的下界
//   - demo.dbLatency         人为放慢回源, 用来稳定复现「回填覆盖」的时序问题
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
// yaml.v3 无法直接把 "3s" 这样的字符串解析成 time.Duration,
// 因此实现 yaml.Unmarshaler, 让配置文件可以用人类可读的写法。
type Duration time.Duration

// UnmarshalYAML 把 "3s"、"500ms" 这类字符串解析为 Duration。
func (d *Duration) UnmarshalYAML(value *yaml.Node) error {
	var s string
	if err := value.Decode(&s); err != nil {
		return fmt.Errorf("时长字段必须是字符串, 如 \"3s\": %w", err)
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
	RequestTimeout  Duration `yaml:"requestTimeout"`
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

// CacheConfig 多级缓存配置, 本 demo 的核心。
type CacheConfig struct {
	// NodeID 标识实例, 多实例部署时必须各不相同(它会写进失效广播消息)
	NodeID string `yaml:"nodeID"`

	// ---- L1 本地缓存 ----
	// L1Enabled 为 false 时退化成单层 Redis 缓存, 便于对照实验
	L1Enabled bool `yaml:"l1Enabled"`
	// L1MaxEntries 是本地缓存条目上限。不设上限的进程内缓存等于内存泄漏
	L1MaxEntries int `yaml:"l1MaxEntries"`
	// L1Shards 是分片数, 会向上取整到 2 的幂
	L1Shards int `yaml:"l1Shards"`
	// L1TTL 是本地缓存过期时间, 它就是层间不一致窗口的下界。
	// 必须比 L2TTL 小一到两个数量级, 两层同 TTL 是典型配置错误。
	L1TTL Duration `yaml:"l1TTL"`

	// ---- L2 Redis ----
	L2TTL Duration `yaml:"l2TTL"`
	// L2TTLJitter 是过期时间的随机抖动上限, 避免批量 key 同时失效引发雪崩
	L2TTLJitter Duration `yaml:"l2TTLJitter"`
	// NullTTL 是空值哨兵的过期时间, 防穿透用, 必须远小于 L2TTL
	NullTTL Duration `yaml:"nullTTL"`

	// ---- 回源与降级 ----
	LoadTimeout Duration `yaml:"loadTimeout"`
	// DegradeMaxConcurrency 是 Redis 故障期间允许直连 DB 的最大并发,
	// 超出直接快速失败。不限流的话缓存故障会立刻升级成数据库故障。
	DegradeMaxConcurrency int `yaml:"degradeMaxConcurrency"`

	// ---- 失效广播 ----
	BroadcastEnabled  bool   `yaml:"broadcastEnabled"`
	InvalidateChannel string `yaml:"invalidateChannel"`
	// ShardedPubSub 为 true 时使用 Redis 7.0+ 的 SPUBLISH/SSUBSCRIBE,
	// 避免 Cluster 下 PUBLISH 向所有节点广播造成的带宽放大
	ShardedPubSub bool `yaml:"shardedPubSub"`
	// TombstoneWindow 是墓碑保留时长, 应当覆盖一次慢回源的最大耗时
	TombstoneWindow Duration `yaml:"tombstoneWindow"`
	// JanitorInterval 是本地缓存与墓碑的定期清理间隔
	JanitorInterval Duration `yaml:"janitorInterval"`
}

// DemoConfig 仅用于演示的开关。
type DemoConfig struct {
	// DBLatency 给每次数据库查询注入固定延迟。
	// 调到 300ms 左右可以稳定复现「慢回源把旧值写回缓存」的时序问题。
	DBLatency Duration `yaml:"dbLatency"`
}

// Config 是全部配置的聚合。
type Config struct {
	Server ServerConfig `yaml:"server"`
	MySQL  MySQLConfig  `yaml:"mysql"`
	Redis  RedisConfig  `yaml:"redis"`
	Cache  CacheConfig  `yaml:"cache"`
	Demo   DemoConfig   `yaml:"demo"`
}

// Load 从指定路径读取配置, 再用环境变量覆盖, 最后做合法性校验。
//
// 完整流程:
//  1. 填入内置默认值, 保证配置文件缺字段也能启动
//  2. 读取并解析 yaml
//  3. 用环境变量覆盖敏感项与部署相关项(多实例部署主要靠这一步区分)
//  4. 校验关键字段, 不合法直接返回错误而不是带病启动
func Load(path string) (*Config, error) {
	cfg := defaultConfig()

	if path != "" {
		data, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("读取配置文件 %s 失败: %w", path, err)
		}
		if err := yaml.Unmarshal(data, cfg); err != nil {
			return nil, fmt.Errorf("解析配置文件 %s 失败: %w", path, err)
		}
	}

	overrideFromEnv(cfg)

	if err := cfg.validate(); err != nil {
		return nil, err
	}
	return cfg, nil
}

// defaultConfig 返回一份可直接运行的默认配置。
func defaultConfig() *Config {
	return &Config{
		Server: ServerConfig{
			Addr:            ":8083",
			ReadTimeout:     Duration(5 * time.Second),
			WriteTimeout:    Duration(10 * time.Second),
			ShutdownTimeout: Duration(10 * time.Second),
			RequestTimeout:  Duration(3 * time.Second),
		},
		MySQL: MySQLConfig{
			MaxOpenConns:    64,
			MaxIdleConns:    16,
			ConnMaxLifetime: Duration(30 * time.Minute),
		},
		Redis: RedisConfig{
			Addr:         "127.0.0.1:6384",
			PoolSize:     64,
			DialTimeout:  Duration(2 * time.Second),
			ReadTimeout:  Duration(time.Second),
			WriteTimeout: Duration(time.Second),
		},
		Cache: CacheConfig{
			NodeID:                "node-1",
			L1Enabled:             true,
			L1MaxEntries:          10000,
			L1Shards:              16,
			L1TTL:                 Duration(3 * time.Second),
			L2TTL:                 Duration(10 * time.Minute),
			L2TTLJitter:           Duration(60 * time.Second),
			NullTTL:               Duration(30 * time.Second),
			LoadTimeout:           Duration(2 * time.Second),
			DegradeMaxConcurrency: 32,
			BroadcastEnabled:      true,
			InvalidateChannel:     "mc:invalidate",
			ShardedPubSub:         false,
			TombstoneWindow:       Duration(500 * time.Millisecond),
			JanitorInterval:       Duration(5 * time.Second),
		},
		Demo: DemoConfig{
			DBLatency: 0,
		},
	}
}

// overrideFromEnv 用环境变量覆盖配置。
//
// 起第二个实例时只需要覆盖 MC_SERVER_ADDR 与 MC_NODE_ID 两个变量,
// 不必复制一份配置文件。生产环境中 DSN、密码只应通过环境变量或密钥系统注入。
func overrideFromEnv(cfg *Config) {
	if v := os.Getenv("MC_SERVER_ADDR"); v != "" {
		cfg.Server.Addr = v
	}
	if v := os.Getenv("MC_MYSQL_DSN"); v != "" {
		cfg.MySQL.DSN = v
	}
	if v := os.Getenv("MC_REDIS_ADDR"); v != "" {
		cfg.Redis.Addr = v
	}
	if v := os.Getenv("MC_REDIS_PASSWORD"); v != "" {
		cfg.Redis.Password = v
	}
	if v := os.Getenv("MC_NODE_ID"); v != "" {
		cfg.Cache.NodeID = v
	}
	if v := os.Getenv("MC_L1_ENABLED"); v != "" {
		cfg.Cache.L1Enabled = isTrue(v)
	}
	if v := os.Getenv("MC_BROADCAST_ENABLED"); v != "" {
		cfg.Cache.BroadcastEnabled = isTrue(v)
	}
	if v := os.Getenv("MC_L1_TTL"); v != "" {
		if d, err := time.ParseDuration(strings.TrimSpace(v)); err == nil {
			cfg.Cache.L1TTL = Duration(d)
		}
	}
	if v := os.Getenv("MC_DB_LATENCY"); v != "" {
		if d, err := time.ParseDuration(strings.TrimSpace(v)); err == nil {
			cfg.Demo.DBLatency = Duration(d)
		}
	}
	if v := os.Getenv("MC_TOMBSTONE_WINDOW"); v != "" {
		if d, err := time.ParseDuration(strings.TrimSpace(v)); err == nil {
			cfg.Cache.TombstoneWindow = Duration(d)
		}
	}
}

// isTrue 解析布尔型环境变量。
func isTrue(v string) bool {
	b, err := strconv.ParseBool(strings.TrimSpace(v))
	return err == nil && b
}

// validate 校验关键字段。
func (c *Config) validate() error {
	if c.Server.Addr == "" {
		return fmt.Errorf("server.addr 不能为空")
	}
	if c.Server.RequestTimeout.Std() <= 0 {
		return fmt.Errorf("server.requestTimeout 必须大于 0")
	}
	if c.MySQL.DSN == "" {
		return fmt.Errorf("mysql.dsn 不能为空, 可通过 MC_MYSQL_DSN 环境变量注入")
	}
	if c.MySQL.MaxOpenConns <= 0 {
		return fmt.Errorf("mysql.maxOpenConns 必须大于 0, 当前 %d", c.MySQL.MaxOpenConns)
	}
	if c.Redis.Addr == "" {
		return fmt.Errorf("redis.addr 不能为空")
	}
	if c.Demo.DBLatency.Std() < 0 {
		return fmt.Errorf("demo.dbLatency 不能为负")
	}
	return c.Cache.validate()
}

// validate 校验缓存配置。
//
// 这里的校验规则本身就是文档结论的落地: 两层 TTL 必须拉开数量级、
// 空值 TTL 必须远小于正常 TTL、降级并发必须有上限。
func (c *CacheConfig) validate() error {
	if c.NodeID == "" {
		return fmt.Errorf("cache.nodeID 不能为空, 多实例部署时必须各不相同")
	}
	if c.L1MaxEntries <= 0 {
		return fmt.Errorf("cache.l1MaxEntries 必须大于 0, 否则本地缓存会无限增长直至 OOM")
	}
	if c.L1Shards <= 0 {
		return fmt.Errorf("cache.l1Shards 必须大于 0, 当前 %d", c.L1Shards)
	}
	if c.L1TTL.Std() <= 0 {
		return fmt.Errorf("cache.l1TTL 必须大于 0: TTL 是层间一致性的最后兜底, 不能只依赖失效广播")
	}
	if c.L2TTL.Std() <= 0 {
		return fmt.Errorf("cache.l2TTL 必须大于 0")
	}
	if c.L1TTL.Std() >= c.L2TTL.Std() {
		return fmt.Errorf("cache.l1TTL(%s) 必须显著小于 cache.l2TTL(%s)", c.L1TTL.Std(), c.L2TTL.Std())
	}
	if c.L2TTLJitter.Std() < 0 {
		return fmt.Errorf("cache.l2TTLJitter 不能为负")
	}
	if c.NullTTL.Std() <= 0 || c.NullTTL.Std() > c.L2TTL.Std() {
		return fmt.Errorf("cache.nullTTL 必须在 (0, l2TTL] 之间, 当前 %s", c.NullTTL.Std())
	}
	if c.LoadTimeout.Std() <= 0 {
		return fmt.Errorf("cache.loadTimeout 必须大于 0")
	}
	if c.DegradeMaxConcurrency <= 0 {
		return fmt.Errorf("cache.degradeMaxConcurrency 必须大于 0: Redis 故障时不限流会直接打穿数据库")
	}
	if c.BroadcastEnabled && c.InvalidateChannel == "" {
		return fmt.Errorf("cache.invalidateChannel 不能为空")
	}
	if c.TombstoneWindow.Std() <= 0 {
		return fmt.Errorf("cache.tombstoneWindow 必须大于 0")
	}
	if c.JanitorInterval.Std() <= 0 {
		return fmt.Errorf("cache.janitorInterval 必须大于 0")
	}
	return nil
}

// String 实现 fmt.Stringer, 打印时屏蔽敏感字段。
func (c *Config) String() string {
	return fmt.Sprintf(
		"Config{addr=%s, node=%s, mysql=%s, redis=%s, l1=%t/%s, l2=%s, broadcast=%t, dbLatency=%s}",
		c.Server.Addr, c.Cache.NodeID, maskDSN(c.MySQL.DSN), c.Redis.Addr,
		c.Cache.L1Enabled, c.Cache.L1TTL.Std(), c.Cache.L2TTL.Std(),
		c.Cache.BroadcastEnabled, c.Demo.DBLatency.Std(),
	)
}

// maskDSN 把 DSN 中的密码替换成星号。
func maskDSN(dsn string) string {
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
