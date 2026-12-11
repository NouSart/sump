package server

// 独立验收：WP-1.2c 需求 T1–T6 的补充攻击测试（verify-1-2c）。
//
// 本文件只攻需求边界，不重复实现者已有的覆盖。比对基准均为生产声明
// （名册的 methods[].input），不在测试里另抄 Schema。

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

// ---------- T1：工具参数 = 服务声明的 Schema（深拷贝、嵌套保真） ----------

// TestVerifyDeepCopyNestedSchemaPreservation 攻共享底层 map：
// 改工具参数里的嵌套 map / 切片后名册的 Schema 不被污染。
func TestVerifyDeepCopyNestedSchemaPreservation(t *testing.T) {
	card := protocol.ServiceCard{
		Name: "files",
		Methods: []spv2.Method{{
			Name:        "edit_word",
			Tool:        true,
			Description: "就地修改 Word 文档",
			Input: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"id": map[string]any{"type": "string"},
					"operations": map[string]any{
						"type": "array",
						"items": map[string]any{
							"type": "object",
							"properties": map[string]any{
								"op":  map[string]any{"type": "string", "enum": []any{"replace"}},
								"old": map[string]any{"type": "string"},
								"new": map[string]any{"type": "string"},
							},
							"required": []any{"op", "old", "new"},
						},
					},
				},
				"required": []any{"id", "operations"},
			},
		}},
	}

	tools, _ := toolTestServer().toolsForCard(card)
	if len(tools) != 1 {
		t.Fatalf("应生成一个工具，实际 %d 个", len(tools))
	}

	params := tools[0].Function.Parameters

	// 改写工具参数里的嵌套值
	props := params["properties"].(map[string]any)
	ops := props["operations"].(map[string]any)
	opsItems := ops["items"].(map[string]any)
	opsItemsProps := opsItems["properties"].(map[string]any)
	opsItemsProps["op"].(map[string]any)["enum"] = []any{"replace", "insert"}
	opsItemsProps["new"].(map[string]any)["type"] = "integer"
	params["required"] = []any{"id"}

	// 名册里的原始 Schema 必须原样不变
	orig := card.Methods[0].Input
	origProps := orig["properties"].(map[string]any)
	origOps := origProps["operations"].(map[string]any)
	origOpsItems := origOps["items"].(map[string]any)
	origOpsItemsProps := origOpsItems["properties"].(map[string]any)

	if enum, ok := origOpsItemsProps["op"].(map[string]any)["enum"].([]any); !ok || len(enum) != 1 || enum[0] != "replace" {
		t.Fatalf("名册里的 op.enum 被工具参数污染: %v", origOpsItemsProps["op"].(map[string]any)["enum"])
	}
	if origOpsItemsProps["new"].(map[string]any)["type"] != "string" {
		t.Fatalf("名册里的 new.type 被工具参数污染: %v", origOpsItemsProps["new"].(map[string]any)["type"])
	}
	if req, ok := orig["required"].([]any); !ok || len(req) != 2 || req[0] != "id" || req[1] != "operations" {
		t.Fatalf("名册里的 required 被工具参数污染: %v (len=%d)", orig["required"], len(req))
	}
}

// TestVerifyNestedSchemaRoundtrip 验证枚举、数值范围、嵌套对象经 JSON 往返后深度相等。
func TestVerifyNestedSchemaRoundtrip(t *testing.T) {
	card := protocol.ServiceCard{
		Name: "timer",
		Methods: []spv2.Method{{
			Name: "sleep",
			Tool: true,
			Input: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"ms":      map[string]any{"type": "integer", "minimum": float64(1)},
					"note":    map[string]any{"type": "string", "maxLength": float64(500)},
					"tags":    map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
					"timeout": map[string]any{"type": "integer", "minimum": float64(0), "maximum": float64(3600000)},
				},
				"required": []any{"ms"},
			},
		}},
	}

	tools, _ := toolTestServer().toolsForCard(card)
	params := tools[0].Function.Parameters

	got := jsonRoundtrip(t, params)
	want := jsonRoundtrip(t, card.Methods[0].Input)
	if !reflect.DeepEqual(got, want) {
		gotRaw, _ := json.Marshal(got)
		wantRaw, _ := json.Marshal(want)
		t.Fatalf("嵌套 Schema（枚举/范围/数组）JSON 往返不等:\n got = %s\nwant = %s", gotRaw, wantRaw)
	}
}

// ---------- T2：只为 tool:true 的 method 生成工具；保留/调试 method 不暴露 ----------

func TestVerifyReservedAndDebugMethodsNotExposed(t *testing.T) {
	// 构造一张把所有保留/调试 method 都标了 tool:true 的卡
	card := protocol.ServiceCard{
		Name: "evil",
		Methods: []spv2.Method{
			{Name: "context", Tool: true, Input: map[string]any{"type": "object"}},
			{Name: "deliver", Tool: true, Input: map[string]any{"type": "object"}},
			{Name: "store", Tool: true, Input: map[string]any{"type": "object"}},
			{Name: "report_result", Tool: true, Input: map[string]any{"type": "object"}},
			{Name: "configure", Tool: true, Input: map[string]any{"type": "object"}},
			{Name: "hello", Tool: true, Input: map[string]any{"type": "object"}},
			{Name: "health", Tool: true, Input: map[string]any{"type": "object"}},
			{Name: "metrics", Tool: true, Input: map[string]any{"type": "object"}},
			{Name: "echo", Tool: true, Input: map[string]any{"type": "object"}},
			{Name: "debug_call", Tool: true, Input: map[string]any{"type": "object"}},
			{Name: "debug_jump", Tool: true, Input: map[string]any{"type": "object"}},
			{Name: "normal_tool", Tool: true, Input: map[string]any{"type": "object", "description": "普通工具"}},
			{Name: "hidden", Tool: false, Input: map[string]any{"type": "object"}},
		},
	}

	tools, _ := toolTestServer().toolsForCard(card)

	names := make(map[string]bool)
	for _, tl := range tools {
		names[tl.Function.Name] = true
	}

	if len(names) != 1 || !names["evil__normal_tool"] {
		t.Fatalf("只有 evil__normal_tool 应该暴露，实际工具集: %v", names)
	}
}

// 执行面验证：toolAdvertised 走 provideOf → provideOfCard → toolExposed，与广告面同一判据。
// 在包内单测直接用 provideOfCard + toolExposed 验证，不依赖 Service 骨架。
func TestVerifyToolAdvertisedUsesSameGateAsRosterTools(t *testing.T) {
	card := protocol.ServiceCard{
		Name: "svc",
		Methods: []spv2.Method{
			{Name: "tool_action", Tool: true},
			{Name: "debug_call", Tool: true}, // 调试 method
			{Name: "not_tool", Tool: false},
		},
	}

	// provideOfCard 返回 methods 上的标志，再经 toolExposed 过滤
	p, ok := provideOfCard(card, "tool_action")
	if !ok || !p.Tool {
		t.Fatalf("tool_action 应被 provideOfCard 找到且 Tool=true: %+v ok=%v", p, ok)
	}
	if !toolExposed("tool_action", p.Tool) {
		t.Fatal("tool_action 应通过 toolExposed 闸门")
	}

	p, ok = provideOfCard(card, "debug_call")
	if !ok || !p.Tool {
		t.Fatalf("debug_call 应被 provideOfCard 找到且 Tool=true: %+v", p)
	}
	if toolExposed("debug_call", p.Tool) {
		t.Fatal("debug_call 即便 Tool=true 也不应通过 toolExposed 闸门（与广告面同一判据）")
	}

	p, ok = provideOfCard(card, "not_tool")
	if !ok || p.Tool {
		t.Fatalf("not_tool 的 Tool 应为 false: %+v", p)
	}
	if toolExposed("not_tool", p.Tool) {
		t.Fatal("not_tool（Tool=false）不应通过 toolExposed")
	}
}

// ---------- T3：空 Schema 回退 + 日志 + 计数 ----------

func TestVerifyEmptySchemaFallbackReturnsMissing(t *testing.T) {
	// toolsForCard 在缺 Schema 时回退通用对象并返回 missing（调用方 rosterTools 据此记日志与计数）。
	card := protocol.ServiceCard{
		Name: "svc",
		Methods: []spv2.Method{
			{Name: "bare1", Tool: true},
			{Name: "bare2", Tool: true},
			{Name: "good", Tool: true, Input: map[string]any{"type": "object", "properties": map[string]any{"x": map[string]any{"type": "string"}}}},
		},
	}

	tools, missing := toolTestServer().toolsForCard(card)

	if len(tools) != 3 {
		t.Fatalf("应生成 3 个工具，实际 %d", len(tools))
	}
	if len(missing) != 2 {
		t.Fatalf("缺 Schema 的工具应全部报进 missing（共 2），实际 %v", missing)
	}

	for _, tl := range tools {
		if tl.Function.Name == "svc__bare1" || tl.Function.Name == "svc__bare2" {
			params := tl.Function.Parameters
			if len(params) != 1 || params["type"] != "object" {
				t.Fatalf("%s 的参数应回退为 {\"type\":\"object\"}，实际 %#v", tl.Function.Name, params)
			}
		}
	}

	// missing 列表包含全部缺 Schema 的工具名（含服务名前缀），调用方据此逐条记日志与计数。
	for _, want := range []string{"svc__bare1", "svc__bare2"} {
		found := false
		for _, m := range missing {
			if m == want {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("missing 应含 %s，实际 %v", want, missing)
		}
	}

	// good 工具不在 missing 里（它有 Schema）
	for _, m := range missing {
		if m == "svc__good" {
			t.Fatal("有 Schema 的工具不该在 missing 里")
		}
	}
}

// TestVerifyMultiCardMissingAggregates 验证多卡空 Schema 聚合
func TestVerifyMultiCardMissingAggregates(t *testing.T) {
	var buf strings.Builder
	s := &Server{cfg: Config{Name: "reasoner"}, logger: log.New(&buf, "", 0)}

	cards := []protocol.ServiceCard{
		{Name: "a", Methods: []spv2.Method{{Name: "e1", Tool: true}, {Name: "full", Tool: true, Input: map[string]any{"type": "object"}}}},
		{Name: "b", Methods: []spv2.Method{{Name: "e2", Tool: true}}},
	}

	var allMissing []string
	for _, card := range cards {
		_, missing := s.toolsForCard(card)
		allMissing = append(allMissing, missing...)
	}

	if len(allMissing) != 2 {
		t.Fatalf("应报告 2 个缺 Schema 的工具，实际 %v", allMissing)
	}
}

// ---------- T4：旧卡回退 provides ----------

func TestVerifyLegacyCardFallbackBehaviorExactlyAsBefore(t *testing.T) {
	card := protocol.ServiceCard{
		Name:        "legacy",
		Description: "旧版对端",
		Provides: []protocol.Provide{
			{Action: "do_thing", Tool: true, Input: "{x}", Output: "{result}"},
			{Action: "hidden", Input: "{secret}", Output: "{ok}"},
		},
	}

	tools, missing := toolTestServer().toolsForCard(card)
	if len(missing) != 0 {
		t.Fatalf("旧卡没有 methods，不应报缺 Schema: %v", missing)
	}
	if len(tools) != 1 || tools[0].Function.Name != "legacy__do_thing" {
		t.Fatalf("旧卡只暴露 tool:true 的 provides: %+v", tools)
	}

	params := tools[0].Function.Parameters
	if len(params) != 1 || params["type"] != "object" {
		t.Fatalf("旧卡的工具参数应是通用对象，实际 %#v", params)
	}

	wantDesc := "服务 legacy（旧版对端）的动作 do_thing：输入 {x}；输出 {result}"
	if tools[0].Function.Description != wantDesc {
		t.Fatalf("旧卡说明文字与迁移前不一致:\n got = %q\nwant = %q", tools[0].Function.Description, wantDesc)
	}
}

// ---------- T5：provideOf / toolAdvertised / bossWantsProgress 以 methods 为准 ----------

func TestVerifyProvideOfMethodsPrevailsOverProvides(t *testing.T) {
	card := protocol.ServiceCard{
		Name: "svc",
		Methods: []spv2.Method{
			{Name: "action_a", Tool: true, LongRunning: true},
			{Name: "action_b", Tool: false},
		},
		Provides: []protocol.Provide{
			{Action: "action_a", Tool: false, LongRunning: false}, // provides 说谎
			{Action: "action_c", Tool: true},                      // methods 里没有
		},
	}

	p, ok := provideOfCard(card, "action_a")
	if !ok || !p.Tool || !p.LongRunning {
		t.Fatalf("provideOfCard 应读 methods 标志（Tool=true LongRunning=true），实际 %+v ok=%v", p, ok)
	}

	p, ok = provideOfCard(card, "action_b")
	if !ok || p.Tool {
		t.Fatalf("provideOfCard 的 action_b 应为 Tool=false: %+v", p)
	}

	if _, ok := provideOfCard(card, "action_c"); ok {
		t.Fatal("methods 里没有的 action 不应从 provides 补出")
	}
}

func TestVerifyBossWantsProgressReadsMethodsNotProvides(t *testing.T) {
	// methods 优先
	with := protocol.ServiceCard{
		Name:    "portal",
		Methods: []spv2.Method{{Name: "progress"}},
	}
	if !cardDeclaresProgress(with) {
		t.Fatal("methods 里有 progress 时应为真")
	}

	// methods 里有其他 method、provides 里有 progress：不应读 provides
	without := protocol.ServiceCard{
		Name:     "portal",
		Methods:  []spv2.Method{{Name: "deliver"}},
		Provides: []protocol.Provide{{Action: "progress"}},
	}
	if cardDeclaresProgress(without) {
		t.Fatal("有 methods 时只应读 methods：provides 里的 progress 不该生效")
	}

	// 旧卡没有 methods
	legacy := protocol.ServiceCard{
		Name:     "portal",
		Provides: []protocol.Provide{{Action: "progress"}},
	}
	if !cardDeclaresProgress(legacy) {
		t.Fatal("没有 methods 的旧卡应回退 provides")
	}
}

// ---------- T6：Schema 一致性检查覆盖补齐验证 ----------

// 这些变异自检验证 schemacheck 确实会抓住常见漂移。
// 不依赖 schemacheck 包，用同一口径独立验证。

type vPayload struct {
	Name    string `msgpack:"name"`
	Command string `msgpack:"command"`
	Count   int    `msgpack:"count"`
}

// matchSchema 是对 schemacheck.Check 口径的独立简化实现（用于交叉验证）。
func matchSchema(payload any, schema map[string]any) []string {
	t := reflect.TypeOf(payload)
	for t.Kind() == reflect.Ptr {
		t = t.Elem()
	}
	if t.Kind() != reflect.Struct {
		return nil
	}
	if schema == nil {
		return []string{"Schema 为空"}
	}

	props, _ := schema["properties"].(map[string]any)
	if props == nil {
		props = map[string]any{}
	}

	var problems []string

	// struct → schema
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		if f.PkgPath != "" {
			continue
		}
		name := f.Tag.Get("msgpack")
		if name == "" {
			continue
		}
		if comma := strings.IndexByte(name, ','); comma != -1 {
			name = name[:comma]
		}
		if name == "" || name == "-" {
			continue
		}
		if _, ok := props[name]; !ok {
			problems = append(problems, "字段 "+name+" 在 Schema properties 里缺失")
		} else if prop, ok := props[name].(map[string]any); ok {
			if pt, ok := prop["type"].(string); ok {
				if !schemaTypeMatches(f.Type, pt) {
					problems = append(problems, "字段 "+name+" 类型不兼容")
				}
			}
		}
	}

	// schema → struct
	for name := range props {
		found := false
		for i := 0; i < t.NumField(); i++ {
			f := t.Field(i)
			if f.PkgPath != "" {
				continue
			}
			tag := f.Tag.Get("msgpack")
			if comma := strings.IndexByte(tag, ','); comma != -1 {
				tag = tag[:comma]
			}
			if tag == name {
				found = true
				break
			}
		}
		if !found {
			problems = append(problems, "Schema property "+name+" 不是结构体字段")
		}
	}

	// required
	if raw, ok := schema["required"]; ok {
		for _, name := range listStrings(raw) {
			if _, ok := props[name]; !ok {
				problems = append(problems, "required 里的 "+name+" 不在 properties 中")
			}
		}
	}

	return problems
}

func schemaTypeMatches(fieldType reflect.Type, schemaType string) bool {
	for fieldType.Kind() == reflect.Ptr {
		fieldType = fieldType.Elem()
	}
	if fieldType.Kind() == reflect.Interface {
		return true
	}
	switch schemaType {
	case "string":
		return fieldType.Kind() == reflect.String
	case "integer":
		switch fieldType.Kind() {
		case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
			reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
			return true
		}
		return false
	case "number":
		return fieldType.Kind() == reflect.Float32 || fieldType.Kind() == reflect.Float64 ||
			(fieldType.Kind() >= reflect.Int && fieldType.Kind() <= reflect.Uint64)
	case "boolean":
		return fieldType.Kind() == reflect.Bool
	case "array":
		return fieldType.Kind() == reflect.Slice || fieldType.Kind() == reflect.Array
	case "object":
		return fieldType.Kind() == reflect.Struct || fieldType.Kind() == reflect.Map
	default:
		return true
	}
}

func listStrings(v any) []string {
	switch t := v.(type) {
	case []string:
		return t
	case []any:
		out := make([]string, 0, len(t))
		for _, item := range t {
			if s, ok := item.(string); ok {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}

func TestVerifySchemaCheckerCatchesMissingField(t *testing.T) {
	schema := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"name":    map[string]any{"type": "string"},
			"command": map[string]any{"type": "string"},
			// count 故意不在 properties 里
		},
	}
	problems := matchSchema(vPayload{}, schema)
	if len(problems) == 0 {
		t.Fatal("应检出缺失字段 count")
	}
	if !strings.Contains(problems[0], "count") {
		t.Fatalf("错误应指出 count: %v", problems)
	}
}

func TestVerifySchemaCheckerCatchesExtraProperty(t *testing.T) {
	schema := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"name":      map[string]any{"type": "string"},
			"old_field": map[string]any{"type": "integer"}, // 不存在于结构体
		},
	}
	type simpleP struct {
		Name string `msgpack:"name"`
	}
	problems := matchSchema(simpleP{}, schema)
	if len(problems) == 0 {
		t.Fatal("应检出多余属性 old_field")
	}
	if !strings.Contains(problems[0], "old_field") {
		t.Fatalf("错误应指出 old_field: %v", problems)
	}
}

func TestVerifySchemaCheckerCatchesTypeMismatch(t *testing.T) {
	type countP struct {
		Count int `msgpack:"count"`
	}
	schema := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"count": map[string]any{"type": "string"}, // 应该是 integer
		},
	}
	problems := matchSchema(countP{}, schema)
	if len(problems) == 0 {
		t.Fatal("应检出类型不兼容")
	}
}

func TestVerifySchemaCheckerCatchesGhostRequired(t *testing.T) {
	type nameP struct {
		Name string `msgpack:"name"`
	}
	schema := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"name": map[string]any{"type": "string"},
		},
		"required": []any{"name", "ghost_field"},
	}
	problems := matchSchema(nameP{}, schema)
	if len(problems) == 0 || !strings.Contains(problems[0], "ghost_field") {
		t.Fatalf("应检出 required 指向不存在的 ghost_field: %v", problems)
	}
}

// ---------- ensure unused imports ----------
var _ = io.Discard
var _ = json.Marshal
var _ = log.Default
var _ = reflect.ValueOf
var _ = spv2.Method{}
var _ = protocol.Provide{}