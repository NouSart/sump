package server

// rosterTools 的参数来源：服务自己声明的 input JSON Schema（名册 methods[]），
// 不是写死的空对象。这里钉住四件事：
//   - Parameters 与 method.input 经 JSON 往返后深度相等（嵌套结构也不丢）；
//   - 说明文字齐全：method.Description + 服务 / 动作 / 输入散文 / 输出散文；
//   - 空 Schema 回退通用对象并**报出来**（missing 列表），顶层缺 type 补 object；
//   - 保留 / 调试 method 即便被误标 tool:true 也不暴露；没有 methods 的旧卡回退 provides。

import (
	"encoding/json"
	"io"
	"log"
	"reflect"
	"strings"
	"testing"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/spv2"
)

// toolTestServer 是包内单测用的最小 Server：没有服务骨架（指标 no-op），只留日志。
func toolTestServer() *Server {
	return &Server{cfg: Config{Name: "reasoner"}, logger: log.New(io.Discard, "", 0)}
}

// jsonRoundtrip 把值过一遍 JSON，用来比较「同一份 Schema」的语义相等（忽略 Go 类型差异）。
func jsonRoundtrip(t *testing.T, v any) any {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("JSON 编码失败: %v", err)
	}
	var out any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("JSON 解码失败: %v", err)
	}
	return out
}

// nestedSchemaCard 是带嵌套 Schema 的名册卡：一个有 Schema 的工具、一个空 Schema 的工具，
// 外加两个被误标成工具但必须被闸门挡住的 method（链机制保留 / 调试）。
func nestedSchemaCard() protocol.ServiceCard {
	return protocol.ServiceCard{
		Name:        "timer",
		Description: "计时服务",
		Methods: []spv2.Method{
			{
				Name:        "sleep",
				Tool:        true,
				Description: "睡一会再补报",
				Input: map[string]any{
					"type":        "object",
					"description": "{ms, note?, window?, tags?}",
					"properties": map[string]any{
						"ms":   map[string]any{"type": "integer", "minimum": 1},
						"note": map[string]any{"type": "string"},
						"window": map[string]any{
							"type": "object",
							"properties": map[string]any{
								"x": map[string]any{"type": "integer"},
								"y": map[string]any{"type": "integer"},
							},
							"required": []any{"x", "y"},
						},
						"tags": map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
					},
					"required": []any{"ms"},
				},
				Output: map[string]any{"type": "object", "description": "受理回执 {item_id}"},
			},
			{Name: "bare", Tool: true, Description: "没有 Schema 的工具"},
			{Name: "context", Tool: true, Input: map[string]any{"type": "object"}}, // 链机制保留 method
			{Name: "echo", Tool: true, Input: map[string]any{"type": "object"}},    // 调试 method
			{Name: "hidden", Tool: false, Input: map[string]any{"type": "object"}}, // 未声明工具
		},
	}
}

func TestRosterToolsUseDeclaredMethodSchema(t *testing.T) {
	card := nestedSchemaCard()
	tools, missing := toolTestServer().toolsForCard(card)

	// 只有 sleep 与 bare 是工具：context / echo 被硬闸挡住，hidden 没声明 tool。
	names := make([]string, 0, len(tools))
	for _, tl := range tools {
		names = append(names, tl.Function.Name)
	}
	wantNames := []string{"timer__sleep", "timer__bare"}
	if !reflect.DeepEqual(names, wantNames) {
		t.Fatalf("工具名 = %v, 期望 %v（保留 / 调试 method 即便误标 tool:true 也不暴露）", names, wantNames)
	}

	// Parameters 就是 method.input：JSON 往返后深度相等（逐字段、含嵌套）。
	sleep := tools[0]
	if got, want := jsonRoundtrip(t, sleep.Function.Parameters), jsonRoundtrip(t, card.Methods[0].Input); !reflect.DeepEqual(got, want) {
		t.Fatalf("sleep.Parameters 与 method.input 不一致:\n got = %#v\nwant = %#v", got, want)
	}
	// 顶层 type 原样保留，不重复改写。
	if sleep.Function.Parameters["type"] != "object" {
		t.Fatalf("sleep.Parameters.type = %v, 期望 object", sleep.Function.Parameters["type"])
	}

	// 说明文字齐全：method.Description + 服务 / 动作 / 输入散文 / 输出散文。
	desc := sleep.Function.Description
	for _, want := range []string{"睡一会再补报", "timer", "计时服务", "sleep", "{ms, note?, window?, tags?}", "受理回执 {item_id}"} {
		if !strings.Contains(desc, want) {
			t.Fatalf("工具说明缺 %q:\n%s", want, desc)
		}
	}

	// 空 Schema：回退通用对象，并如实报出来（调用方据此记日志 / 计数）。
	if got := tools[1].Function.Parameters; len(got) != 1 || got["type"] != "object" {
		t.Fatalf("bare 的参数应回退为 {\"type\":\"object\"}，实际 %#v", got)
	}
	if !reflect.DeepEqual(missing, []string{"timer__bare"}) {
		t.Fatalf("缺 Schema 的工具应报出来，实际 %v", missing)
	}
}

func TestRosterToolsParametersAreDeepCopied(t *testing.T) {
	card := nestedSchemaCard()
	tools, _ := toolTestServer().toolsForCard(card)
	params := tools[0].Function.Parameters

	// 改写名册里的原 Schema（含嵌套 map / 切片）后，工具定义必须原样不变。
	props := card.Methods[0].Input["properties"].(map[string]any)
	props["ms"].(map[string]any)["type"] = "string"
	props["window"].(map[string]any)["properties"].(map[string]any)["x"].(map[string]any)["type"] = "string"
	card.Methods[0].Input["required"].([]any)[0] = "note"
	delete(props, "note")

	gotProps := params["properties"].(map[string]any)
	if typ := gotProps["ms"].(map[string]any)["type"]; typ != "integer" {
		t.Fatalf("工具参数与名册共享了底层 map：ms.type 被改成 %v", typ)
	}
	if typ := gotProps["window"].(map[string]any)["properties"].(map[string]any)["x"].(map[string]any)["type"]; typ != "integer" {
		t.Fatalf("嵌套 Schema 与名册共享了底层 map：window.x.type 被改成 %v", typ)
	}
	if _, ok := gotProps["note"]; !ok {
		t.Fatal("工具参数与名册共享了底层 map：note 被从工具定义里删掉了")
	}
	if req := params["required"].([]any); len(req) != 1 || req[0] != "ms" {
		t.Fatalf("工具参数的 required 被名册改动污染: %v", req)
	}
}

func TestRosterToolsAddsObjectTypeWhenMissing(t *testing.T) {
	card := protocol.ServiceCard{
		Name: "svc",
		Methods: []spv2.Method{{
			Name: "run", Tool: true,
			Input: map[string]any{
				"properties": map[string]any{"command": map[string]any{"type": "string"}},
			},
		}},
	}
	tools, missing := toolTestServer().toolsForCard(card)
	if len(tools) != 1 || len(missing) != 0 {
		t.Fatalf("应生成一个工具且不算缺 Schema，实际 tools=%d missing=%v", len(tools), missing)
	}
	params := tools[0].Function.Parameters
	if params["type"] != "object" {
		t.Fatalf("顶层缺 type 时应补 object，实际 %#v", params)
	}
	if _, ok := params["properties"].(map[string]any)["command"]; !ok {
		t.Fatalf("补 type 不应丢掉原有 properties: %#v", params)
	}
}

func TestRosterToolsFallBackToProvidesForLegacyCard(t *testing.T) {
	card := protocol.ServiceCard{
		Name:        "stub-center",
		Description: "设置中心替身",
		Provides: []protocol.Provide{
			{Action: "ping", Tool: true, Input: "{pong}", Output: "pong"},
			{Action: "hidden_no_tool", Output: "未声明 tool"},
		},
	}
	tools, missing := toolTestServer().toolsForCard(card)
	if len(missing) != 0 {
		t.Fatalf("旧卡没有 methods，不该报缺 Schema: %v", missing)
	}
	if len(tools) != 1 || tools[0].Function.Name != "stub-center__ping" {
		t.Fatalf("旧卡应回退 provides 生成 ping 工具: %+v", tools)
	}
	if got := tools[0].Function.Parameters; len(got) != 1 || got["type"] != "object" {
		t.Fatalf("旧卡的参数仍应是通用对象（迁移前行为不变），实际 %#v", got)
	}
	want := "服务 stub-center（设置中心替身）的动作 ping：输入 {pong}；输出 pong"
	if tools[0].Function.Description != want {
		t.Fatalf("旧卡说明文字应与迁移前一致:\n got = %q\nwant = %q", tools[0].Function.Description, want)
	}
}

func TestProvideOfCardPrefersMethodsOverProvides(t *testing.T) {
	card := protocol.ServiceCard{
		Name:    "timer",
		Methods: []spv2.Method{{Name: "sleep", Tool: true, LongRunning: true, Input: map[string]any{"type": "object", "description": "{ms}"}}},
		// 过渡期字段与 methods 不一致时，methods 说了算（不读 provides）。
		Provides: []protocol.Provide{{Action: "sleep", Tool: false, Input: "旧散文"}},
	}
	p, ok := provideOfCard(card, "sleep")
	if !ok || !p.Tool || !p.LongRunning {
		t.Fatalf("provideOfCard 应读 methods 上的标志: %+v ok=%v", p, ok)
	}
	if p.Input != "{ms}" {
		t.Fatalf("provideOfCard 的散文应取 Schema 顶层 description，实际 %q", p.Input)
	}
	if _, ok := provideOfCard(card, "context"); ok {
		t.Fatal("methods 里没有的 action 不该从 provides 里补出来")
	}

	legacy := protocol.ServiceCard{Name: "old", Provides: []protocol.Provide{{Action: "ping", Tool: true, Input: "{x}"}}}
	if p, ok := provideOfCard(legacy, "ping"); !ok || !p.Tool || p.Input != "{x}" {
		t.Fatalf("没有 methods 的旧卡应回退 provides: %+v ok=%v", p, ok)
	}
}

func TestToolExposedKeepsReservedAndDebugGates(t *testing.T) {
	for _, action := range []string{"context", "deliver", "store", "report_result", "configure", "hello", "health", "metrics", "echo", "debug_call", "debug_jump"} {
		if toolExposed(action, true) {
			t.Fatalf("保留 / 调试 method %q 即便声明 tool:true 也不该暴露", action)
		}
	}
	// message / save / fetch 不按裸名封杀（spec §7.9 与 files/images 的既有能力）。
	for _, action := range []string{"message", "save", "fetch", "ping", "sleep"} {
		if !toolExposed(action, true) {
			t.Fatalf("%q 不应被保留名单误杀", action)
		}
	}
	if toolExposed("ping", false) {
		t.Fatal("没声明 tool:true 的动作不该暴露")
	}
}

func TestCardDeclaresProgressPrefersMethods(t *testing.T) {
	withProgress := protocol.ServiceCard{Name: "portal", Methods: []spv2.Method{{Name: "progress"}}}
	if !cardDeclaresProgress(withProgress) {
		t.Fatal("methods 里声明 progress 时应为真")
	}
	methodsWithout := protocol.ServiceCard{
		Name:     "portal",
		Methods:  []spv2.Method{{Name: "deliver"}},
		Provides: []protocol.Provide{{Action: "progress"}},
	}
	if cardDeclaresProgress(methodsWithout) {
		t.Fatal("有 methods 时只读 methods：provides 里的 progress 不该生效")
	}
	legacy := protocol.ServiceCard{Name: "portal", Provides: []protocol.Provide{{Action: "progress"}}}
	if !cardDeclaresProgress(legacy) {
		t.Fatal("没有 methods 的旧卡应回退 provides 判断 progress")
	}
}
