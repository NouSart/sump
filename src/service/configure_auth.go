package service

// configure 的鉴权（第四步 C：控制面收口）。
//
// 出口标准第 4 条：各服务的 configure（改审批档位、shell 根目录、模型密钥…）只接受
// 两类调用方：
//  1. 设置中心自己——它下发配置的那条连接由 hello 验签确立了连接身份（strict）；
//  2. 带验签通过、且含 admin 能力的令牌的调用方（出口标准第 5 条）。
//
// 其余来源一律 permission_denied，且发生在设置改动与 OnSetting 回调之前（零副作用）。
// 「控制面收口与连接认证模式无关」：off 模式一样要过这一关。
//
// 识别设置中心**不硬编码名字**：骨架配置里只有中心的地址（Config.Center），
// 所以从名册里按地址反查名字（见 centerServiceName）；查不到就按"不是中心"处理。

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
//     调用到不了这里）；
//   - 设置中心路径：连接身份（Caller.ID 且 Authenticated）等于名册里"中心地址对应的名字"。
//     off 模式没有连接身份（Authenticated=false），因此"自称是设置中心"不算数——
//     要么是 strict 下验过签的连接，要么带管理令牌。
func (s *Service) mayConfigure(c Caller) bool {
	if c.Claims != nil && c.Claims.Has(protocol.CapAdmin) {
		return true
	}
	if !c.Authenticated || c.ID == "" {
		return false
	}
	if name := s.centerServiceName(); name != "" && c.ID == name {
		return true
	}
	return false
}

// centerServiceName 从名册里按中心地址反查设置中心的服务名。
//
// 依据只有 Config.Center（地址）：名册里每张名片带自己的 /spv2 地址，地址对上的那条
// 名片的名字就是本服务的设置中心。名册还没同步 / 地址写法不一致 / 配置为空 → 返回空，
// 调用方按"不是中心"处理（fail closed，不会退化成"谁都能 configure"）。
func (s *Service) centerServiceName() string {
	target := centerAddrKey(s.cfg.Center)
	if target == "" {
		return ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for name, card := range s.roster {
		if centerAddrKey(card.Addr) == target {
			return name
		}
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
	msg := fmt.Sprintf("configure 只能由设置中心（连接身份 %q）或持 %s 能力的调用方发起；本次调用方 %q（连接身份已认证=%t，带管理令牌=%t）",
		center, protocol.CapAdmin, c.ID, c.Authenticated, c.Claims != nil)
	s.logger.Printf("%s: 拒绝 configure：%s", s.cfg.Name, msg)
	return call.ReplyError(spv2.CodePermissionDenied, msg, false, nil)
}
