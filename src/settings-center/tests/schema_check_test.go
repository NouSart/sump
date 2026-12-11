package tests

// 设置中心自己的 method：名片 Schema 必须覆盖 handler 实际解码 / 回复的 protocol 载荷结构体
// （schemacheck 反射比对）。
//
// 比对基准是**真实进程的 hello 卡**（与注册共用 selfMethods 那一份声明），不在测试里另抄 Schema。
// 嵌套对象（名册里的服务卡 / method / setting）也逐个比对：schemacheck 只查一层，
// 外层对了不代表里层没漂移。
//
// 设置中心名片只声明 methods：register 入参与名册服务卡都不再声明 provides。
// protocol.RegisterPayload / ServiceCard 上的 provides 字段正由下一步整体删除，
// 这里用 schemacheck.Options 显式豁免它——名片故意不再承诺该字段（不靠「没声明就不查」静默放过）。

import (
	"context"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/service/schemacheck"
	"github.com/NouSart/sump/spv2"
)

func TestSettingsCenterSchemasMatchPayloads(t *testing.T) {
	s := startMethodCenter(t)
	c := dialCenter(t, centerURL(s))

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	card, err := c.Hello(ctx, spv2.ServiceRef("schema-probe"), spv2.ServiceRef("settings-center"))
	if err != nil {
		t.Fatalf("hello 取卡失败: %v", err)
	}
	byName := map[string]spv2.Method{}
	for _, m := range card.Methods {
		byName[m.Name] = m
	}
	method := func(name string) spv2.Method {
		t.Helper()
		m, ok := byName[name]
		if !ok {
			t.Fatalf("hello 卡里没有 method %q: %+v", name, card.Methods)
		}
		return m
	}

	// 入 / 出都有载荷结构体的 method：两端都反射比对。
	// inOpts 是显式豁免：provides 字段已从名片承诺里撤掉（协议里该字段下一步整体删除）。
	payloads := []struct {
		name   string
		in     any
		out    any
		inOpts []schemacheck.Options
	}{
		{"register", protocol.RegisterPayload{}, protocol.RosterPayload{}, []schemacheck.Options{{ExemptFields: []string{"provides"}}}},
		{"heartbeat", protocol.HeartbeatPayload{}, nil, nil}, // event：handler 不回结构化结果
		{"roster", nil, protocol.RosterPayload{}, nil},       // handler 不读请求体，只回快照
		{"list_settings", protocol.SettingsListPayload{}, protocol.SettingsResult{}, nil},
		{"set_setting", protocol.SetSettingPayload{}, protocol.SettingsResult{}, nil},
		{"reset_setting", protocol.ResetSettingPayload{}, protocol.SettingsResult{}, nil},
		{"report_setting", protocol.ReportSettingPayload{}, protocol.SettingsResult{}, nil},
		{"report", protocol.ReportPayload{}, nil, nil}, // 回执是内联 map {status}
		{"ping", nil, nil, nil}, // handler 不读请求体；回执是内联 map {pong, who}
	}
	for _, tc := range payloads {
		m := method(tc.name)
		if tc.in != nil {
			if err := schemacheck.Check(tc.in, m.Input, tc.inOpts...); err != nil {
				t.Fatalf("%s.input 与 handler 解码的载荷不符: %v", tc.name, err)
			}
		}
		if tc.out != nil {
			if err := schemacheck.Check(tc.out, m.Output); err != nil {
				t.Fatalf("%s.output 与 handler 的回复不符: %v", tc.name, err)
			}
		}
	}

	// 回复是内联 map 的 method：Schema properties 必须正好是回复里出现的键。
	receipts := []struct {
		name string
		keys []string
	}{
		{"report", []string{"status"}},
		{"ping", []string{"pong", "who"}},
	}
	for _, tc := range receipts {
		got := schemaPropertyNames(t, method(tc.name).Output)
		want := append([]string(nil), tc.keys...)
		sort.Strings(want)
		if strings.Join(got, ",") != strings.Join(want, ",") {
			t.Fatalf("%s.output 的 properties = %v, 期望回复里真正出现的键 %v", tc.name, got, want)
		}
	}

	// 嵌套 Schema：名册里的服务卡、method、setting 都是实现真正编 / 解码的对象。
	// 服务卡上的 provides 已被名片撤掉（协议里该字段下一步整体删除），显式豁免。
	register := method("register")
	if err := schemacheck.Check(protocol.ServiceCard{}, schemaItems(t, schemaProp(t, register.Output, "services")),
		schemacheck.Options{ExemptFields: []string{"provides"}}); err != nil {
		t.Fatalf("register.output.services 的元素与 ServiceCard 不符: %v", err)
	}
	if err := schemacheck.Check(spv2.Method{}, schemaItems(t, schemaProp(t, register.Input, "methods"))); err != nil {
		t.Fatalf("register.input.methods 的元素与 spv2.Method 不符: %v", err)
	}
	if err := schemacheck.Check(protocol.Setting{}, schemaItems(t, schemaProp(t, register.Input, "settings"))); err != nil {
		t.Fatalf("register.input.settings 的元素与 Setting 不符: %v", err)
	}

	settingsOut := method("list_settings").Output
	if err := schemacheck.Check(protocol.SettingView{}, schemaItems(t, schemaProp(t, schemaItems(t, schemaProp(t, settingsOut, "services")), "settings"))); err != nil {
		t.Fatalf("list_settings.output.services[].settings 的元素与 SettingView 不符: %v", err)
	}
}

// schemaProp 取 Schema properties 里的一个子对象 Schema。
func schemaProp(t *testing.T, schema map[string]any, name string) map[string]any {
	t.Helper()
	props, ok := schema["properties"].(map[string]any)
	if !ok {
		t.Fatalf("Schema 没有 properties 对象: %+v", schema)
	}
	sub, ok := props[name].(map[string]any)
	if !ok {
		t.Fatalf("Schema properties 里没有对象 %q: %+v", name, props)
	}
	return sub
}

// schemaItems 取数组 Schema 的元素 Schema。
func schemaItems(t *testing.T, schema map[string]any) map[string]any {
	t.Helper()
	items, ok := schema["items"].(map[string]any)
	if !ok {
		t.Fatalf("Schema 没有 items 对象: %+v", schema)
	}
	return items
}

// schemaPropertyNames 取 Schema properties 的名字（排序后返回，便于逐字比较）。
func schemaPropertyNames(t *testing.T, schema map[string]any) []string {
	t.Helper()
	props, _ := schema["properties"].(map[string]any)
	names := make([]string, 0, len(props))
	for name := range props {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}
