package service

// configure 的鉴权（第四步 C：控制面收口）。
//
// 出口标准第 4 条：各服务的 configure（改审批档位、shell 根目录、模型密钥…）只接受
// 两类调用方：
//  1. 设置中心自己——它下发配置的那条连接由 hello 验签确立了连接身份（strict）；
//  2. 带验签通过、且含 admin 能力的令牌的调用方（出口标准第 5 条），且令牌的签发者
//     必须是设置中心的管理凭据或名册里名片声明了 portal 标签的服务——普通服务
//     自签的 admin 令牌不构成 configure 能力（第四步 E3 红队验收发现的漏洞）。
//
// 其他来源一律在修改设置和调用回调前返回 permission_denied。
// 「控制面收口与连接认证模式无关」：off 模式一样要过这一关。
//
// 只认注册目标 settings-center 的名片，地址还必须与本地配置一致。

import (
	"fmt"
	"net/url"
	"strings"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/spv2"
)

// mayConfigure 判断这次 configure 是否由允许的调用方发起。
//
// 认的是 Caller（连接身份 + 能力令牌），不认帧里的 from.id / authority：
//   - 令牌路径：Claims 非 nil 且含 admin（令牌已由 guardHandler 用名册验签，坏令牌的
//     调用到不了这里），并且签发者过得了 adminIssuerAllowed；
//   - 设置中心路径：连接身份（Caller.ID 且 Authenticated）等于名册里"中心地址对应的名字"。
//     off 模式没有连接身份（Authenticated=false），因此"自称是设置中心"不算数——
//     要么是 strict 下验过签的连接，要么带管理令牌。
func (s *Service) mayConfigure(c Caller) (fromCenter, allowed bool) {
	if c.Authenticated && c.ID == settingsCenterName && c.ID == s.centerServiceName() {
		return true, true
	}
	admin := c.Claims != nil && c.Claims.Has(protocol.CapAdmin) && s.adminIssuerAllowed(c.Claims.Iss)
	return false, admin
}

// adminIssuerAllowed 判断一枚 admin 令牌的签发者能否授予 configure 能力。
//
// 口径与执行类服务的直调口径（service.CapsFor / directCapOf）一致：
//   - 设置中心的管理凭据（iss = 设置中心）——部署凭据，不是某条链路的主体；
//   - 名册里名片声明了 portal 标签的服务——只有门户 / qq 这类入口可以替自己的主体
//     签发能力令牌。
//
// 普通服务自签的 admin 令牌两条都不满足，configure 拒绝。名册判定复用
// cardHasCapability，不维护第二份门户名单。
func (s *Service) adminIssuerAllowed(iss string) bool {
	if iss == settingsCenterName {
		return true
	}
	return s.cardHasCapability(iss, protocol.CapPortal)
}

// centerServiceName 同时核对注册时使用的名称和中心地址。其他服务即使声明了
// 相同地址也不能获得中心的配置权限。
func (s *Service) centerServiceName() string {
	target := centerAddrKey(s.cfg.Center)
	if target == "" {
		return ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if centerAddrKey(s.roster[settingsCenterName].Addr) == target {
		return settingsCenterName
	}
	return ""
}

// centerAddrKey 把 /spv2 地址归一成「小写 host + /spv2 路径」，用于比较名册地址与
// Config.Center（容忍缺 ws:// 前缀、尾斜杠、host 大小写差异）。空地址或无法解析 → 空串。
func centerAddrKey(addr string) string {
	addr = strings.TrimSpace(addr)
	if addr == "" {
		return ""
	}
	raw := addr
	if !strings.Contains(raw, "://") {
		raw = "ws://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return ""
	}
	return strings.ToLower(u.Host) + spv2Addr(strings.TrimSuffix(u.Path, "/"))
}

// denyConfigure 回 permission_denied 并说明为什么拒（调用方与排障都要看得见）。
func (s *Service) denyConfigure(call *spv2.Call, c Caller) error {
	center := s.centerServiceName()
	if center == "" {
		center = "（名册里还没确认设置中心）"
	}
	issuer := "（未带令牌）"
	if c.Claims != nil {
		issuer = fmt.Sprintf("%q", c.Claims.Iss)
	}
	msg := fmt.Sprintf("configure 只能由设置中心（连接身份 %q）或门户服务签发 %s 令牌的调用方发起；本次调用方 %q（连接身份已认证=%t，令牌签发者=%s）",
		center, protocol.CapAdmin, c.ID, c.Authenticated, issuer)
	s.logger.Printf("%s: 拒绝 configure：%s", s.cfg.Name, msg)
	return call.ReplyError(spv2.CodePermissionDenied, msg, false, nil)
}
