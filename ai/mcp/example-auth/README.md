# MCP Server 带 AK/SK 认证示例

基于官方 Go SDK (`modelcontextprotocol/go-sdk`) 实现的带认证能力的 MCP Server。

## 认证方式

支持两种认证方式：

### 方式 1：Bearer Token（简单模式）

直接使用 AccessKey 作为 Bearer Token，适合 Cursor、VS Code 等客户端快速接入。

```
Authorization: Bearer ak_demo_001
```

### 方式 2：AK/SK HMAC-SHA256 签名（安全模式）

客户端使用 SecretKey 对 `accessKey:timestamp` 做 HMAC-SHA256 签名，防止密钥明文传输和重放攻击。

```
X-Access-Key: ak_demo_001
X-Timestamp:  2025-03-09T12:00:00Z（RFC3339 格式，5 分钟有效期）
X-Signature:  HMAC-SHA256(secretKey, "accessKey:timestamp") 的 hex 编码
```

## 测试用 AK/SK

| AccessKey | SecretKey |
|-----------|-----------|
| `ak_demo_001` | `sk_secret_001_DO_NOT_EXPOSE` |
| `ak_demo_002` | `sk_secret_002_DO_NOT_EXPOSE` |

## 运行

```bash
go mod tidy
go run main.go -http :3000
```

## 客户端配置

### Cursor（Bearer Token 方式）

```json
{
  "mcpServers": {
    "auth-demo": {
      "url": "http://localhost:3000/mcp",
      "headers": {
        "Authorization": "Bearer ak_demo_001"
      }
    }
  }
}
```

### 签名方式调用示例（Go）

```go
timestamp := time.Now().UTC().Format(time.RFC3339)
message := accessKey + ":" + timestamp
mac := hmac.New(sha256.New, []byte(secretKey))
mac.Write([]byte(message))
signature := hex.EncodeToString(mac.Sum(nil))

req.Header.Set("X-Access-Key", accessKey)
req.Header.Set("X-Timestamp", timestamp)
req.Header.Set("X-Signature", signature)
```
