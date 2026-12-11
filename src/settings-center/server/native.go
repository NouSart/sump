package server

// settings-center 的原生 SPv2.1 控制面。
//
// 这是引导面，不是业务面：register / heartbeat / report 仍复用 hub 与 settings 的
// 同一套逻辑；中心广播的 roster / settings 直接以 SPv2 event 下发。

import (
	"context"
	"errors"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/spv2"
)

type nativeConn struct {
	call *spv2.Call
	name string
}

func (c *nativeConn) SendEvent(typ string, payload any) error {
	return c.call.SendEvent(typ, payload)
}

func (c *nativeConn) Close() error { return c.call.Close() }

func newNativeServer(s *Server) (*spv2.Server, error) {
	methods := selfMethods()
	card := spv2.Card{
		Protocol: spv2.ProtocolVersion, Name: selfServiceName, Actor: spv2.ServiceRef(selfServiceName),
		Version: "settings-center-native/0.1", Description: "服务注册 · 全局信息 · 设置与调度",
		Methods: methods, Limits: spv2.Limits{MaxBody: 1 << 20},
		Observability: spv2.Observability{Health: true, Metrics: true, Format: "spv2.metrics.v1"},
	}
	srv, err := spv2.NewServer(card, spv2.WithMaxMessageBytes(1<<20))
	if err != nil {
		return nil, err
	}
	srv.Handle("register", s.nativeRegister)
	srv.Handle("heartbeat", s.nativeHeartbeat)
	srv.Handle("report", s.nativeReport)
	srv.Handle("ping", s.nativePing)
	srv.Handle("roster", s.nativeRoster)
	srv.Handle("list_settings", s.nativeListSettings)
	srv.Handle("set_setting", s.nativeSetSetting)
	srv.Handle("reset_setting", s.nativeResetSetting)
	srv.Handle("report_setting", s.nativeReportSetting)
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
				"service": schemaString("服务名"),
				"key":     schemaString("设置键"),
				"value":   schemaString("服务侧实际值（可省）"),
				"set":     schemaBoolean("秘密项是否已有值"),
				"seq":     schemaInteger("服务侧单调序号"),
			}, "service", "key"),
			Output: settingsResultSchema(), Description: "服务回传设置的实际值（不改覆盖值）",
		},
	}
}

// objectSchema 是「空对象」的通用 Schema（协议 method 的输入/输出占位，properties 为空）。
func objectSchema() map[string]any { return map[string]any{"type": "object"} }

// withDescription 给 Schema 补顶层 description。设置中心的 provides 过渡期字段由 methods 派生，
// Input/Output 的散文就是这里——迁移前手写 provides 里的那几句原样搬进来。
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

func provideSchema() map[string]any {
	return schemaObject(map[string]any{
		"action":       schemaString("动作名"),
		"input":        schemaString("输入描述（散文）"),
		"output":       schemaString("输出描述（散文）"),
		"tool":         schemaBoolean("是否暴露给 LLM"),
		"long_running": schemaBoolean("受理即回执"),
		"batchable":    schemaBoolean("可被 batch 批量调用"),
	}, "action")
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
		"key":        schemaString("设置键"),
		"value":      schemaString("当前生效值"),
		"default":    schemaString("声明的默认值"),
		"overridden": schemaBoolean("是否处于覆盖状态"),
		"secret":     schemaBoolean("值由服务自己持有"),
		"readonly":   schemaBoolean("不可改"),
		"set":        schemaBoolean("秘密项是否已有值"),
		"actual":     schemaString("服务侧自报的实际值"),
		"reported":   schemaBoolean("服务是否回传过实际值"),
		"label":      schemaString("中文名"),
		"hint":       schemaString("说明"),
		"kind":       schemaString("控件类型"),
		"options":    schemaArrayOf(schemaString("候选值")),
		"unit":       schemaString("单位符号"),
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
		"provides":     schemaArrayOf(provideSchema()),
		"methods":      schemaArrayOf(methodSchema()),
		"heartbeat_ms": schemaInteger("心跳间隔（毫秒）"),
	}, "name", "addr")
}

func rosterSchema() map[string]any {
	return schemaObject(map[string]any{
		"services": schemaArrayOf(serviceCardSchema()),
		"revision": schemaInteger("名册修订号"),
	}, "services", "revision")
}

func registerSchema() map[string]any {
	return schemaObject(map[string]any{
		"name":         schemaString("服务名"),
		"addr":         schemaString("服务 /spv2 地址"),
		"title":        schemaString("中文短名"),
		"description":  schemaString("功能简介"),
		"provides":     schemaArrayOf(provideSchema()),
		"methods":      schemaArrayOf(methodSchema()),
		"settings":     schemaArrayOf(settingSchema()),
		"heartbeat_ms": schemaInteger("心跳间隔（毫秒）"),
	}, "name", "addr")
}

func nativeError(call *spv2.Call, err error) error {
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
	nc := &nativeConn{call: call, name: reg.Name}
	roster, changed := s.hub.Register(reg.Card(), nc)
	declChanged := s.settings.Declare(reg.Name, reg.Settings)
	if err := call.Reply(roster); err != nil {
		return err
	}
	if changed {
		s.hub.Broadcast(roster)
		s.logger.Printf("原生注册: %s (%s)", reg.Name, reg.Addr)
	} else {
		s.logger.Printf("原生重连: %s（名片无变化）", reg.Name)
	}
	if len(reg.Settings) > 0 {
		if items := s.settings.PushItems(reg.Name); len(items) > 0 {
			go s.pushSettings(reg.Name, items, "register")
		} else if declChanged {
			s.broadcastSettings(protocol.SettingsEventPayload{Cause: "register", Service: reg.Name})
		}
	} else if declChanged {
		s.broadcastSettings(protocol.SettingsEventPayload{Cause: "register", Service: reg.Name})
	}
	return nil
}

func (s *Server) nativeHeartbeat(_ context.Context, call *spv2.Call) error {
	var hb protocol.HeartbeatPayload
	_ = call.Frame.DecodeBody(&hb)
	from := call.Frame.From.ID
	if hb.Status == "bye" {
		if roster, changed := s.hub.MarkOffline(from); changed {
			s.hub.Broadcast(roster)
			s.logger.Printf("原生下线: %s（告别）", from)
		}
		return nil
	}
	conn, _ := s.hub.Conn(from)
	if roster, resurrected := s.hub.NoteSeen(from, conn); resurrected {
		s.hub.Broadcast(roster)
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
	var p protocol.SetSettingPayload
	if err := call.Frame.DecodeBody(&p); err != nil {
		return nativeError(call, err)
	}
	ss, err := s.settings.Set(p.Service, p.Key, p.Value)
	if err != nil {
		return nativeError(call, err)
	}
	s.applyOrPush(p.Service, ss, p.Key, "set_setting", p.Value)
	return call.Reply(protocol.SettingsResult{Services: []protocol.ServiceSettings{ss}})
}

func (s *Server) nativeResetSetting(_ context.Context, call *spv2.Call) error {
	var p protocol.ResetSettingPayload
	if err := call.Frame.DecodeBody(&p); err != nil {
		return nativeError(call, err)
	}
	ss, err := s.settings.Reset(p.Service, p.Key)
	if err != nil {
		return nativeError(call, err)
	}
	s.applyOrPush(p.Service, ss, p.Key, "reset_setting", "")
	return call.Reply(protocol.SettingsResult{Services: []protocol.ServiceSettings{ss}})
}

func (s *Server) nativeReportSetting(_ context.Context, call *spv2.Call) error {
	var p protocol.ReportSettingPayload
	if err := call.Frame.DecodeBody(&p); err != nil {
		return nativeError(call, err)
	}
	ss, err := s.settings.Report(p.Service, p.Key, p.Value, p.Set, p.Seq)
	if err != nil {
		return nativeError(call, err)
	}
	s.broadcastSettings(protocol.SettingsEventPayload{
		Cause: "report_setting", Service: p.Service,
		Results: []protocol.SettingResult{{Key: p.Key, OK: true}},
	})
	return call.Reply(protocol.SettingsResult{Services: []protocol.ServiceSettings{ss}})
}
