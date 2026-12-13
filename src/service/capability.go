package service

// 帧级能力令牌（第四步 D）的骨架侧支持：入站验签与逐跳透传所需的最小面。
//
// 与协议包的分工：protocol.CapabilityClaims / SignCapability / ParseCapability 定义
// 令牌形状与「密码学上可不可信」；这里补上只有骨架才有的两件事——
//   - 签发者（iss）在**名册**里的公钥（iss 在验签前不可信，只用来选钥匙）；
//   - 「现在几点」（exp 判定），时钟可注入，测试不必等时间。
//
// 三条口径：
//  1. 帧带 cap 就必须验得过（strict 与 off 一致）：坏令牌是攻击，一律 permission_denied，
//     不能因为「没验签模式」就当成没带令牌放行；
//  2. 不带 cap 时 Claims 为 nil，行为与接入令牌之前完全一致（只增不改）；
//  3. 令牌原样进 Caller.Token，供调用方逐跳透传到下一跳（中间服务不能改写或增权）。

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/spv2"
)

// settingsCenterName 是设置中心的服务名：它的管理令牌可以用于任意 work
// （出口标准第 5 条：签发者是该 work 的入口服务**或设置中心的管理凭据**）。
const settingsCenterName = "settings-center"

// capabilityNow 返回能力令牌判定用的「当前时间」。
// 生产上是 time.Now；测试通过 Service.capClock 注入，把 exp 边界钉在确定的时间点上。
func (s *Service) capabilityNow() time.Time {
	if s.capClock != nil {
		return s.capClock()
	}
	return time.Now()
}

// capabilityIssuer 从令牌载荷里读出 iss，只用于在名册里选验签公钥。
//
// 这里在验签之前就把 iss 读出来了，看起来像"信任了未验签的字段"，其实不是：
// iss 只决定用哪把公钥，签发者名册里没有 / 公钥不对的后果都是验签失败。
// 切分与解码的口径必须与 protocol.ParseCapability 相同（它是权威实现）——
// 这里只是它的"预览"，任何格式非法的令牌在这里就被拦下，绝不会走到放行。
func capabilityIssuer(token string) (string, error) {
	if strings.Count(token, ".") != 1 {
		return "", fmt.Errorf("能力令牌格式非法：应形如 base64url(payload).base64url(sig)，恰好一个分隔符 '.'")
	}
	payloadText, _, _ := strings.Cut(token, ".")
	payload, err := base64.RawURLEncoding.DecodeString(payloadText)
	if err != nil {
		return "", fmt.Errorf("能力令牌载荷不是无填充 base64url: %w", err)
	}
	var peek struct {
		Iss string `json:"iss"`
	}
	if err := json.Unmarshal(payload, &peek); err != nil {
		return "", fmt.Errorf("能力令牌载荷不是合法 JSON: %w", err)
	}
	if peek.Iss == "" {
		return "", fmt.Errorf("能力令牌载荷缺少 iss（签发者）")
	}
	return peek.Iss, nil
}

// verifyCapability 校验一条入站能力令牌，返回验签通过、未过期且角色合规的声明。
//
// 校验顺序（每条失败都回错误，调用方据此 permission_denied）：
//  1. 取 iss（只用来选钥匙）；
//  2. iss 必须在名册里、且登记了 32 字节的验签公钥（没有公钥就没有签发者，fail closed）；
//  3. protocol.ParseCapability 对解码后的原始 payload 字节验签，并核对 claims.Iss 与选钥匙用的 iss 一致；
//  4. exp：now >= exp 即过期（exp 是过期时刻，不是"最后一个可用秒"）；
//  5. guest 令牌不得包含禁止能力（GuestLegal），未知 role 一律拒。
func (s *Service) verifyCapability(token string) (protocol.CapabilityClaims, error) {
	var zero protocol.CapabilityClaims
	iss, err := capabilityIssuer(token)
	if err != nil {
		return zero, err
	}
	s.mu.Lock()
	card, ok := s.roster[iss]
	s.mu.Unlock()
	if !ok {
		return zero, fmt.Errorf("能力令牌的签发者 %q 不在名册里", iss)
	}
	if card.Pubkey == "" {
		return zero, fmt.Errorf("名册里 %q 没有登记验签公钥，无法校验能力令牌", iss)
	}
	pub, err := base64.RawURLEncoding.DecodeString(card.Pubkey)
	if err != nil || len(pub) != ed25519.PublicKeySize {
		return zero, fmt.Errorf("名册里 %q 的公钥不是 %d 字节 base64url", iss, ed25519.PublicKeySize)
	}
	claims, err := protocol.ParseCapability(pub, token)
	if err != nil {
		return zero, fmt.Errorf("能力令牌校验失败（签发者 %q）: %w", iss, err)
	}
	if claims.Iss != iss {
		return zero, fmt.Errorf("能力令牌的签发者 %q 与载荷不一致", iss)
	}
	if now := s.capabilityNow().Unix(); now >= claims.Exp {
		return zero, fmt.Errorf("能力令牌已过期：exp=%d，当前 %d", claims.Exp, now)
	}
	if err := claims.GuestLegal(); err != nil {
		return zero, err
	}
	return claims, nil
}

// callerOf 解析调用方身份与能力令牌（s.Caller 与入站守卫共用这一份判定）。
//
// 令牌无效时返回错误和一个"没有能力"的 Caller：错误只给守卫用（它负责回
// permission_denied / 丢 event），处理器永远看不到坏令牌那一次调用。
func (s *Service) callerOf(call *spv2.Call) (Caller, error) {
	if call == nil {
		return Caller{}, nil
	}
	var c Caller
	if s.cfg.AuthMode == AuthModeStrict {
		peer := call.Peer()
		c = Caller{ID: peer, Authenticated: peer != ""}
	} else {
		c = Caller{ID: call.Frame.From.ID}
	}
	token := call.Frame.Cap
	if token == "" {
		return c, nil
	}
	claims, err := s.verifyCapability(token)
	if err != nil {
		return c, err
	}
	c.Token = token
	c.Claims = &claims
	return c, nil
}

// CapsFor 返回可用于这次 work 的能力令牌声明，签发者不合规时返回 nil。
//
// 放行口径（出口标准第 5 条）：令牌的 iss 必须**是这次 work 的入口服务**
// （`work.Entry.ID`），或者是设置中心（它的管理令牌在后续任务里签发）。
// 其余情况一律 nil：调用方拿不到声明就不能据此授权，入口按 permission_denied 处理——
// 「签发者不在这次 work 的链上」不等于「没有能力」，而是这条令牌对本次调用无效。
//
// 注意 work 里没有入口（Entry.ID 为空）时只有设置中心能用；空名字不会与任何
// 真实签发者相等，因此不会退化成"谁都能用"。
//
// 形参类型是 spv2.Work：work 的权威定义（ID / Entry / Lease …）在 SPv2 参考实现里，
// 协议包只有业务载荷（没有 Work 类型），不重复定义第二份。
func CapsFor(c Caller, work spv2.Work) *protocol.CapabilityClaims {
	if c.Claims == nil {
		return nil
	}
	if c.Claims.Iss == settingsCenterName {
		return c.Claims
	}
	if work.Entry.ID != "" && c.Claims.Iss == work.Entry.ID {
		return c.Claims
	}
	return nil
}
