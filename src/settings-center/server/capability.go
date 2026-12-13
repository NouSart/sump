package server

// 帧级能力令牌（第四步 D）的设置中心侧验签：控制面收口（第四步 C）。
//
// 出口标准第 4 条：set_setting / reset_setting 「只接受持 admin 能力的调用方」。
// 设置中心不跑服务骨架（它有自己的 spv2 服务端），所以验签在这里按与骨架相同的
// 口径重写一遍（名册换成中心自己的 hub）：
//
//   - iss 只用来在名册里选验签公钥（iss 在验签前不可信；选错钥匙的后果是验签失败）；
//   - iss 必须在名册里且登记了 32 字节公钥——中心自己的名册条目（PutSelf）也带公钥，
//     因此中心的密钥既能签 hello 也能签管理令牌；
//   - protocol.ParseCapability 对解码后的原始 payload 字节验签；
//   - now >= exp 即过期；guest 令牌不得包含禁止能力（GuestLegal）；
//   - 通过后按 method 需要的能力（这里是 admin）判定，缺能力回 permission_denied；
//   - 签发者必须是名册里名片声明了 portal 标签的服务——签名只证明「谁签的」，
//     portal 标签才说明「它有权替主体签管理能力」（与执行类服务的直调口径一致）。
//     中心自己的名片按引导清单的门户标记声明标签（见 server.go 的 PutSelf）。
//
// 「控制面收口与连接认证模式无关」：这里不看注册鉴权模式（strict / off），
// 改动设置的调用一律要管理能力；读接口（list_settings / roster 等）不经过这里。

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/spv2"
)

// errCapabilityDenied 是「已经回过 permission_denied、处理器必须立刻返回」的哨兵。
//
// 为什么不用 call.ReplyError 的返回值判断：ReplyError 成功发出回执时返回 nil
// （它返回的是"发送回执"这一步的错误）。把它当成拒绝信号会让处理器在回过
// permission_denied 之后**继续执行**——回执说被拒、设置却改了，最难查的那种。
var errCapabilityDenied = errors.New("能力不足：已回 permission_denied")

// capabilityIssuer 从令牌载荷里读出 iss，只用于在名册里选验签公钥。
//
// 与骨架（src/service/capability.go）同一口径：这里只是在验签之前做一次"预览"，
// 格式非法的令牌在这里就被拦下；签名与载荷是否匹配仍由 protocol.ParseCapability 判定。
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
func (s *Server) verifyCapability(token string) (protocol.CapabilityClaims, error) {
	var zero protocol.CapabilityClaims
	iss, err := capabilityIssuer(token)
	if err != nil {
		return zero, err
	}
	card, ok := s.hub.Lookup(iss)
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
	if now := time.Now().Unix(); now >= claims.Exp {
		return zero, fmt.Errorf("能力令牌已过期：exp=%d，当前 %d", claims.Exp, now)
	}
	if err := claims.GuestLegal(); err != nil {
		return zero, err
	}
	return claims, nil
}

// issuerIsPortal 判断签名者是否是名册里名片声明了 portal 标签的服务。
//
// 名册是中心自己的唯一来源（不维护第二份门户名单）：名字不在名册、名片不带 pubkey、
// 或没声明该标签都返回 false（没有标签就没有那份授权）。
func (s *Server) issuerIsPortal(name string) bool {
	card, ok := s.hub.Lookup(name)
	if !ok {
		return false
	}
	return hasTag(card.Capabilities, protocol.CapPortal)
}

// requireCapability 要求这次调用带一条验签通过、且含 need 能力的令牌。
//
// 返回 nil = 放行；返回非 nil（哨兵 errCapabilityDenied）= 已经回过 permission_denied，
// 处理器必须**立刻返回**，不得继续执行（此时设置未改、事件未发、下发未触发）。
func (s *Server) requireCapability(call *spv2.Call, method, need string) error {
	token := call.Frame.Cap
	if token == "" {
		s.logger.Printf("拒绝 %s：调用方 %q 没有携带能力令牌（需要 %s 能力）", method, call.Frame.From.ID, need)
		_ = call.ReplyError(spv2.CodePermissionDenied,
			fmt.Sprintf("%s 需要 %s 能力：调用方没有携带能力令牌（cap）", method, need), false, nil)
		return errCapabilityDenied
	}
	claims, err := s.verifyCapability(token)
	if err != nil {
		s.logger.Printf("拒绝 %s：调用方 %q 的能力令牌无效（需要 %s 能力）: %v", method, call.Frame.From.ID, need, err)
		_ = call.ReplyError(spv2.CodePermissionDenied,
			fmt.Sprintf("%s 需要 %s 能力：能力令牌无效: %v", method, need, err), false, nil)
		return errCapabilityDenied
	}
	if !claims.Has(need) {
		s.logger.Printf("拒绝 %s：调用方 %q 的令牌（签发者 %q）不含 %s 能力", method, call.Frame.From.ID, claims.Iss, need)
		_ = call.ReplyError(spv2.CodePermissionDenied,
			fmt.Sprintf("%s 需要 %s 能力：令牌签发者 %q 未授予（caps=%v）", method, need, claims.Iss, claims.Caps), false, nil)
		return errCapabilityDenied
	}
	if !s.issuerIsPortal(claims.Iss) {
		s.logger.Printf("拒绝 %s：调用方 %q 的令牌签发者 %q 不是门户（名册名片未声明 portal）", method, call.Frame.From.ID, claims.Iss)
		_ = call.ReplyError(spv2.CodePermissionDenied,
			fmt.Sprintf("%s 需要 %s 能力：令牌签发者 %q 不是门户（名册名片未声明 %q 标签），不能授予管理能力",
				method, need, claims.Iss, protocol.CapPortal), false, nil)
		return errCapabilityDenied
	}
	return nil
}
