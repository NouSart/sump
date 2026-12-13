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
	"context"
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

// capVerifyMethod 是账本裁定能力的 method 名（协议词汇；会话服务实现它，
// 目标地址由帧头 report_to 指定，工具不硬编码任何服务的名字）。
const capVerifyMethod = "cap_verify"

// capVerifyTimeout 是一次账本裁定的上限：账本不可达时按 fail-closed 拒绝，
// 但不让一次能力检查把执行入口挂住太久。
const capVerifyTimeout = 5 * time.Second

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

// CapsFor 返回可用于这次调用的能力令牌声明，签发者不合规时返回 nil。
//
// 放行口径（出口标准第 5 条，D 阶段细则放宽后的版本）：令牌的 iss 必须是
//  1. 设置中心（它的管理凭据可以用于任意调用）；
//  2. 调用方自己的连接身份（门户 / qq 直接替自己的主体调用服务、没有 work 的场景，
//     例如网页终端直调 shell——此时帧头没有 work，唯一能核对的就是「谁在调用」）；
//  3. 这次 work 的入口服务（`work.Entry.ID`）。
//
// 其余情况一律 nil：调用方拿不到声明就不能据此授权，入口按 permission_denied 处理——
// 「签发者不在这条链上」不等于「没有能力」，而是这条令牌对本次调用无效。
//
// work 没有入口（Entry.ID 为空 = 帧头不带 work）时，第 3 条不适用，只剩第 1、2 条；
// 空名字不会与任何真实签发者相等，因此不会退化成"谁都能用"。
//
// 第 2 条在两种认证模式下都只看 Caller.ID：strict 下它是 hello 验签过的连接身份，
// off 下它是帧里自称的 from.id——而 off 本身已经允许自称任何身份（启动日志会警告），
// 令牌还必须由该名字的私钥签发才算数，所以这里没有引入新的伪造面。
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
	if c.ID != "" && c.Claims.Iss == c.ID {
		return c.Claims
	}
	if work.Entry.ID != "" && c.Claims.Iss == work.Entry.ID {
		return c.Claims
	}
	return nil
}

// RequireCap 要求本次调用持有所需能力（cap 是 protocol 的能力名，如 protocol.CapShell）。
//
// 两条分支，看这一帧从哪来（第四步 D 收口的定稿口径）：
//
//  1. **带 work 与 report_to 的调用**（reasoner 派发的工具调用就是这一种）：执行类服务
//     没有会话账本，按调用方身份判断不了「这枚令牌是不是这条 work 的入口签发的」。
//     所以不自己猜，把这一帧的 work 与 cap **原样交回账本**裁定：调 `cap_verify`
//     （目标地址取帧头 report_to，工具不硬编码任何账本服务的名字），账本回
//     `{ok, caps}`。ok=false / 账本不可达 / 鉴权失败一律拒绝（fail closed）。
//     账本认可以后，再由**本服务**核对「我需要的能力在不在 caps 里」。
//     为什么要绕这一跳：reasoner 是无状态单步，令牌随 work 落账、由 step_open 回执带回；
//     若改成信任帧头里自称的入口名，中间服务就能伪造成令牌的签发者。
//
//  2. **不带 work 的直调**（例如网页终端直调 shell）：骨架已经验过签，这里只需再确认
//     签发者就是调用方自己的连接身份，且调用方在名册上声明了 portal 能力标签——
//     只有门户 / qq 这类入口可以替自己的主体签发令牌，普通服务自签的令牌不构成能力
//     （第四步 D 收紧：自签不再是万能的）。形状：见 directCapOf。
//
// 设置中心的管理凭据在两条分支里都放行（它是部署凭据，不是某条链路的主体）。
//
// 拒绝方式是返回一个 code = permission_denied 的 *spv2.Error：处理器把它原样 return，
// spv2 服务端走既有的错误回执路径回 permission_denied 帧。不在这里自己 ReplyError——
// ReplyError 在"回执已成功发出"时返回 nil，把"已拒绝"和"继续执行"混成同一件事是本步
// 最容易踩的坑（C 阶段在设置中心踩过一次）。错误信息点名缺少哪项能力与是哪条路径拒绝的，
// 不包含令牌内容（令牌是凭据，不进错误与日志）。
func (s *Service) RequireCap(call *spv2.Call, cap string) error {
	c := s.Caller(call)
	claims, viaLedger, err := s.capClaimsFor(call, c)
	if err != nil {
		// 账本没确认（不可达 / ok=false / 鉴权失败）：如实拒绝，不静默降级成「没带令牌」。
		s.logger.Printf("%s: 拒绝 %s：账本未确认该能力: %v", s.cfg.Name, call.Frame.Method, err)
		return spv2.ErrCode(spv2.CodePermissionDenied,
			fmt.Sprintf("执行 %s 需要能力 %q：账本未确认该能力（%v）", call.Frame.Method, cap, err), false, nil)
	}
	if claims != nil && claims.Has(cap) {
		return nil
	}
	var msg string
	switch {
	case claims == nil && viaLedger:
		msg = fmt.Sprintf("执行 %s 需要能力 %q：账本没有确认这枚令牌（work 上没有落账的令牌，或签发者不是该 work 的入口）",
			call.Frame.Method, cap)
	case claims == nil:
		msg = fmt.Sprintf("执行 %s 需要能力 %q：本次调用没有可用的能力令牌（未带令牌，或令牌签发者不是调用方 %q，或调用方不是门户）",
			call.Frame.Method, cap, c.ID)
	default:
		msg = fmt.Sprintf("执行 %s 需要能力 %q：令牌（签发者 %q）没有授予该能力",
			call.Frame.Method, cap, claims.Iss)
	}
	s.logger.Printf("%s: 拒绝 %s：%s", s.cfg.Name, call.Frame.Method, msg)
	return spv2.ErrCode(spv2.CodePermissionDenied, msg, false, nil)
}

// capClaimsFor 取这次调用可用的能力声明：带 work + report_to 时由账本裁定（cap_verify），
// 否则走直调口径（签发者 = 调用方本人，且调用方声明了 portal 标签）。
//
// viaLedger 表示走的是账本分支（错误文案据此说明失败点）。claims 为 nil 且 err 为 nil
// 表示「没有可用的能力」（不是"账本不可达"）。
func (s *Service) capClaimsFor(call *spv2.Call, c Caller) (claims *protocol.CapabilityClaims, viaLedger bool, err error) {
	work := strings.TrimSpace(call.Frame.Work)
	reportTo := ""
	if rt := call.Frame.ReportTo; rt != nil {
		reportTo = strings.TrimSpace(rt.ID)
	}
	if work == "" || reportTo == "" {
		return s.directCapOf(c), false, nil
	}
	caps, verr := s.verifyCapWithLedger(work, reportTo, c)
	if verr != nil {
		return nil, true, verr
	}
	if caps == nil {
		return nil, true, nil
	}
	iss := ""
	if c.Claims != nil {
		iss = c.Claims.Iss
	}
	return &protocol.CapabilityClaims{Iss: iss, Caps: caps}, true, nil
}

// verifyCapWithLedger 把这一帧的 work 与 cap 交回账本（cap_verify）裁定能力。
//
// 目标地址取自帧头 report_to（**不硬编码账本服务的名字**：工具不认识、也不该认识
// 「哪一个是会话服务」）。回执 ok=true 时把账本认可的能力原样带回，由调用方再核对
// 「我需要的那一项在不在」。回执 ok=false（账本明确没确认）返回 (nil, nil)。
//
// 传输 / 解码失败返回错误——调用方据此拒绝，绝不把「问不到」当成「有能力」。
func (s *Service) verifyCapWithLedger(work, reportTo string, c Caller) ([]string, error) {
	if c.Token == "" {
		return nil, nil // 没带令牌就没什么可裁定的（拒绝由 RequireCap 的统一文案说明）
	}
	ctx, cancel := context.WithTimeout(context.Background(), capVerifyTimeout)
	defer cancel()
	raw, err := s.CallWithHeader(ctx, reportTo, capVerifyMethod, nil, work, CallHeader{Cap: c.Token})
	if err != nil {
		return nil, fmt.Errorf("账本 %q 无法裁定（%w）", reportTo, err)
	}
	var res protocol.CapVerifyResult
	if err := protocol.DecodeRaw(raw, &res); err != nil {
		return nil, fmt.Errorf("账本 %q 的回执无法解码（%w）", reportTo, err)
	}
	if !res.OK {
		return nil, nil // 账本明确没确认：拒绝（不是错误，文案由调用方统一给）
	}
	return res.Caps, nil
}

// directCapOf 是不带 work 的直调口径：签发者必须是调用方自己的连接身份，且调用方在名册上
// 声明了 portal 能力标签（门户 / qq 替自己的主体签发）。设置中心的管理凭据照旧放行。
//
// 收紧点（第四步 D）：以前「自签即有效」，任何名册里的服务都能自己签一枚 shell 令牌去调
// shell。现在普通服务自签的令牌不构成能力——签名只证明「谁签的」，portal 标签才说明
// 「它有权替主体签」。
func (s *Service) directCapOf(c Caller) *protocol.CapabilityClaims {
	claims := CapsFor(c, spv2.Work{})
	if claims == nil {
		return nil
	}
	if claims.Iss == settingsCenterName {
		return claims
	}
	if !s.cardHasCapability(claims.Iss, protocol.CapPortal) {
		return nil
	}
	return claims
}

// cardHasCapability 判断名册里某个服务的名片是否声明了某个能力标签。
// 名册里没有这个服务 / 没声明该标签都返回 false（没有标签就没有那份授权）。
func (s *Service) cardHasCapability(name, want string) bool {
	if strings.TrimSpace(name) == "" || strings.TrimSpace(want) == "" {
		return false
	}
	for _, card := range s.Roster() {
		if card.Name != name {
			continue
		}
		for _, got := range card.Capabilities {
			if got == want {
				return true
			}
		}
		return false
	}
	return false
}
