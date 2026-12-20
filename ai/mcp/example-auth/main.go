package main

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"math/rand"
	"net/http"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

var httpAddr = flag.String("http", ":3000", "HTTP 监听地址")

// AuthConfig AK/SK 认证配置
type AuthConfig struct {
	AccessKey string
	SecretKey string
}

// validKeys 模拟的合法 AK/SK 列表（实际项目中应从数据库或配置中心读取）
var validKeys = map[string]AuthConfig{
	"ak_demo_001": {
		AccessKey: "ak_demo_001",
		SecretKey: "sk_secret_001_DO_NOT_EXPOSE",
	},
	"ak_demo_002": {
		AccessKey: "ak_demo_002",
		SecretKey: "sk_secret_002_DO_NOT_EXPOSE",
	},
}

func main() {
	flag.Parse()

	server := mcp.NewServer(
		&mcp.Implementation{
			Name:    "Auth Demo MCP Server",
			Version: "1.0.0",
		},
		&mcp.ServerOptions{
			Instructions: "带 AK/SK 认证的 MCP Server 示例",
		},
	)

	registerTools(server)

	mcpHandler := mcp.NewStreamableHTTPHandler(func(r *http.Request) *mcp.Server {
		return server
	}, nil)

	mux := http.NewServeMux()
	mux.Handle("/mcp", authMiddleware(mcpHandler))
	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
	})

	log.Printf("MCP Auth Server listening at http://localhost%s/mcp", *httpAddr)
	log.Println("认证方式:")
	log.Println("  方式 1 (Bearer Token): Authorization: Bearer <access_key>")
	log.Println("  方式 2 (AK/SK 签名):   X-Access-Key + X-Signature + X-Timestamp")
	log.Fatal(http.ListenAndServe(*httpAddr, mux))
}

// authMiddleware AK/SK 认证中间件
//
// 支持两种认证方式：
// 1. 简单模式：Bearer Token（直接使用 AccessKey 作为 Token）
// 2. 签名模式：AK/SK HMAC-SHA256 签名
func authMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authHeader := r.Header.Get("Authorization")
		accessKey := r.Header.Get("X-Access-Key")

		var authenticated bool

		switch {
		case strings.HasPrefix(authHeader, "Bearer "):
			authenticated = verifyBearerToken(authHeader)

		case accessKey != "":
			signature := r.Header.Get("X-Signature")
			timestamp := r.Header.Get("X-Timestamp")
			authenticated = verifySignature(accessKey, signature, timestamp)

		default:
			writeAuthError(w, http.StatusUnauthorized, "缺少认证信息，请提供 Authorization 或 X-Access-Key")
			return
		}

		if !authenticated {
			writeAuthError(w, http.StatusForbidden, "认证失败：无效的凭证或签名")
			return
		}

		next.ServeHTTP(w, r)
	})
}

// verifyBearerToken 验证 Bearer Token（简单模式）
//
// Token 即 AccessKey，校验其是否在合法列表中。
// 适用于 Cursor、VS Code 等客户端的 headers 配置。
func verifyBearerToken(authHeader string) bool {
	token := strings.TrimPrefix(authHeader, "Bearer ")
	_, exists := validKeys[token]
	return exists
}

// verifySignature 验证 AK/SK HMAC-SHA256 签名
//
// 签名流程：
// 1. 客户端使用 SecretKey 对 "accessKey:timestamp" 做 HMAC-SHA256
// 2. 将签名 hex 编码后放入 X-Signature 请求头
// 3. 服务端用同样的方式计算并比对签名
// 4. 同时校验时间戳，防止重放攻击（5 分钟有效期）
func verifySignature(accessKey, signature, timestamp string) bool {
	if signature == "" || timestamp == "" {
		return false
	}

	keyConfig, exists := validKeys[accessKey]
	if !exists {
		return false
	}

	ts, err := time.Parse(time.RFC3339, timestamp)
	if err != nil {
		return false
	}
	if time.Since(ts).Abs() > 5*time.Minute {
		return false
	}

	message := accessKey + ":" + timestamp
	mac := hmac.New(sha256.New, []byte(keyConfig.SecretKey))
	mac.Write([]byte(message))
	expectedSig := hex.EncodeToString(mac.Sum(nil))

	return hmac.Equal([]byte(signature), []byte(expectedSig))
}

func writeAuthError(w http.ResponseWriter, status int, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(map[string]any{
		"jsonrpc": "2.0",
		"error": map[string]any{
			"code":    -32001,
			"message": message,
		},
		"id": nil,
	})
}

// --- Tool 定义 ---

type QueryArgs struct {
	UserID string `json:"user_id" jsonschema:"用户 ID"`
}

type SecretArgs struct {
	Scope string `json:"scope" jsonschema:"查询范围：basic 或 full"`
}

// registerTools 注册工具
//
// 包含以下工具：
// 1. get_user_info - 查询用户信息（需认证）
// 2. get_server_status - 获取服务器状态（需认证）
func registerTools(server *mcp.Server) {
	mcp.AddTool(server, &mcp.Tool{
		Name:        "get_user_info",
		Description: "查询用户信息（此接口需要 AK/SK 认证）",
	}, handleGetUserInfo)

	mcp.AddTool(server, &mcp.Tool{
		Name:        "get_server_status",
		Description: "获取服务器运行状态（此接口需要 AK/SK 认证）",
	}, handleGetServerStatus)
}

func handleGetUserInfo(ctx context.Context, req *mcp.CallToolRequest, args QueryArgs) (*mcp.CallToolResult, any, error) {
	userInfo := map[string]any{
		"user_id":    args.UserID,
		"name":       "Demo User",
		"email":      fmt.Sprintf("%s@example.com", args.UserID),
		"role":       "developer",
		"created_at": "2025-01-01T00:00:00Z",
	}
	data, _ := json.MarshalIndent(userInfo, "", "  ")
	return &mcp.CallToolResult{
		Content: []mcp.Content{
			&mcp.TextContent{Text: string(data)},
		},
	}, nil, nil
}

func handleGetServerStatus(ctx context.Context, req *mcp.CallToolRequest, args SecretArgs) (*mcp.CallToolResult, any, error) {
	status := map[string]any{
		"status":      "running",
		"uptime":      "72h",
		"connections":  42 + rand.Intn(100),
		"memory_usage": fmt.Sprintf("%dMB", 128+rand.Intn(256)),
	}
	if args.Scope == "full" {
		status["cpu_usage"] = fmt.Sprintf("%.1f%%", 10.0+rand.Float64()*40.0)
		status["disk_usage"] = fmt.Sprintf("%.1f%%", 30.0+rand.Float64()*30.0)
		status["goroutines"] = 50 + rand.Intn(200)
	}
	data, _ := json.MarshalIndent(status, "", "  ")
	return &mcp.CallToolResult{
		Content: []mcp.Content{
			&mcp.TextContent{Text: string(data)},
		},
	}, nil, nil
}
