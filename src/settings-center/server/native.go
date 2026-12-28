package server

// settings-center 的原生 SPv2.1 控制面。
//
// 这是引导面，不是业务面：register / heartbeat / report 仍复用 hub 与 settings 的
// 同一套逻辑；中心广播的 roster / settings 直接以 SPv2 event 下发。

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/settings-center/bootstrap"
	"github.com/NouSart/sump/settings-center/hub"
	"github.com/NouSart/sump/spv2"
)

// validatePubkey 校验注册载荷里的 Ed25519 公钥：空 = 未提供（格式校验放过它，
// strict 下由 checkRegisterHelloAuth 统一拒绝）；非空时必须是 32 字节、无填充 base64url（RFC 8032）。
func validatePubkey(pubkey string) error {
	if pubkey == "" {
		return nil
	}
	raw, err := base64.RawURLEncoding.DecodeString(pubkey)
	if err != nil {
		return fmt.Errorf("pubkey 不是无填充 base64url: %w", err)
	}
	if len(raw) != ed25519.PublicKeySize {
		return fmt.Errorf("pubkey 应为 %d 字节，收到 %d 字节", ed25519.PublicKeySize, len(raw))
	}
	return nil
}

// checkEnrollToken 在 strict 模式下校验注册令牌：用 SHA-256 的十六进制做常量时间比较。
// 名字未登记与令牌错误都算拒绝（不区分两者，避免把「哪些名字存在」当探测面）。
func (s *Server) checkEnrollToken(reg protocol.RegisterPayload) error {
	if s.authMode != AuthModeStrict {
		return nil
	}
	sum := sha256.Sum256([]byte(reg.EnrollToken))
	got := fmt.Sprintf("%x", sum)
	entry, registered := s.enrollment[reg.Name]
	if !registered || subtle.ConstantTimeCompare([]byte(got), []byte(entry.Hash)) != 1 {
		return fmt.Errorf("服务名 %q 的注册令牌缺失或与登记不符", reg.Name)
	}
	return nil
}

// checkPortalTag 校验「名片声明 portal 能力标签」只能来自引导清单里登记为门户的名字。
//
// 为什么要有这一条：portal 标签是「可以替自己的主体签发能力令牌」的资格（见
// service.RequireCap 的直调口径与 session 的跨会话口径）。若只凭注册载荷自报，
// 任何完成注册的服务都能给自己加这个标签，标签就等于没有约束。准入放在引导清单里
// （与注册令牌同级，由 settings-center -bootstrap -portal 授予），注册时在这里核对。
//
// 与鉴定模式的关系：**两种模式都校验**。off 模式不校验注册令牌（保持本地调试口径），
// 但标签与清单不一致仍然拒绝——放宽的是「谁在注册」，不是「谁能当门户」。
//
// 反向不强制：清单里是门户、名片却没声明标签是允许的（门户可以以后放弃标签）。
func (s *Server) checkPortalTag(reg protocol.RegisterPayload) error {
	if !hasTag(reg.Capabilities, protocol.CapPortal) {
		return nil
	}
	if entry, ok := s.enrollment[reg.Name]; ok && entry.Portal {
		return nil
	}
	return fmt.Errorf("服务名 %q 在名片里声明了 %q 能力标签，但该名字未被登记为门户（引导清单里 portal=false）；门户标记由 settings-center -bootstrap -portal <服务名> 授予",
		reg.Name, protocol.CapPortal)
}

// hasTag 判断名片的能力标签里有没有 want（空名字 / 空标签都不算）。
func hasTag(tags []string, want string) bool {
	if want == "" {
		return false
	}
	for _, got := range tags {
		if got == want {
			return true
		}
	}
	return false
}

// countPortals 数清单里登记为门户的服务名（启动日志用）。
func countPortals(m bootstrap.Manifest) int {
	n := 0
	for _, entry := range m {
		if entry.Portal {
			n++
		}
	}
	return n
}

func newNativeServer(s *Server) (*spv2.Server, error) {
	methods := selfMethods()
	card := spv2.Card{
		Protocol: spv2.ProtocolVersion, Name: selfServiceName, Actor: spv2.ServiceRef(selfServiceName),
		Version: "settings-center-native/0.1", Description: "服务注册 · 全局信息 · 设置与调度",
		Methods: methods, Limits: spv2.Limits{MaxBody: 1 << 20},
		Observability: spv2.Observability{Health: true, Metrics: true, Format: "spv2.metrics.v1"},
	}
	opts := []spv2.ServerOption{spv2.WithMaxMessageBytes(1 << 20)}
	// 连接认证：strict 时配置 verifier。设置中心的特殊之处是「没有持久名册」：
	// 名册里已有公钥的名字当场验签；第一次出现的名字只做结构记录，真正的验签在
	// register 时用载荷里的 pubkey 完成（见 hello_auth.go 的 checkRegisterHelloAuth）。
	if s.authMode == AuthModeStrict {
		opts = append(opts, spv2.WithHelloAuth(s.verifyHelloAuth))
	}
	srv, err := spv2.NewServer(card, opts...)
	if err != nil {
		return nil, err
	}
	// strict 下每个 method 先过 guardHandler：帧的 from.id 必须等于连接身份，
	// 不一致的 call 回 permission_denied、event 丢弃，处理器不执行（零副作用）。
	srv.Handle("register", s.guardHandler("register", s.nativeRegister))
	srv.Handle("heartbeat", s.guardHandler("heartbeat", s.nativeHeartbeat))
	srv.Handle("report", s.guardHandler("report", s.nativeReport))
	srv.Handle("ping", s.guardHandler("ping", s.nativePing))
	srv.Handle("roster", s.guardHandler("roster", s.nativeRoster))
	srv.Handle("list_settings", s.guardHandler("list_settings", s.nativeListSettings))
	srv.Handle("set_setting", s.guardHandler("set_setting", s.nativeSetSetting))
	srv.Handle("reset_setting", s.guardHandler("reset_setting", s.nativeResetSetting))
	srv.Handle("report_setting", s.guardHandler("report_setting", s.nativeReportSetting))
	return srv, nil
}

// selfMethods 是设置中心自己的 method 声明：hello 卡与名册条目共用同一份（不维护第二份）。
// 每个 method 都带真实 input/output JSON Schema（不再是只有 {"type":"object"} 的占位）。
func selfMethods() []spv2.Method {
	return []spv2.Method{
		{
			Name: "register", Shape: spv2.ShapeCall, Version: 1,
			Input: registerSchema(), Output: rosterSchema(), Description: "注册服务并返回名册",
		},
		{
			Name: "heartbeat", Shape: spv2.ShapeEvent, Version: 1,
			Input:  schemaObject(map[string]any{"status": schemaString("ok / bye")}),
			Output: objectSchema(), Description: "心跳 / bye",
		},
		{
			Name: "report", Shape: spv2.ShapeCall, Version: 1,
			Input: withDescription(schemaObject(map[string]any{
				"kind":    schemaString("错误类别（上报方自定）"),
				"message": schemaString("错误简述"),
			}, "message"), "{kind?, message}"),
			Output: withDescription(schemaObject(map[string]any{"status": schemaString("ok")}, "status"),
				"回执（中心记日志并交给消费挂点）"),
			Description: "错误上报",
		},
		{
			Name: "ping", Shape: spv2.ShapeCall, Version: 1,
			Input: objectSchema(),
			Output: withDescription(schemaObject(map[string]any{
				"pong": schemaBoolean("连通性"),
				"who":  schemaString("应答方服务名"),
			}, "pong", "who"), "pong（连通性测试）"),
			Description: "连通性测试",
		},
		{
			Name: "roster", Shape: spv2.ShapeCall, Version: 1,
			Input: objectSchema(), Output: withDescription(rosterSchema(), "最新全量服务清单（DNS 式拉取）"),
			Description: "拉取最新全量服务清单",
		},
		{
			Name: "list_settings", Shape: spv2.ShapeCall, Version: 1,
			Input:  schemaObject(map[string]any{"service": schemaString("按服务名过滤（可省）")}),
			Output: settingsResultSchema(), Description: "列出设置项",
		},
		{
			Name: "set_setting", Shape: spv2.ShapeCall, Version: 1,
			Input: schemaObject(map[string]any{
				"service": schemaString("服务名"),
				"key":     schemaString("设置键"),
				"value":   schemaString("覆盖值"),
			}, "service", "key", "value"),
			Output: settingsResultSchema(), Description: "设置某项覆盖值并下发",
		},
		{
			Name: "reset_setting", Shape: spv2.ShapeCall, Version: 1,
			Input: schemaObject(map[string]any{
				"service": schemaString("服务名"),
				"key":     schemaString("设置键"),
			}, "service", "key"),
			Output: settingsResultSchema(), Description: "清除覆盖值，回落声明的默认值",
		},
		{
			Name: "report_setting", Shape: spv2.ShapeCall, Version: 1,
			Input: schemaObject(map[string]any{
				"service":      schemaString("服务名"),
				"key":          schemaString("设置键"),
				"value":        schemaString("普通项实际值（协商后须传，允许空串）"),
				"set":          schemaBoolean("秘密项是否已有值（协商后须传，允许 false）"),
				"seq":          schemaInteger("服务侧单调序号"),
				"registration": schemaString("本次注册的设置标识"),
				"revision":     schemaInteger("对应的设置受理序号"),
				"state":        schemaString("对该次操作的确认结果"),
			}, "service", "key"),
			Output: settingsResultSchema(), Description: "服务回传设置的实际值（不改覆盖值）",
		},
	}
}

// objectSchema 是「空对象」的通用 Schema（协议 method 的输入/输出占位，properties 为空）。
func objectSchema() map[string]any { return map[string]any{"type": "object"} }

// withDescription 给 Schema 补顶层 description。设置中心自己的 method 把给人看的散文放在
// input/output Schema 顶层 description 里；hello 卡与名册条目共用这一份声明。
func withDescription(schema map[string]any, desc string) map[string]any {
	schema["description"] = desc
	return schema
}

func schemaObject(props map[string]any, required ...string) map[string]any {
	s := map[string]any{"type": "object"}
	if props != nil {
		s["properties"] = props
	}
	if len(required) > 0 {
		s["required"] = required
	}
	return s
}

func schemaString(desc string) map[string]any {
	return map[string]any{"type": "string", "description": desc}
}
func schemaInteger(desc string) map[string]any {
	return map[string]any{"type": "integer", "description": desc}
}
func schemaBoolean(desc string) map[string]any {
	return map[string]any{"type": "boolean", "description": desc}
}
func schemaArrayOf(items map[string]any) map[string]any {
	return map[string]any{"type": "array", "items": items}
}

// methodSchema 是 spv2.Method 的公开线格式（名册 methods[] 与 hello 卡共用）。
func methodSchema() map[string]any {
	return schemaObject(map[string]any{
		"name":               schemaString("method 名"),
		"shape":              schemaString("call / event"),
		"version":            schemaInteger("方法版本"),
		"tool":               schemaBoolean("是否暴露给 LLM"),
		"idempotent":         schemaBoolean("是否幂等"),
		"idempotency_ttl_ms": schemaInteger("幂等键保留毫秒"),
		"streaming":          schemaBoolean("是否支持流"),
		"long_running":       schemaBoolean("受理即回执"),
		"batchable":          schemaBoolean("可被 batch 批量调用"),
		"timeout_ms":         schemaInteger("处理超时毫秒"),
		"description":        schemaString("方法说明"),
		"input":              objectSchema(),
		"output":             objectSchema(),
	}, "name", "shape", "version")
}

func settingSchema() map[string]any {
	return schemaObject(map[string]any{
		"key":      schemaString("设置键"),
		"default":  schemaString("预设值"),
		"secret":   schemaBoolean("值不进设置中心"),
		"readonly": schemaBoolean("不可改"),
		"set":      schemaBoolean("秘密项是否已有值"),
		"label":    schemaString("中文名"),
		"hint":     schemaString("说明"),
		"kind":     schemaString("控件类型"),
		"options":  schemaArrayOf(schemaString("候选值")),
		"unit":     schemaString("单位符号"),
	}, "key")
}

func settingViewSchema() map[string]any {
	return schemaObject(map[string]any{
		"key":          schemaString("设置键"),
		"value":        schemaString("中心受理的目标值"),
		"registration": schemaString("本次注册的设置标识"),
		"revision":     schemaInteger("设置受理序号"),
		"state":        schemaString("下发状态，与实际值分开"),
		"default":      schemaString("声明的默认值"),
		"overridden":   schemaBoolean("是否处于覆盖状态"),
		"secret":       schemaBoolean("值由服务自己持有"),
		"readonly":     schemaBoolean("不可改"),
		"set":          schemaBoolean("秘密项是否已有值"),
		"actual":       schemaString("服务侧自报的实际值"),
		"reported":     schemaBoolean("服务是否回传过实际值"),
		"label":        schemaString("中文名"),
		"hint":         schemaString("说明"),
		"kind":         schemaString("控件类型"),
		"options":      schemaArrayOf(schemaString("候选值")),
		"unit":         schemaString("单位符号"),
	}, "key", "value", "default", "overridden", "actual")
}

func settingsResultSchema() map[string]any {
	serviceSettings := schemaObject(map[string]any{
		"service":  schemaString("服务名"),
		"settings": schemaArrayOf(settingViewSchema()),
	}, "service")
	return schemaObject(map[string]any{"services": schemaArrayOf(serviceSettings)}, "services")
}

func serviceCardSchema() map[string]any {
	return schemaObject(map[string]any{
		"name":         schemaString("服务名"),
		"addr":         schemaString("服务 /spv2 地址"),
		"title":        schemaString("中文短名"),
		"description":  schemaString("功能简介"),
		"methods":      schemaArrayOf(methodSchema()),
		"heartbeat_ms": schemaInteger("心跳间隔（毫秒）"),
		"pubkey":       schemaString("Ed25519 验签公钥（32 字节无填充 base64url）"),
		"capabilities": schemaArrayOf(schemaString("能力标签，例如 portal（可以替自己的主体签发能力令牌）")),
	}, "name", "addr")
}

func rosterSchema() map[string]any {
	return schemaObject(map[string]any{
		"services":             schemaArrayOf(serviceCardSchema()),
		"revision":             schemaInteger("名册修订号"),
		"setting_registration": schemaString("本次注册的设置标识，仅在注册回执中返回"),
	}, "services", "revision")
}

func registerSchema() map[string]any {
	return schemaObject(map[string]any{
		"name":          schemaString("服务名"),
		"addr":          schemaString("服务 /spv2 地址"),
		"title":         schemaString("中文短名"),
		"description":   schemaString("功能简介"),
		"methods":       schemaArrayOf(methodSchema()),
		"settings":      schemaArrayOf(settingSchema()),
		"heartbeat_ms":  schemaInteger("心跳间隔（毫秒）"),
		"setting_order": schemaBoolean("支持按注册关系和键识别设置版本"),
		"enroll_token":  schemaString("注册令牌明文（鉴权严格时必填；中心只保存它的哈希）"),
		"pubkey":        schemaString("Ed25519 验签公钥（32 字节无填充 base64url）"),
		"capabilities":  schemaArrayOf(schemaString("能力标签，例如 portal（可以替自己的主体签发能力令牌）")),
	}, "name", "addr")
}

func nativeError(call *spv2.Call, err error) error {
	if errors.Is(err, hub.ErrSaveSettings) {
		return call.ReplyError(spv2.CodeInternal, hub.ErrSaveSettings.Error(), true, nil)
	}
	return call.ReplyError(spv2.CodeInvalidArgument, err.Error(), false, nil)
}

func (s *Server) nativeRegister(_ context.Context, call *spv2.Call) error {
	var reg protocol.RegisterPayload
	if err := call.Frame.DecodeBody(&reg); err != nil {
		return nativeError(call, err)
	}
	if reg.Name == "" || reg.Addr == "" {
		return call.ReplyError(spv2.CodeInvalidArgument, "register: name and addr required", false, nil)
	}
	if reg.HeartbeatMS < 0 || reg.HeartbeatMS > hub.MaxHeartbeatMS {
		return call.ReplyError(spv2.CodeInvalidArgument, "register: heartbeat_ms 超出有效范围", false, nil)
	}
	// 名册体积上限：单 method 的 input+output ≤16KiB、整卡 methods ≤256KiB。
	// 超限拒绝注册（零副作用，不静默截断）；details 带 method 名、实际字节数与上限。
	if err := protocol.ValidateMethodsSize(reg.Methods); err != nil {
		var tooLarge *protocol.MethodSizeError
		var details map[string]any
		if errors.As(err, &tooLarge) {
			details = tooLarge.Details()
		}
		return call.ReplyError(spv2.CodeInvalidArgument, err.Error(), false, details)
	}
	// 公钥形状先查（格式错误是参数问题）；鉴权严格时再查注册令牌
	// （缺失 / 错误一律 permission_denied，且发生在任何名册 / 设置改动之前 → 零副作用）。
	if err := validatePubkey(reg.Pubkey); err != nil {
		return call.ReplyError(spv2.CodeInvalidArgument, "register: "+err.Error(), false, nil)
	}
	// 连接认证（strict）：把这次 register 与它的 hello.auth 绑定——用载荷里的 pubkey
	// 验签。缺失 pubkey / 验签不符一律 permission_denied，且发生在任何名册 / 设置改动之前。
	if err := s.checkRegisterHelloAuth(reg, call); err != nil {
		return call.ReplyError(spv2.CodePermissionDenied, "register: "+err.Error(), false, nil)
	}
	if err := s.checkEnrollToken(reg); err != nil {
		return call.ReplyError(spv2.CodePermissionDenied, err.Error(), false, nil)
	}
	// 门户标签准入（第四步 E1 加固）：名片声明 portal 必须是引导清单登记过的名字。
	// 与鉴权模式无关；同样发生在名册 / 设置声明的任何改动之前（拒绝即零副作用）。
	if err := s.checkPortalTag(reg); err != nil {
		return call.ReplyError(spv2.CodePermissionDenied, "register: "+err.Error(), false, nil)
	}
	if s.authMode == AuthModeStrict {
		// 这条连接已经用载荷公钥验过 hello：待验证记录用完了，清掉（不留给下一条连接）。
		s.clearHelloAuths(reg.Name)
	}
	registration := ""
	if reg.SettingOrder && len(reg.Settings) > 0 {
		registration = spv2.NewID()
	}
	result, replyErr := s.hub.RegisterWithSettings(reg.Card(), call.EventSender(), s.settings, reg.Settings, registration, func(roster protocol.RosterPayload) error {
		return call.Reply(roster)
	})
	if errors.Is(replyErr, hub.ErrInvalidSettings) || errors.Is(replyErr, hub.ErrSaveSettings) {
		return nativeError(call, replyErr)
	}
	if replyErr != nil {
		return replyErr
	}
	if result.CardChanged {
		s.logger.Printf("原生注册: %s (%s)", reg.Name, reg.Addr)
	} else {
		s.logger.Printf("原生重连: %s（名片无变化）", reg.Name)
	}
	if len(result.Plan) > 0 {
		go s.pushSettings(reg.Name, result.Plan, "register")
	} else if result.SettingsChanged {
		s.broadcastSettings(protocol.SettingsEventPayload{Cause: "register", Service: reg.Name})
	}
	return nil
}

func (s *Server) nativeHeartbeat(_ context.Context, call *spv2.Call) error {
	var hb protocol.HeartbeatPayload
	if err := call.Frame.DecodeBody(&hb); err != nil {
		if call.Frame.Type == spv2.TypeCall {
			return nativeError(call, err)
		}
		return err
	}
	from := call.Frame.From.ID
	if hb.Status == "bye" {
		// 告别只接受「注册了该名字的那条连接」：别的连接发 bye 不能把别人摘下线。
		// 与鉴权模式无关，永远生效。
		roster, accepted := s.hub.Bye(from, call.EventSender())
		if !accepted {
			s.logger.Printf("拒绝下线: %q 的 bye 来自未注册该名字的连接", from)
			if call.Frame.Type == spv2.TypeCall {
				return call.ReplyError(spv2.CodePermissionDenied, "bye 只能由注册该名字的连接发出", false, nil)
			}
			return nil
		}
		s.hub.Broadcast(roster)
		s.logger.Printf("原生下线: %s（告别）", from)
		return nil
	}
	if roster, missed, resurrected := s.hub.Heartbeat(from, call.EventSender()); resurrected {
		s.hub.Broadcast(roster)
		plans := s.settings.RecoveryPlan(from, missed)
		// 先取走明确未发送的普通项。其余结果未知的项只读回，不再下发。
		var unresolved []protocol.SettingResult
		for _, v := range s.settings.Items(from) {
			if v.Registration != "" && v.State == protocol.SettingUnconfirmed {
				unresolved = append(unresolved, protocol.SettingResult{Key: v.Key, Registration: v.Registration, Revision: v.Revision, State: v.State})
			}
		}
		if len(unresolved) > 0 {
			s.hub.RecheckSettings(from, call.EventSender(), unresolved)
		}
		for cause, plan := range plans {
			go s.pushSettings(from, plan, cause)
		}
	}
	return nil
}

func (s *Server) nativeReport(_ context.Context, call *spv2.Call) error {
	var p protocol.ReportPayload
	if err := call.Frame.DecodeBody(&p); err != nil {
		return nativeError(call, err)
	}
	if p.Message == "" {
		return call.ReplyError(spv2.CodeInvalidArgument, "report: message 必填", false, nil)
	}
	from := call.Frame.From.ID
	kind := p.Kind
	if kind == "" {
		kind = "-"
	}
	s.logger.Printf("原生上报 %s [%s]: %s", from, kind, p.Message)
	if fn := s.cfg.OnReport; fn != nil {
		fn(from, p)
	}
	return call.Reply(map[string]any{"status": "ok"})
}

func (s *Server) nativePing(_ context.Context, call *spv2.Call) error {
	return call.Reply(map[string]any{"pong": true, "who": selfServiceName})
}

func (s *Server) nativeRoster(_ context.Context, call *spv2.Call) error {
	return call.Reply(s.hub.Snapshot())
}

func (s *Server) nativeListSettings(_ context.Context, call *spv2.Call) error {
	var p protocol.SettingsListPayload
	if err := call.Frame.DecodeBody(&p); err != nil {
		return nativeError(call, err)
	}
	return call.Reply(protocol.SettingsResult{Services: s.settings.List(p.Service)})
}

func (s *Server) nativeSetSetting(_ context.Context, call *spv2.Call) error {
	// 控制面收口（第四步 C）：改动设置必须持 admin 能力。
	// 在解码 / 落盘 / 下发之前判：拒绝时设置不变、不发事件、不推送（零副作用）。
	if err := s.requireCapability(call, "set_setting", protocol.CapAdmin); err != nil {
		return err
	}
	// 必填字段不存在或为 null 时不能按用户主动清空处理。
	var p struct {
		Service string  `msgpack:"service"`
		Key     string  `msgpack:"key"`
		Value   *string `msgpack:"value"`
	}
	if err := call.Frame.DecodeBody(&p); err != nil || p.Value == nil {
		return call.ReplyError(spv2.CodeInvalidArgument, "set_setting 需要字符串 value，清空请传空串", false, nil)
	}
	ss, item, err := s.settings.Change(p.Service, p.Key, p.Value)
	if err != nil {
		return nativeError(call, err)
	}
	s.applyOrPush(p.Service, item, "set_setting")
	return call.Reply(protocol.SettingsResult{Services: []protocol.ServiceSettings{ss}})
}

func (s *Server) nativeResetSetting(_ context.Context, call *spv2.Call) error {
	// 与 set_setting 同一口径：清除覆盖值同样是改设置，必须持 admin 能力。
	if err := s.requireCapability(call, "reset_setting", protocol.CapAdmin); err != nil {
		return err
	}
	var p protocol.ResetSettingPayload
	if err := call.Frame.DecodeBody(&p); err != nil {
		return nativeError(call, err)
	}
	ss, item, err := s.settings.Change(p.Service, p.Key, nil)
	if err != nil {
		return nativeError(call, err)
	}
	s.applyOrPush(p.Service, item, "reset_setting")
	return call.Reply(protocol.SettingsResult{Services: []protocol.ServiceSettings{ss}})
}

func (s *Server) nativeReportSetting(_ context.Context, call *spv2.Call) error {
	var p protocol.SettingReport
	if err := call.Frame.DecodeBody(&p); err != nil {
		return nativeError(call, err)
	}
	ss, accepted, err := s.settings.ReportFrom(s.hub, call.Frame.From.ID, call.EventSender(), p)
	if errors.Is(err, hub.ErrRetiredReporter) {
		return call.ReplyError(spv2.CodePermissionDenied, err.Error(), false, nil)
	}
	if err != nil {
		return nativeError(call, err)
	}
	if accepted {
		s.broadcastSettings(protocol.SettingsEventPayload{
			Cause: "report_setting", Service: p.Service,
			Results: []protocol.SettingResult{{Key: p.Key, OK: p.State == "" || p.State == protocol.SettingApplied, Registration: p.Registration, Revision: p.Revision, State: p.State}},
		})
	}
	return call.Reply(protocol.SettingsResult{Services: []protocol.ServiceSettings{ss}})
}
