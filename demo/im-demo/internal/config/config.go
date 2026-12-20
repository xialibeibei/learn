// Package config 负责加载并校验 im demo 的配置。
//
// 加载优先级: 环境变量 > 配置文件 > 内置默认值。
// 所有可变参数都必须走这里, 代码中不允许硬编码地址、端口、超时、重试次数。
//
// 这个 demo 最值得调的三个旋钮:
//   - gateway.routeTTL: 路由表多久过期, 决定了「服务端认为你在线」的可信程度
//   - redeliver.ackTimeout: 多久收不到 Delivery ACK 就重推
//   - redeliver.enabled: 关掉它, 就能验证「光靠推送到底会不会丢消息」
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
	Addr string `yaml:"addr"`
	// ReadTimeout 只约束读请求体的时间。
	// 注意这里**没有** WriteTimeout: SSE 长连接要一直挂着,
	// 配了写超时会让连接被 net/http 定期掐断。
	ReadTimeout     Duration `yaml:"readTimeout"`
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

// IMConfig 私信业务配置。
type IMConfig struct {
	// NodeID 是雪花 ID 的节点号, 多实例部署时必须各不相同
	NodeID int64 `yaml:"nodeID"`
	// MaxContentLen 是单条文本消息的最大字符数
	MaxContentLen int `yaml:"maxContentLen"`
	// SyncPageSize 是一次增量同步最多返回多少条。
	// 客户端离线很久时增量可能有上万条, 必须分页, 靠 hasMore 让客户端接着拉。
	SyncPageSize int64 `yaml:"syncPageSize"`
	// HistoryPageSize 是按会话翻历史消息的每页条数
	HistoryPageSize int64 `yaml:"historyPageSize"`
	// RequestTimeout 是单个普通请求的处理超时(不含 SSE 长连接)
	RequestTimeout Duration `yaml:"requestTimeout"`
}

// GatewayConfig 长连接网关配置。
type GatewayConfig struct {
	// InstanceID 是本网关实例的标识, 写进路由表, 多实例部署时用于跨机投递
	InstanceID string `yaml:"instanceID"`
	// RouteTTL 是路由表条目的存活时间。
	// 它必须明显大于 heartbeatInterval, 否则正常在线的连接会被判成离线;
	// 也不能太大, 否则进程被 kill 之后, 路由表会长时间残留「假在线」。
	RouteTTL Duration `yaml:"routeTTL"`
	// HeartbeatInterval 是给长连接发心跳并续期路由表的间隔。
	// 心跳还有一个作用: 及时发现对端已经消失的半开连接。
	HeartbeatInterval Duration `yaml:"heartbeatInterval"`
	// SendBuffer 是单条长连接的发送缓冲长度。
	// 缓冲满了就丢弃这次推送 —— 推送本来就只是加速手段, 丢了由 sync 补齐,
	// 绝不能因为一个卡住的慢客户端把整个投递流程阻塞住。
	SendBuffer int `yaml:"sendBuffer"`
}

// RedeliverConfig 重推 worker 配置。
type RedeliverConfig struct {
	// Enabled 为 false 时不启动重推。
	// 关掉它 + 客户端不回 Delivery ACK, 就能观察到「只靠推送会丢消息」。
	Enabled bool `yaml:"enabled"`
	// Interval 是扫描间隔
	Interval Duration `yaml:"interval"`
	// AckTimeout 是推送后等待 Delivery ACK 的时长, 超过就重推
	AckTimeout Duration `yaml:"ackTimeout"`
	// MaxPushCount 是同一条消息最多推送几次。
	// 超过之后不再重推, 也**不会删除**, 完全交给客户端 sync 补齐。
	MaxPushCount int `yaml:"maxPushCount"`
	// BatchSize 是每轮最多处理多少条未送达消息
	BatchSize int64 `yaml:"batchSize"`
}

// Config 是全部配置的聚合。
type Config struct {
	Server    ServerConfig    `yaml:"server"`
	MySQL     MySQLConfig     `yaml:"mysql"`
	Redis     RedisConfig     `yaml:"redis"`
	IM        IMConfig        `yaml:"im"`
	Gateway   GatewayConfig   `yaml:"gateway"`
	Redeliver RedeliverConfig `yaml:"redeliver"`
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
			Addr:            ":8082",
			ReadTimeout:     Duration(5 * time.Second),
			ShutdownTimeout: Duration(10 * time.Second),
		},
		MySQL: MySQLConfig{
			MaxOpenConns:    64,
			MaxIdleConns:    16,
			ConnMaxLifetime: Duration(30 * time.Minute),
		},
		Redis: RedisConfig{
			Addr:         "127.0.0.1:6383",
			PoolSize:     64,
			DialTimeout:  Duration(2 * time.Second),
			ReadTimeout:  Duration(time.Second),
			WriteTimeout: Duration(time.Second),
		},
		IM: IMConfig{
			NodeID:          1,
			MaxContentLen:   2000,
			SyncPageSize:    200,
			HistoryPageSize: 20,
			RequestTimeout:  Duration(3 * time.Second),
		},
		Gateway: GatewayConfig{
			InstanceID:        "gw-1",
			RouteTTL:          Duration(30 * time.Second),
			HeartbeatInterval: Duration(10 * time.Second),
			SendBuffer:        64,
		},
		Redeliver: RedeliverConfig{
			Enabled:      true,
			Interval:     Duration(time.Second),
			AckTimeout:   Duration(3 * time.Second),
			MaxPushCount: 3,
			BatchSize:    200,
		},
	}
}

// overrideFromEnv 用环境变量覆盖配置。
//
// 生产环境中 DSN、密码这类敏感信息应当只通过环境变量或密钥管理系统注入,
// 不落在代码仓库的配置文件里。
func overrideFromEnv(cfg *Config) {
	if v := os.Getenv("IM_SERVER_ADDR"); v != "" {
		cfg.Server.Addr = v
	}
	if v := os.Getenv("IM_MYSQL_DSN"); v != "" {
		cfg.MySQL.DSN = v
	}
	if v := os.Getenv("IM_REDIS_ADDR"); v != "" {
		cfg.Redis.Addr = v
	}
	if v := os.Getenv("IM_REDIS_PASSWORD"); v != "" {
		cfg.Redis.Password = v
	}
	if v := os.Getenv("IM_GATEWAY_INSTANCE_ID"); v != "" {
		cfg.Gateway.InstanceID = v
	}
	if v := os.Getenv("IM_NODE_ID"); v != "" {
		if n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64); err == nil {
			cfg.IM.NodeID = n
		}
	}
	// 对照实验开关: IM_REDELIVER_ENABLED=false 可以直接观察「只靠推送会丢消息」
	if v := os.Getenv("IM_REDELIVER_ENABLED"); v != "" {
		cfg.Redeliver.Enabled = v == "true" || v == "1"
	}
}

// validate 校验关键字段, 避免带着非法配置启动后在运行期才暴露问题。
func (c *Config) validate() error {
	if c.Server.Addr == "" {
		return fmt.Errorf("server.addr 不能为空")
	}
	if c.MySQL.DSN == "" {
		return fmt.Errorf("mysql.dsn 不能为空, 可通过 IM_MYSQL_DSN 环境变量注入")
	}
	if c.MySQL.MaxOpenConns <= 0 {
		return fmt.Errorf("mysql.maxOpenConns 必须大于 0, 当前 %d", c.MySQL.MaxOpenConns)
	}
	if c.Redis.Addr == "" {
		return fmt.Errorf("redis.addr 不能为空")
	}
	if err := c.IM.validate(); err != nil {
		return err
	}
	if err := c.Gateway.validate(); err != nil {
		return err
	}
	return c.Redeliver.validate()
}

// validate 校验私信业务配置。
func (c *IMConfig) validate() error {
	if c.NodeID < 0 || c.NodeID > 63 {
		return fmt.Errorf("im.nodeID 必须在 0~63 之间, 当前 %d", c.NodeID)
	}
	if c.MaxContentLen <= 0 {
		return fmt.Errorf("im.maxContentLen 必须大于 0, 当前 %d", c.MaxContentLen)
	}
	if c.SyncPageSize <= 0 {
		return fmt.Errorf("im.syncPageSize 必须大于 0, 当前 %d", c.SyncPageSize)
	}
	// 一次同步返回上万条会把服务端内存和客户端解析都拖垮, 靠 hasMore 多拉几次即可
	if c.SyncPageSize > 1000 {
		return fmt.Errorf("im.syncPageSize 不宜超过 1000, 当前 %d", c.SyncPageSize)
	}
	if c.HistoryPageSize <= 0 {
		return fmt.Errorf("im.historyPageSize 必须大于 0, 当前 %d", c.HistoryPageSize)
	}
	if c.RequestTimeout.Std() <= 0 {
		return fmt.Errorf("im.requestTimeout 必须大于 0")
	}
	return nil
}

// validate 校验网关配置。
func (c *GatewayConfig) validate() error {
	if c.InstanceID == "" {
		return fmt.Errorf("gateway.instanceID 不能为空, 多实例部署时它是路由表的投递目标")
	}
	if c.HeartbeatInterval.Std() <= 0 {
		return fmt.Errorf("gateway.heartbeatInterval 必须大于 0")
	}
	// 续期间隔必须明显短于 TTL, 否则会出现「连接还在但路由已过期」的抖动
	if c.RouteTTL.Std() <= 2*c.HeartbeatInterval.Std() {
		return fmt.Errorf("gateway.routeTTL(%s) 必须大于 heartbeatInterval(%s) 的两倍, 否则在线用户会被误判为离线",
			c.RouteTTL.Std(), c.HeartbeatInterval.Std())
	}
	if c.SendBuffer <= 0 {
		return fmt.Errorf("gateway.sendBuffer 必须大于 0, 当前 %d", c.SendBuffer)
	}
	return nil
}

// validate 校验重推配置, 未启用时仍然校验, 避免开关一打开就炸。
func (c *RedeliverConfig) validate() error {
	if c.Interval.Std() <= 0 {
		return fmt.Errorf("redeliver.interval 必须大于 0")
	}
	if c.AckTimeout.Std() <= 0 {
		return fmt.Errorf("redeliver.ackTimeout 必须大于 0")
	}
	if c.MaxPushCount <= 0 {
		return fmt.Errorf("redeliver.maxPushCount 必须大于 0, 当前 %d", c.MaxPushCount)
	}
	if c.BatchSize <= 0 {
		return fmt.Errorf("redeliver.batchSize 必须大于 0, 当前 %d", c.BatchSize)
	}
	return nil
}

// String 实现 fmt.Stringer, 打印时屏蔽敏感字段, 避免密码泄露到日志。
func (c *Config) String() string {
	return fmt.Sprintf(
		"Config{server.addr=%s, mysql.dsn=%s, redis.addr=%s, gateway.instance=%s, routeTTL=%s, redeliver.enabled=%t}",
		c.Server.Addr, maskDSN(c.MySQL.DSN), c.Redis.Addr,
		c.Gateway.InstanceID, c.Gateway.RouteTTL.Std(), c.Redeliver.Enabled,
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
