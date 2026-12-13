package protocol

// 帧级能力令牌（第四步 D）的载荷与签发 / 验签助手。
//
// 线上格式（SPv2.1 帧头 cap，字符串）：
//
//	base64url(payload) + "." + base64url(sig)
//
// 两侧都是**无填充** base64url；payload 是 UTF-8 的 JSON，只编码一次：
//
//	{"v":1,"iss":"<签发的服务名>","sub":"<主体标识>","role":"owner"|"guest",
//	 "caps":["shell","files.write",...],"exp":<Unix 秒>,"jti":"<随机标识>"}
//
// 签名对象是**原样的 payload 字节**，不是「解码后再按 Map 序列化一遍」的结果：
// Go / Node / Python 对 Map 的重序列化会给出不同的键序与空白，那等于三套实现各算一个签名。
// 因此 ParseCapability 的顺序是「切分 → 解码 → 验签 → 解析 JSON」：验签只看字节。
//
// 分工：本包只定义令牌形状与「密码学上是否可信」；验签需要名册（iss 的公钥）与
// 「现在几点」（exp），那两件事分别由服务骨架与注入的时钟负责。

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
)

// 能力名（token 的 caps 数组取值）。这些名字是跨服务契约：签发方与校验方
// 必须用同一套字符串，改名字等于改协议（只增不改）。
const (
	// CapShell 允许执行命令（高危：shell 的执行入口要求它）。
	CapShell = "shell"
	// CapFilesWrite 允许写改文件（高危：files 的写入口要求它）。
	CapFilesWrite = "files.write"
	// CapAdmin 允许管理操作（设置中心的 set_setting / reset_setting 与各服务的 configure）。
	CapAdmin = "admin"
	// CapApprove 允许裁决审批（approval 的决定入口要求它）。
	CapApprove = "approve"
	// CapSessionRead 允许跨会话读（session 的跨会话读入口要求它）。
	CapSessionRead = "session.read"
	// CapSessionWrite 允许跨会话写（session 的跨会话写入口要求它）。
	CapSessionWrite = "session.write"
)

// 名册卡片上的能力标签（ServiceCard.Capabilities 的取值，**不是**令牌 caps 的取值）。
const (
	// CapPortal 表示「该服务可以替自己的主体签发能力令牌」（门户 / qq）。
	// 不带 work 的直调（例如网页终端直调 shell）只认这种服务自签的令牌；
	// 普通服务自签的令牌不构成能力（见 service.RequireCap）。
	CapPortal = "portal"
)

// 令牌角色（token 的 role 取值）。
const (
	// RoleOwner 是主人：可以持有任何能力（具体授予什么仍由 caps 决定）。
	RoleOwner = "owner"
	// RoleGuest 是群友等受限主体：只能持有 GuestForbiddenCaps 之外的能力。
	RoleGuest = "guest"
)

// GuestForbiddenCaps 是 guest 令牌不得包含的能力：guest 只保留不需要这些能力的操作。
//
// 这张表是封顶而不是授权：guest 令牌即便漏了某项允许能力，也只是少一个权限；
// 一旦包含这里的任一项，整条令牌被判非法（GuestLegal 返回错误），而不是「忽略该项」——
// 静默削权会让签发方以为自己的令牌有效。
//
// 只读：调用方不得修改这个切片。
var GuestForbiddenCaps = []string{
	CapShell,
	CapFilesWrite,
	CapAdmin,
	CapApprove,
	CapSessionRead,
	CapSessionWrite,
}

// CapabilityClaims 是能力令牌的载荷。
//
// 线上是 JSON（键名即下面的 json 标签），按本结构体字段顺序由签发方编码一次；
// 验签方拿到的是同一串字节，**不得**用本结构体重新序列化后再验签（见文件头注释）。
type CapabilityClaims struct {
	// V 是载荷版本，目前恒为 1。
	V int `json:"v"`
	// Iss 是签发者：必须是在名册里登记过公钥的服务名，且（按服务骨架的口径）
	// 必须是该 work 的入口服务或设置中心。
	Iss string `json:"iss"`
	// Sub 是主体标识（人 / 群友 / 会话账本里的身份），供审计与展示。
	Sub string `json:"sub"`
	// Role 是主体角色：owner 或 guest（见 RoleOwner / RoleGuest）。
	Role string `json:"role"`
	// Caps 是这条令牌携带的能力名（见 CapShell 等常量）。
	Caps []string `json:"caps"`
	// Exp 是过期时刻（Unix 秒）：now >= Exp 即过期。
	Exp int64 `json:"exp"`
	// Jti 是这条令牌的随机标识（审计与去重用），不是签名的一部分之外的语义。
	Jti string `json:"jti"`
}

// Has 判断令牌是否携带某个能力。
func (c CapabilityClaims) Has(cap string) bool {
	for _, got := range c.Caps {
		if got == cap {
			return true
		}
	}
	return false
}

// GuestLegal 校验「guest 不得持有高危能力」这条规则，并顺带拒绝未知角色。
//
// 规则：
//  1. role=owner：合法（owner 能持有什么仍由 caps 决定，本函数不做授权判定）；
//  2. role=guest：不得包含 GuestForbiddenCaps 中的任何能力，否则返回错误；
//  3. 其它角色：返回错误（令牌的 role 只有 owner / guest 两个取值，未知角色不能靠默认放行）。
func (c CapabilityClaims) GuestLegal() error {
	switch c.Role {
	case RoleOwner:
		return nil
	case RoleGuest:
		for _, forbidden := range GuestForbiddenCaps {
			if c.Has(forbidden) {
				return fmt.Errorf("guest 令牌不得包含能力 %q（%s 的 guest 只保留不需要该能力的操作）", forbidden, forbidden)
			}
		}
		return nil
	default:
		return fmt.Errorf("能力令牌的 role 只能是 %s / %s，收到 %q", RoleOwner, RoleGuest, c.Role)
	}
}

// CapVerifyResult 是 session 的 cap_verify 回执：由**账本**裁定一枚能力令牌。
//
// 为什么要有这一跳：reasoner 是无状态单步，执行类服务（shell / batch / mcp / files 写 /
// approval）没有会话账本，按骨架的 CapsFor 只能核对「调用方是谁」，无法判断一枚令牌是不是
// 这条 work 的入口签发的。让执行类服务相信帧头里自称的入口名，等于把签发者判定交给发送方；
// 所以改由账本回答：帧头令牌与 works.cap_token 逐字节相同、且 claims.iss 等于该 work 的
// entry 时 ok=true，并把令牌声明里的能力原样交回，由工具自己核对「我需要的那项在不在」。
//
// 只增不改：这是一条新 method 的回执形状，既有 method 的载荷不变。
type CapVerifyResult struct {
	// OK 表示账本认可了这枚令牌（ok=false 时不区分失败原因，避免成为探测接口）。
	OK bool `msgpack:"ok" json:"ok"`
	// Caps 是账本认可的那枚令牌声明里的能力名（ok=false 时为空）。
	Caps []string `msgpack:"caps" json:"caps"`
}

// SignCapability 用 Ed25519 私钥种子（32 字节）签发一条能力令牌。
// 返回 base64url(payload) + "." + base64url(sig)；payload 是 claims 按结构体字段顺序
// 编码一次的 JSON，签名就针对这串字节。种子长度非法或编码失败都返回错误——
// 不返回「半条」令牌，也不返回空签名（空签名永远验不过，等于把错误推给对端）。
func SignCapability(seed []byte, claims CapabilityClaims) (string, error) {
	if len(seed) != ed25519.SeedSize {
		return "", fmt.Errorf("能力令牌签名种子应为 %d 字节，实际 %d 字节", ed25519.SeedSize, len(seed))
	}
	payload, err := json.Marshal(claims)
	if err != nil {
		return "", fmt.Errorf("能力令牌载荷 JSON 编码失败: %w", err)
	}
	key := ed25519.NewKeyFromSeed(seed)
	sig := ed25519.Sign(key, payload)
	return base64.RawURLEncoding.EncodeToString(payload) + "." + base64.RawURLEncoding.EncodeToString(sig), nil
}

// ParseCapability 用 Ed25519 公钥（32 字节原值，不是 base64url 文本）校验能力令牌，
// 通过后返回载荷。每一步失败都返回错误并指明是哪一步：
// 切分 → 解码载荷 → 解码签名 → 验签 → 解析 JSON。
//
// 验签针对**解码后的 payload 原始字节**：载荷的键序、空白与签发时一致才验得过，
// 这正是跨语言实现不重新序列化的保证。exp 不在这里检查（需要「现在几点」，
// 由调用方注入时钟后判定）；iss 是否可信（名册里有没有它的公钥、它是不是这个 work
// 的入口服务）同样由调用方判定——本函数只回答「这串字节是不是这把钥匙签的」。
func ParseCapability(pub []byte, token string) (CapabilityClaims, error) {
	var claims CapabilityClaims
	if strings.Count(token, ".") != 1 {
		return claims, fmt.Errorf("能力令牌格式非法：应形如 base64url(payload).base64url(sig)，恰好一个分隔符 '.'")
	}
	payloadText, sigText, _ := strings.Cut(token, ".")
	payload, err := base64.RawURLEncoding.DecodeString(payloadText)
	if err != nil {
		return claims, fmt.Errorf("能力令牌载荷不是无填充 base64url: %w", err)
	}
	if len(payload) == 0 {
		return claims, fmt.Errorf("能力令牌载荷为空")
	}
	rawSig, err := base64.RawURLEncoding.DecodeString(sigText)
	if err != nil {
		return claims, fmt.Errorf("能力令牌签名不是无填充 base64url: %w", err)
	}
	if len(rawSig) != ed25519.SignatureSize {
		return claims, fmt.Errorf("能力令牌签名应为 %d 字节，实际 %d 字节", ed25519.SignatureSize, len(rawSig))
	}
	if len(pub) != ed25519.PublicKeySize {
		return claims, fmt.Errorf("能力令牌验签公钥应为 %d 字节，实际 %d 字节", ed25519.PublicKeySize, len(pub))
	}
	if !ed25519.Verify(ed25519.PublicKey(pub), payload, rawSig) {
		return claims, fmt.Errorf("能力令牌验签失败：载荷或签名被改动，或不是这把公钥签发的")
	}
	if err := json.Unmarshal(payload, &claims); err != nil {
		return claims, fmt.Errorf("能力令牌载荷不是合法 JSON: %w", err)
	}
	return claims, nil
}
