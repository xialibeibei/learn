// Package config 配置加载与校验测试
//
// ==================== 测试说明 ====================
// 本文件验证配置的三层优先级（环境变量 > 配置文件 > 内置默认值）与启动期校验。
//
// 启动期校验在本 demo 里承担的角色比一般项目更重：它把文档里的一致性结论
// 变成了硬约束（两层 TTL 必须拉开、空值 TTL 必须远小于正常 TTL、
// 本地缓存必须有容量上限、降级必须有并发上限），配置写错就直接拒绝启动，
// 而不是等上线后变成一致性事故。所以这些规则本身需要被测试守住。
//
// 测试覆盖内容：
// 1. 不给配置文件时使用内置默认值
// 2. 代码里不内置 DSN，缺少数据库地址时拒绝启动
// 3. 配置文件覆盖默认值
// 4. 环境变量覆盖配置文件（含新增的 MC_TOMBSTONE_WINDOW）
// 5. 非法时长的环境变量被忽略，不会把配置改坏
// 6. 校验规则：l1TTL 必须显著小于 l2TTL、nullTTL 必须远小于 l2TTL
// 7. 校验规则：l1MaxEntries 与 degradeMaxConcurrency 必须有上限
// 8. String() 不泄露 DSN 中的密码
//
// 运行测试：go test ./internal/config/...
// ==================================================
package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// writeConfig 把一段 yaml 写进临时文件并返回路径。
func writeConfig(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("写临时配置失败: %v", err)
	}
	return path
}

// injectDSN 注入数据库地址。
//
// 代码里刻意不内置 DSN（不硬编码凭据），所以除了「校验缺失 DSN」那个用例之外，
// 每个用例都要先补上它，否则会先撞到 DSN 校验。
func injectDSN(t *testing.T) {
	t.Helper()
	t.Setenv("MC_MYSQL_DSN", "cache:cache@tcp(127.0.0.1:3313)/cache_db?parseTime=true")
}

// TestLoadDefaults 测试内置默认值
//
// 【功能点】验证不给配置文件时也能加载出一份可直接运行的配置
// 【测试流程】
// 1. 用空路径加载
// 2. 抽查几个关键默认值
func TestLoadDefaults(t *testing.T) {
	injectDSN(t)

	cfg, err := Load("")
	if err != nil {
		t.Fatalf("加载默认配置失败: %v", err)
	}

	if cfg.Server.Addr != ":8083" {
		t.Fatalf("默认监听地址应为 :8083, 实际 %s", cfg.Server.Addr)
	}
	if cfg.Cache.L1TTL.Std() != 3*time.Second {
		t.Fatalf("默认 l1TTL 应为 3s, 实际 %s", cfg.Cache.L1TTL.Std())
	}
	if cfg.Cache.TombstoneWindow.Std() != 500*time.Millisecond {
		t.Fatalf("默认 tombstoneWindow 应为 500ms, 实际 %s", cfg.Cache.TombstoneWindow.Std())
	}
	if cfg.Demo.DBLatency.Std() != 0 {
		t.Fatalf("默认不注入数据库延迟, 实际 %s", cfg.Demo.DBLatency.Std())
	}
}

// TestLoadRejectsMissingDSN 测试缺少数据库地址时拒绝启动
//
// 【功能点】验证代码里没有内置 DSN 兜底 —— 凭据只能从配置文件或环境变量注入，
// 缺失时启动期直接失败，而不是悄悄连到某个硬编码地址
// 【测试流程】
// 1. 不设置任何 DSN 来源
// 2. 校验加载失败，且错误信息给出了注入方式
func TestLoadRejectsMissingDSN(t *testing.T) {
	t.Setenv("MC_MYSQL_DSN", "")

	_, err := Load("")
	if err == nil {
		t.Fatal("缺少 mysql.dsn 时应当拒绝启动")
	}
	if !strings.Contains(err.Error(), "MC_MYSQL_DSN") {
		t.Fatalf("错误信息应提示注入方式, 实际: %v", err)
	}
}

// TestLoadPriority 测试配置优先级
//
// 【功能点】验证「环境变量 > 配置文件 > 默认值」的覆盖顺序
// 【测试流程】
// 1. 配置文件里改掉 nodeID、l1TTL、tombstoneWindow
// 2. 只加载文件，校验文件值生效（覆盖了默认值）
// 3. 再设置环境变量，校验环境变量生效（覆盖了文件值）
// 4. 校验没被任何一层覆盖的字段仍是默认值
func TestLoadPriority(t *testing.T) {
	injectDSN(t)

	path := writeConfig(t, `
cache:
  nodeID: "from-file"
  l1TTL: 1s
  tombstoneWindow: 700ms
demo:
  dbLatency: 100ms
`)

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("加载配置文件失败: %v", err)
	}
	if cfg.Cache.NodeID != "from-file" {
		t.Fatalf("nodeID 应来自配置文件, 实际 %s", cfg.Cache.NodeID)
	}
	if cfg.Cache.TombstoneWindow.Std() != 700*time.Millisecond {
		t.Fatalf("tombstoneWindow 应来自配置文件, 实际 %s", cfg.Cache.TombstoneWindow.Std())
	}

	t.Setenv("MC_NODE_ID", "from-env")
	t.Setenv("MC_SERVER_ADDR", ":8084")
	t.Setenv("MC_L1_TTL", "2s")
	t.Setenv("MC_TOMBSTONE_WINDOW", "2s")
	t.Setenv("MC_DB_LATENCY", "800ms")
	t.Setenv("MC_L1_ENABLED", "false")
	t.Setenv("MC_BROADCAST_ENABLED", "false")

	cfg, err = Load(path)
	if err != nil {
		t.Fatalf("加载配置失败: %v", err)
	}
	if cfg.Cache.NodeID != "from-env" {
		t.Fatalf("nodeID 应被环境变量覆盖, 实际 %s", cfg.Cache.NodeID)
	}
	if cfg.Server.Addr != ":8084" {
		t.Fatalf("addr 应被环境变量覆盖, 实际 %s", cfg.Server.Addr)
	}
	if cfg.Cache.L1TTL.Std() != 2*time.Second {
		t.Fatalf("l1TTL 应被环境变量覆盖, 实际 %s", cfg.Cache.L1TTL.Std())
	}
	// 这一对是实验四的两个旋钮: 墓碑窗口必须能独立调, 才能演示「窗口够不够长」
	if cfg.Cache.TombstoneWindow.Std() != 2*time.Second {
		t.Fatalf("tombstoneWindow 应被环境变量覆盖, 实际 %s", cfg.Cache.TombstoneWindow.Std())
	}
	if cfg.Demo.DBLatency.Std() != 800*time.Millisecond {
		t.Fatalf("dbLatency 应被环境变量覆盖, 实际 %s", cfg.Demo.DBLatency.Std())
	}
	if cfg.Cache.L1Enabled || cfg.Cache.BroadcastEnabled {
		t.Fatal("两个开关都应被环境变量关掉")
	}
	if cfg.Cache.L2TTL.Std() != 10*time.Minute {
		t.Fatalf("没被覆盖的 l2TTL 应保持默认 10m, 实际 %s", cfg.Cache.L2TTL.Std())
	}
}

// TestLoadIgnoresInvalidDurationEnv 测试非法时长环境变量被忽略
//
// 【功能点】验证环境变量写错格式时保留原值，而不是被解析成 0 —— 悄悄变成 0
// 会让墓碑窗口失效或让本地缓存立刻过期，比直接报错更难排查
// 【测试流程】
// 1. 把三个时长类环境变量都设成非法值
// 2. 校验配置仍是文件/默认值
func TestLoadIgnoresInvalidDurationEnv(t *testing.T) {
	injectDSN(t)
	t.Setenv("MC_L1_TTL", "三秒")
	t.Setenv("MC_TOMBSTONE_WINDOW", "500")
	t.Setenv("MC_DB_LATENCY", "abc")

	cfg, err := Load("")
	if err != nil {
		t.Fatalf("加载配置失败: %v", err)
	}
	if cfg.Cache.L1TTL.Std() != 3*time.Second {
		t.Fatalf("非法值应被忽略, l1TTL 实际 %s", cfg.Cache.L1TTL.Std())
	}
	if cfg.Cache.TombstoneWindow.Std() != 500*time.Millisecond {
		t.Fatalf("非法值应被忽略, tombstoneWindow 实际 %s", cfg.Cache.TombstoneWindow.Std())
	}
	if cfg.Demo.DBLatency.Std() != 0 {
		t.Fatalf("非法值应被忽略, dbLatency 实际 %s", cfg.Demo.DBLatency.Std())
	}
}

// TestValidateRejectsInconsistentCacheConfig 测试启动期硬约束
//
// 【功能点】验证把文档结论写成校验规则的那几条：两层 TTL 必须拉开、
// 空值 TTL 必须远小于正常 TTL、容量与降级并发必须有上限
// 【测试流程】
// 1. 逐条构造违反规则的配置文件
// 2. 校验 Load 直接失败，且错误信息点出了对应字段
func TestValidateRejectsInconsistentCacheConfig(t *testing.T) {
	injectDSN(t)

	cases := []struct {
		name string
		body string
		want string
	}{
		{
			name: "两层同 TTL",
			body: "cache:\n  l1TTL: 10m\n  l2TTL: 10m\n",
			want: "l1TTL",
		},
		{
			name: "空值 TTL 反而更长",
			body: "cache:\n  nullTTL: 20m\n",
			want: "nullTTL",
		},
		{
			name: "本地缓存不设容量上限",
			body: "cache:\n  l1MaxEntries: 0\n",
			want: "l1MaxEntries",
		},
		{
			name: "降级不限并发",
			body: "cache:\n  degradeMaxConcurrency: 0\n",
			want: "degradeMaxConcurrency",
		},
		{
			name: "墓碑窗口为 0",
			body: "cache:\n  tombstoneWindow: 0s\n",
			want: "tombstoneWindow",
		},
		{
			name: "nodeID 为空",
			body: "cache:\n  nodeID: \"\"\n",
			want: "nodeID",
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := Load(writeConfig(t, c.body))
			if err == nil {
				t.Fatal("这份配置应当在启动期就被拒绝")
			}
			if !strings.Contains(err.Error(), c.want) {
				t.Fatalf("错误信息应点出 %s, 实际: %v", c.want, err)
			}
		})
	}
}

// TestStringMasksPassword 测试配置摘要不泄露密码
//
// 【功能点】验证启动日志里打印的配置摘要对 DSN 密码做了脱敏
// 【测试流程】
// 1. 构造带密码的 DSN
// 2. 校验摘要里没有明文密码，但保留了用户名与地址便于排查
func TestStringMasksPassword(t *testing.T) {
	injectDSN(t)

	cfg, err := Load("")
	if err != nil {
		t.Fatalf("加载配置失败: %v", err)
	}
	cfg.MySQL.DSN = "cache:s3cret@tcp(127.0.0.1:3313)/cache_db?parseTime=true"

	got := cfg.String()
	if strings.Contains(got, "s3cret") {
		t.Fatalf("配置摘要不该包含明文密码: %s", got)
	}
	if !strings.Contains(got, "cache:******@tcp(127.0.0.1:3313)") {
		t.Fatalf("脱敏后应保留用户名与地址, 实际: %s", got)
	}
}
