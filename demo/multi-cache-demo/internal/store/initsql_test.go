// Package store 初始化脚本字符集回归测试
//
// ==================== 测试说明 ====================
// 本文件只做一件事：守住 init.sql 里的 SET NAMES utf8mb4。
//
// 少了这一行会踩一个非常隐蔽的编码坑：MySQL 官方镜像的容器里没有设置 LANG，
// entrypoint 执行初始化脚本时 mysql 客户端会按 locale 推断出 latin1，
// 于是脚本里的中文被当成 latin1 读进来、再按 utf8mb4 存下去，
// 库里留下的是双重编码的字节。
//
// 阴险之处在于：用同一个 latin1 客户端 SELECT 出来看完全正常，
// 只有 Go 驱动（DSN 里 charset=utf8mb4）读出来是乱码，
// 排查时极易误判成应用层的序列化问题。
// 单元测试碰不到真的 MySQL，所以只能用这种方式防止那一行被删掉。
//
// 测试覆盖内容：
// 1. init.sql 中存在未被注释掉的 SET NAMES utf8mb4
// 2. 它出现在第一条会写入中文的语句之前
//
// 运行测试：go test ./internal/store/... -run InitSQL
// ==================================================
package store

import (
	"os"
	"strings"
	"testing"
)

// TestInitSQLDeclaresUTF8 测试初始化脚本显式声明了连接字符集
//
// 【功能点】验证 SET NAMES utf8mb4 存在且位置正确
// 【测试流程】
// 1. 读取模块根目录下的 init.sql
// 2. 逐行扫描，跳过注释行
// 3. 记录 SET NAMES 与第一条 INSERT 出现的行号
// 4. 校验 SET NAMES 存在，且早于第一条 INSERT
func TestInitSQLDeclaresUTF8(t *testing.T) {
	const path = "../../init.sql"

	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读取 %s 失败: %v", path, err)
	}

	setNamesAt, insertAt := -1, -1
	for i, line := range strings.Split(string(raw), "\n") {
		stmt := strings.ToUpper(strings.TrimSpace(line))
		if stmt == "" || strings.HasPrefix(stmt, "--") {
			continue
		}
		if setNamesAt < 0 && strings.HasPrefix(stmt, "SET NAMES UTF8MB4") {
			setNamesAt = i
		}
		if insertAt < 0 && strings.HasPrefix(stmt, "INSERT INTO") {
			insertAt = i
		}
	}

	if setNamesAt < 0 {
		t.Fatalf("%s 缺少 SET NAMES utf8mb4: 容器里没有 LANG, mysql 客户端会按 locale 推断成 latin1, "+
			"脚本里的中文会被双重编码存进库里, 而且用同一个客户端查回来看着是正常的", path)
	}
	if insertAt < 0 {
		t.Fatalf("%s 里没有 INSERT 语句, 用例的前提已经变了, 请同步调整", path)
	}
	if setNamesAt > insertAt {
		t.Fatalf("SET NAMES utf8mb4 在第 %d 行, 晚于第 %d 行的 INSERT: 它必须在写入中文之前生效",
			setNamesAt+1, insertAt+1)
	}
}
