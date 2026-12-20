# 工程实践面试题（模块、构建、测试）

> 静态检查工具见 [静态代码分析工具](../lint.md)。本文覆盖 Go Module、构建与交叉编译、测试体系、项目分层。

## 速查表

| 问题 | 一句话答案 |
|------|-----------|
| 依赖选版本算法 | **MVS（最小版本选择）**：选满足所有约束的**最低**版本，保证可重复构建 |
| go.sum 是什么 | 依赖内容的哈希清单，用于校验依赖未被篡改，**必须提交到仓库** |
| v2+ 怎么处理 | 模块路径要加 `/v2` 后缀，是路径的一部分，允许同时依赖 v1 和 v2 |
| 怎么装二进制 | `go install pkg@version`。Go 1.18 起 `go get` 不再安装二进制 |
| 交叉编译 | `GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build` |
| 测试文件规则 | `_test.go` 结尾，`TestXxx(t *testing.T)`，同包或 `xxx_test` 外部测试包 |

---

## 1. Go Module

```bash
go mod init github.com/user/proj
go mod tidy          # 增补缺失、移除未使用（最常用）
go mod download      # 下载到本地缓存
go mod verify        # 校验缓存与 go.sum 一致
go mod graph         # 打印依赖图
go mod why -m pkg    # 解释为什么会依赖某个模块 ← 排查依赖膨胀必备
go list -m -u all    # 查看可升级的依赖
```

```go
// go.mod
module github.com/user/proj

go 1.24              // 语言版本：决定语法特性和部分行为（如 loopvar）

require (
	github.com/gin-gonic/gin v1.10.0
	golang.org/x/sync v0.10.0 // indirect
)

replace github.com/old/pkg => github.com/fork/pkg v1.2.3  // 替换来源，常用于本地调试
replace github.com/old/pkg => ../local/pkg                // 指向本地目录

exclude github.com/bad/pkg v1.0.0  // 排除某个有问题的版本

retract v1.0.1  // 作者声明"这个版本有严重问题，别用"（写在被撤回模块自己的 go.mod）
```

**MVS（Minimal Version Selection）**：A 要求 lib v1.2，B 要求 lib v1.5，最终选 **v1.5**（满足所有约束的最低版本），而不是最新的 v1.9。好处是**构建结果可重复**，且升级依赖是显式动作，不会某天 `go build` 突然引入新版本导致故障。

**语义化导入版本（Semantic Import Versioning）**：

```go
// v0/v1
import "github.com/user/lib"
// v2 及以上，路径必须带版本后缀
import "github.com/user/lib/v2"
```
这样 v1 和 v2 是**两个不同的包**，可以同时存在于一个构建里，解决了菱形依赖冲突。发布 v2 时需要在 go.mod 的 module 行加 `/v2`。

**环境变量**：

```bash
GOPROXY=https://goproxy.cn,direct   # 国内代理
GONOSUMDB / GONOSUMCHECK            # 旧变量，已废弃
GOSUMDB=sum.golang.org              # 校验和数据库
GOPRIVATE=*.corp.com,github.com/org # 私有模块：跳过 proxy 和 sumdb
GOFLAGS=-mod=mod                    # 默认行为控制
GONOPROXY / GONOSUMDB               # 更细粒度的私有控制
```

**vendor 还要用吗？** `go mod vendor` 把依赖复制进 `vendor/`，构建时自动使用（Go 1.14+ 检测到 vendor 目录会默认 `-mod=vendor`）。现在多数团队靠 proxy + 缓存即可；仍需 vendor 的场景：内网隔离构建、审计要求依赖代码入库。

**workspace（Go 1.18+）**：同时开发多个相互依赖的模块时，不用再写一堆 `replace`：

```bash
go work init ./api ./service
go work use ./newmodule
# go.work 不要提交（属于个人开发环境配置）
```

**Go 1.24 的 tool 指令**：管理项目用到的命令行工具（以前靠 `tools.go` 加空白导入的 hack）：

```bash
go get -tool golang.org/x/tools/cmd/stringer
go tool stringer -type=Status
```

**Go 1.26 变化**：`go mod init` 生成的 `go` 指令默认写上一个版本（`go 1.(N-1).0`），让新模块默认兼容更多在用的工具链。

---

## 2. 构建与编译

```bash
# 交叉编译（纯 Go 代码零依赖）
GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build -o app main.go
# GOOS: linux/darwin/windows  GOARCH: amd64/arm64/386

# 减小体积：-s 去符号表，-w 去 DWARF 调试信息（约减 25%~30%）
go build -ldflags="-s -w" -o app

# 注入版本信息（CI 里的标准做法）
go build -ldflags="-X 'main.Version=$(git describe --tags)' \
                   -X 'main.BuildTime=$(date -u +%Y-%m-%dT%H:%M:%SZ)'" 

# 完全静态链接（用于 alpine/scratch 镜像）
CGO_ENABLED=0 go build -a -installsuffix cgo

# 看编译器决策
go build -gcflags="-m"        # 逃逸分析
go build -gcflags="-m -m"     # 更详细
go build -gcflags="-S"        # 汇编输出
go build -gcflags="-N -l"     # 关闭优化和内联（调试用）
```

**build tags（构建约束）**：

```go
//go:build linux && amd64
// +build linux,amd64        ← Go 1.17 之前的旧写法，新代码只需第一行

package main
```

```bash
go build -tags="prod,jsoniter" ./...
```

文件名后缀也是隐式约束：`file_linux.go`、`file_windows_amd64.go`、`file_test.go`。

**CGO 的代价**（面试常问）：开启 CGO 会失去交叉编译的便利、每次调用有额外开销（Go 1.26 把基线开销降了约 30%）、goroutine 会占用完整 OS 线程、GC 无法管理 C 侧内存、panic 无法跨越 C 边界。**能不用就不用**，`CGO_ENABLED=0` 是服务端默认配置。注意 `net` 和 `os/user` 默认会用 cgo 解析，关掉后走纯 Go 实现（DNS 行为略有差异）。

---

## 3. 测试

```go
// 表驱动测试 —— Go 社区标准写法
func TestAdd(t *testing.T) {
	tests := []struct {
		name string
		a, b int
		want int
	}{
		{"正数", 1, 2, 3},
		{"负数", -1, -2, -3},
		{"零", 0, 0, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) { // 子测试，可单独运行、失败定位清晰
			if got := Add(tt.a, tt.b); got != tt.want {
				t.Errorf("Add(%d,%d) = %d, want %d", tt.a, tt.b, got, tt.want)
			}
		})
	}
}
```

```bash
go test ./...                       # 全部
go test -v -run "TestAdd/正数"       # 按正则跑指定子测试
go test -race ./...                 # 竞态检测（CI 必开）
go test -count=1 ./...              # 禁用测试缓存
go test -cover -coverprofile=c.out ./... && go tool cover -html=c.out
go test -bench=. -benchmem -benchtime=3s
go test -fuzz=FuzzParse             # 模糊测试（Go 1.18+）
go test -short                      # 配合 testing.Short() 跳过慢测试
```

**几个高频问题**：

**Q：`t.Error` 和 `t.Fatal` 的区别？** `Error` 记录失败但继续执行，`Fatal` 立即终止当前测试函数（内部调 `runtime.Goexit`）。**`Fatal` 不能在非测试 goroutine 里调用**，那样会静默失败。

**Q：`TestMain` 干什么用？** 全局的 setup/teardown，比如启动测试数据库容器：

```go
func TestMain(m *testing.M) {
	setup()
	code := m.Run()
	teardown()
	os.Exit(code) // 注意：os.Exit 会跳过 defer，所以 teardown 要写在前面
}
```

**Q：`t.Parallel()` 怎么用？** 标记该测试可与其他并行测试同时跑。注意所有 `t.Parallel()` 的子测试会**等父测试函数返回后**才真正开始，Go 1.22 之前需要 `tt := tt` 捕获循环变量。

**Q：包内测试和包外测试？** `package foo`（能测非导出函数）vs `package foo_test`（只能用公开 API，能避免循环导入，更贴近使用者视角）。两者可以共存。

**Q：怎么测试并发/超时代码？** Go 1.25 起用 `testing/synctest`：在"气泡"里跑，时间被虚拟化，所有 goroutine 阻塞时时钟瞬间前进，**测 1 小时的超时逻辑只需几毫秒且不 flaky**。

```go
func TestTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), time.Hour)
		defer cancel()
		<-ctx.Done()               // 瞬间返回，不真等一小时
		synctest.Wait()            // 等气泡内所有 goroutine 阻塞
	})
}
```

**Q：怎么 mock？**
- 接口 + 手写 fake：最简单，推荐小范围使用
- [gomock](https://github.com/uber-go/mock)（uber 维护的 fork）：`mockgen -source=iface.go -destination=mock/mock.go`
- `httptest.NewServer` mock HTTP 依赖
- `sqlmock` / `go-redismock` mock 存储
- **别 mock 你不拥有的类型**，在自己的接口边界上 mock

**Q：覆盖率多少合适？** 没有标准答案，能答出「核心业务逻辑和边界条件优先，不追求数字」并举例说明「100% 覆盖率也可能全是无断言的假测试」，比报一个数字更好。Go 1.20 起支持[集成测试覆盖率](https://go.dev/blog/integration-test-coverage)（`go build -cover`）。

---

## 4. 项目结构与分层

```
project/
├── cmd/server/main.go       # 入口，只做装配
├── internal/                # 私有代码，外部模块无法导入（编译器强制）
│   ├── handler/             # 传输层：解析请求、校验、调 service、组装响应
│   ├── service/             # 业务逻辑，不依赖 HTTP/gRPC 细节
│   ├── repository/          # 数据访问，隔离 SQL/Redis
│   ├── model/               # 领域模型
│   └── config/
├── pkg/                     # 可被外部导入的公共库（没有就别建）
├── api/                     # proto / OpenAPI 定义
├── configs/  scripts/  deployments/
└── go.mod
```

**要点**：
- `internal/` 是**语言级**的访问控制，父目录之外无法导入，用来防止内部实现被依赖。
- 依赖方向单向：handler → service → repository，**下层不能反向 import 上层**。
- 接口定义在**使用方**（service 定义 `UserRepository` 接口，repository 提供实现），这样 service 不依赖具体存储。
- 别照搬 golang-standards/project-layout，小项目直接扁平化（几个包）反而更清晰。

**依赖注入**：主流做法是 `main` 里手动组装（显式、易读、无魔法），复杂项目可用 [wire](https://github.com/google/wire)（编译期生成代码，无反射）。不推荐运行时反射型 DI 容器，那不是 Go 的风格。

---

## 5. 代码规范高频问答

**Q：包命名规范？** 简短、全小写、无下划线、单数、不用复数。**包名会成为调用者代码的一部分**，所以 `http.Server` 好过 `httputils.HTTPServer`。避免 `util`、`common`、`base` 这种没有内聚性的包。

**Q：什么时候用 `pkg/`？** 有明确的外部使用者时。仅供自己用的一律放 `internal/`。

**Q：注释规范？** 导出标识符必须有注释，以标识符名开头：`// UserService 提供用户相关的业务逻辑。`。包注释写在 `doc.go` 或任一文件的 package 前。Go 1.19 起 doc comment 支持链接、列表、代码块。

**Q：命名风格？**
- 驼峰不用下划线；缩写全大写或全小写（`userID`、`ID`、`HTTPServer`，不是 `userId`）
- 接口名常以 `-er` 结尾（`Reader`、`Formatter`）
- 变量作用域越小名字越短（循环里 `i`，包级变量写全）
- getter 不加 `Get` 前缀：`u.Name()` 而不是 `u.GetName()`

**Q：什么时候该拆包？** 出现循环导入、或某个文件超过千行且职责明显可分时。**别一开始就过度拆分**，Go 鼓励较大的包。

**Q：`go generate` 用来做什么？**

```go
//go:generate mockgen -source=repo.go -destination=mock/repo.go
//go:generate stringer -type=Status
```
生成 mock、枚举字符串、protobuf 代码。生成的代码**要提交到仓库**（保证 `go build` 开箱可用）。

---

## 参考

- [Go Modules Reference](https://go.dev/ref/mod)
- [Effective Go](https://go.dev/doc/effective_go) / [Go Code Review Comments](https://go.dev/wiki/CodeReviewComments)
- [静态代码分析工具（本仓库）](../lint.md)
- [Go Testing 官方文档](https://pkg.go.dev/testing)
