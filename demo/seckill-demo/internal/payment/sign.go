package payment

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strings"
)

// ErrInvalidSign 验签失败。
//
// 验签失败必须**直接拒绝**并告警, 不能「先记下来再说」——
// 支付回调是完全暴露在公网上的接口, 不验签等于任何人都能把订单改成已付。
var ErrInvalidSign = errors.New("回调验签失败")

// Notify 是支付渠道推送的回调内容。
//
// 真实渠道的字段远不止这些, 但需要业务关心的核心就这几个:
// 订单号(找到本地单)、渠道交易号(防重放)、金额(必须校验)、状态、时间。
type Notify struct {
	OrderNo        string `json:"orderNo"`
	ChannelTradeNo string `json:"channelTradeNo"`
	AmountFen      int64  `json:"amountFen"`
	Status         string `json:"status"`
	// TimestampMilli 是渠道的推送时间, 用于拒绝过于陈旧的回调
	TimestampMilli int64 `json:"timestamp"`
	// Sign 是对以上字段的签名
	Sign string `json:"sign"`
}

// Signer 负责回调的签名与验签。
//
// 用 HMAC-SHA256 而不是简单的 md5(参数+密钥): 后者存在长度扩展攻击风险,
// 而且很多渠道的老式签名方案都因此出过问题。
type Signer struct {
	secret []byte
}

// NewSigner 创建签名器。
func NewSigner(secret string) (*Signer, error) {
	if len(secret) < 16 {
		// 密钥太短等于没有。这里直接在启动期拦掉, 而不是等线上被爆破
		return nil, fmt.Errorf("回调签名密钥长度不能小于 16, 当前 %d", len(secret))
	}
	return &Signer{secret: []byte(secret)}, nil
}

// Sign 计算签名。
func (s *Signer) Sign(n *Notify) string {
	mac := hmac.New(sha256.New, s.secret)
	mac.Write([]byte(signPayload(n)))
	return hex.EncodeToString(mac.Sum(nil))
}

// Verify 校验签名。
//
// 比较用 hmac.Equal 而不是 ==: 字符串比较会在第一个不同字节处提前返回,
// 攻击者可以据此逐字节爆破签名。恒定时间比较杜绝了这条侧信道。
func (s *Signer) Verify(n *Notify) error {
	if n.Sign == "" {
		return fmt.Errorf("%w: 签名为空", ErrInvalidSign)
	}
	expect, err := hex.DecodeString(s.Sign(n))
	if err != nil {
		return fmt.Errorf("%w: 计算签名失败", ErrInvalidSign)
	}
	got, err := hex.DecodeString(strings.ToLower(n.Sign))
	if err != nil {
		return fmt.Errorf("%w: 签名格式非法", ErrInvalidSign)
	}
	if !hmac.Equal(expect, got) {
		return ErrInvalidSign
	}
	return nil
}

// signPayload 拼出参与签名的字符串。
//
// 按字段名字典序拼接, 保证签名双方对字段顺序的理解一致 ——
// 顺序不一致是接入支付渠道时最常见的「签名总是对不上」的原因。
// sign 字段自身不参与签名。
func signPayload(n *Notify) string {
	fields := map[string]string{
		"amountFen":      fmt.Sprintf("%d", n.AmountFen),
		"channelTradeNo": n.ChannelTradeNo,
		"orderNo":        n.OrderNo,
		"status":         n.Status,
		"timestamp":      fmt.Sprintf("%d", n.TimestampMilli),
	}

	keys := make([]string, 0, len(fields))
	for k := range fields {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	var b strings.Builder
	for i, k := range keys {
		if i > 0 {
			b.WriteByte('&')
		}
		b.WriteString(k)
		b.WriteByte('=')
		b.WriteString(fields[k])
	}
	return b.String()
}
