package server

// mcp 名片的单一来源：import 是唯一声明点（Imports.NativeMethods），注册名册里的动作声明
// 就是这些已注册 method（名册以 methods 为准）。迁移前手写 / 动态拼的清单作为显式期望写在这里。

import (
	"context"
	"encoding/json"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/service/schemacheck"
	"github.com/NouSart/sump/spv2"
)

// rawSchema 把审查过的 JSON Schema 原文解成卡上的 map 形态（与 json.Unmarshal 同一口径）。
func rawSchema(t *testing.T, raw string) map[string]any {
	t.Helper()
	var schema map[string]any
	if err := json.Unmarshal([]byte(raw), &schema); err != nil {
		t.Fatalf("测试 Schema 非法: %v", err)
	}
	return schema
}

// withoutDescription 去掉顶层 description：它是本服务补的展示散文，不属于审查过的契约本身。
func withoutDescription(schema map[string]any) map[string]any {
	out := make(map[string]any, len(schema))
	for key, value := range schema {
		if key == "description" {
			continue
		}
		out[key] = value
	}
	return out
}

// TestImportMethodsCarryReviewedSchemas：import 直接生成带真 Schema 的 method——
// Input 用审查过的 input_schema，Output 用 output_schema（缺失退回 object）；
// 声明散文（import 描述 / 结果形状）进 Schema 顶层 description。
func TestImportMethodsCarryReviewedSchemas(t *testing.T) {
	described := lookupImport()
	described.Action = "described_lookup"
	described.Description = "查询远端目录（只读）"
	async := lookupImport()
	async.Action = "async_lookup"
	async.Description = "异步查询远端目录"
	async.Async = true
	bare := lookupImport()
	bare.Action = "bare_lookup"
	bare.OutputSchema = nil // 只返回文本的工具：输出退回通用对象

	i, err := NewImports([]RemoteConfig{{ID: "demo", URL: "http://127.0.0.1:1/mcp"}},
		[]ImportConfig{lookupImport(), described, async, bare}, time.Second, 16384, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(i.Close)

	byName := map[string]spv2.Method{}
	for _, m := range i.NativeMethods() {
		byName[m.Name] = m
	}

	for name, m := range byName {
		if !m.Tool || m.Batchable {
			t.Fatalf("import %q 应声明 tool=true、batchable=false: %+v", name, m)
		}
		if len(m.Input) == 0 || len(m.Output) == 0 {
			t.Fatalf("import %q 的 Input/Output 必须是非空真 Schema: %+v", name, m)
		}
	}

	plain := byName["remote_lookup"]
	plainInput := rawSchema(t, lookupInput)
	plainInput["description"] = importInputProse
	if plain.LongRunning || plain.Description == "" || !reflect.DeepEqual(plain.Input, plainInput) {
		t.Fatalf("同步 import 的 Input 应原样取审查过的 input_schema（只补 description 散文），且 Method.Description 非空: %+v", plain)
	}
	// 示例 import 的 method input 必须是**带 type 的对象 Schema**，不是迁移前声明里
	// 「描述 + JSON Schema: …」那段文本：模型拿到的工具参数要能直接用。
	if plain.Input["type"] != "object" {
		t.Fatalf("import method 的 input 应是 type:object 的 Schema，实际 %#v", plain.Input)
	}
	if desc, _ := plain.Input["description"].(string); strings.HasPrefix(desc, "JSON Schema:") || strings.Contains(desc, "JSON Schema:") {
		t.Fatalf("import 的 input description 不该再复述 JSON Schema 文本: %q", desc)
	}
	if !reflect.DeepEqual(withoutDescription(plain.Output), rawSchema(t, lookupOutput)) ||
		plain.Output["description"] != importOutputFinal {
		t.Fatalf("同步 import 的 Output 应取审查过的 output_schema 并带上结果形状散文: %+v", plain.Output)
	}

	describedMethod := byName["described_lookup"]
	wantInput := rawSchema(t, lookupInput)
	wantInput["description"] = "查询远端目录（只读）"
	if !reflect.DeepEqual(describedMethod.Input, wantInput) || describedMethod.Description != "查询远端目录（只读）" {
		t.Fatalf("import 描述应进 Input 顶层 description 与 method Description: %+v", describedMethod)
	}

	asyncMethod := byName["async_lookup"]
	if !asyncMethod.LongRunning || asyncMethod.Output["description"] != importOutputAsync {
		t.Fatalf("异步 import 应声明 long_running 并带受理回执散文: %+v", asyncMethod)
	}

	bareMethod := byName["bare_lookup"]
	if bareMethod.Output["type"] != "object" || bareMethod.Output["description"] != importOutputFinal {
		t.Fatalf("没有 output_schema 时应退回通用对象并保留结果散文: %+v", bareMethod.Output)
	}
	if _, ok := bareMethod.Output["properties"]; ok {
		t.Fatalf("通用对象不该编造 properties: %+v", bareMethod.Output)
	}
}

// legacyImportMethod 是迁移前动态清单里的一条动作声明（名字 + 三个标志 + 两句散文），
// 用来逐条核对注册名片 methods 上的同一份契约。
type legacyImportMethod struct {
	tool        bool
	longRunning bool
	batchable   bool
	input       string
	output      string
}

// TestMCPImportMethodsOnRegisteredCard：注册名片上的 methods 就是 import 声明生成的 method，
// 与迁移前动态清单的三个标志逐条相同；Input/Output 散文按新口径取自 Schema 顶层
// description（Input 不再复述 JSON Schema 文本）。
func TestMCPImportMethodsOnRegisteredCard(t *testing.T) {
	lookup := lookupImport()
	lookup.Action = "lookup"
	lookup.Description = "Look up a fixture value"
	async := lookupImport()
	async.Action = "async_lookup"
	async.Description = "Look up asynchronously"
	async.Async = true
	bare := lookupImport()
	bare.Action = "bare_lookup"
	bare.OutputSchema = nil

	policy, err := json.Marshal(exportPolicy{
		Exports: []string{},
		Remotes: []RemoteConfig{{ID: "demo", URL: "http://127.0.0.1:1/mcp"}},
		Imports: []ImportConfig{lookup, async, bare},
	})
	if err != nil {
		t.Fatal(err)
	}
	_, regs := startGatewayCaptured(t, Config{}, nil, string(policy))
	reg, ok := regs.last()
	if !ok {
		t.Fatal("mcp 没有向设置中心注册名片")
	}
	if len(reg.Methods) == 0 {
		t.Fatal("注册名片没有携带 methods")
	}

	byName := map[string]spv2.Method{}
	for _, m := range reg.Methods {
		if _, dup := byName[m.Name]; dup {
			t.Fatalf("methods 出现重复动作 %q: %v", m.Name, methodNames(reg.Methods))
		}
		byName[m.Name] = m
	}

	// 迁移前的动态清单（一个示例 import 配置）：标志逐条相同，散文取 Schema description。
	want := map[string]legacyImportMethod{
		"lookup":       {tool: true, input: "Look up a fixture value", output: importOutputFinal},
		"async_lookup": {tool: true, longRunning: true, input: "Look up asynchronously", output: importOutputAsync},
		"bare_lookup":  {tool: true, input: importInputProse, output: importOutputFinal},
	}
	for action, expected := range want {
		got, ok := byName[action]
		if !ok {
			t.Fatalf("名片 methods 丢了 import 动作 %q: %v", action, methodNames(reg.Methods))
		}
		if got.Tool != expected.tool || got.LongRunning != expected.longRunning || got.Batchable != expected.batchable {
			t.Fatalf("动作 %q 的标志与迁移前不同: got tool=%v long_running=%v batchable=%v, want tool=%v long_running=%v batchable=%v",
				action, got.Tool, got.LongRunning, got.Batchable, expected.tool, expected.longRunning, expected.batchable)
		}
		if protocol.SchemaDescription(got.Input) != expected.input || protocol.SchemaDescription(got.Output) != expected.output {
			t.Fatalf("动作 %q 的散文应取自 Schema 顶层 description: got input=%q output=%q, want input=%q output=%q",
				action, protocol.SchemaDescription(got.Input), protocol.SchemaDescription(got.Output), expected.input, expected.output)
		}
	}

	// 名片覆盖 import 之外的动作（骨架 / 入站 / owner 控制面）：它们不是工具，
	// 模型可见工具集恰好是三个 import。
	var tools, wantTools []string
	for _, m := range reg.Methods {
		if m.Tool {
			tools = append(tools, m.Name)
		}
		if _, isImport := want[m.Name]; isImport {
			continue
		}
		if m.Tool || m.LongRunning || m.Batchable {
			t.Fatalf("非 import 动作 %q 不应作为工具/长任务/批量动作暴露: %+v", m.Name, m)
		}
	}
	for action := range want {
		wantTools = append(wantTools, action)
	}
	sort.Strings(tools)
	sort.Strings(wantTools)
	if strings.Join(tools, ",") != strings.Join(wantTools, ",") {
		t.Fatalf("名片 tools 应恰好是三个 import:\n tools = %v\n want  = %v", tools, wantTools)
	}
}

// methodNames 取名片全部 method 的名字（报错时便于定位）。
func methodNames(methods []spv2.Method) []string {
	out := make([]string, 0, len(methods))
	for _, m := range methods {
		out = append(out, m.Name)
	}
	return out
}

// 固定 method 实际解码 / 回复的载荷结构体（cancel_import 直接从 body 取字段，这里给出等价形状）。
type reportAccepted struct {
	Accepted bool `msgpack:"accepted"`
}

type cancelImportInput struct {
	ItemID string `msgpack:"item_id"`
}

type cancelImportOutput struct {
	ItemID        string `msgpack:"item_id"`
	Status        string `msgpack:"status"`
	RemoteOutcome string `msgpack:"remote_outcome"`
}

// TestMCPFixedMethodSchemas：report_result / cancel_import 的 Schema 覆盖实现真正
// 解码与回复的字段（schemacheck 反射比对）。
func TestMCPFixedMethodSchemas(t *testing.T) {
	s := startGateway(t, Config{}, nil, `{}`)
	c := dialNativeMCP(t, s, "probe-schema")
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	card, err := c.Hello(ctx, spv2.ServiceRef("probe-schema"), spv2.ServiceRef("mcp"))
	if err != nil {
		t.Fatal(err)
	}

	report, ok := card.Method("report_result")
	if !ok {
		t.Fatalf("卡片里没有 report_result: %+v", card.Methods)
	}
	if err := schemacheck.Check(protocol.AsyncResultPayload{}, report.Input); err != nil {
		t.Fatalf("report_result.input 与实际载荷不符: %v", err)
	}
	if err := schemacheck.Check(reportAccepted{}, report.Output); err != nil {
		t.Fatalf("report_result.output 与实际回执不符: %v", err)
	}

	cancelImport, ok := card.Method("cancel_import")
	if !ok {
		t.Fatalf("卡片里没有 cancel_import: %+v", card.Methods)
	}
	if err := schemacheck.Check(cancelImportInput{}, cancelImport.Input); err != nil {
		t.Fatalf("cancel_import.input 与实际载荷不符: %v", err)
	}
	if err := schemacheck.Check(cancelImportOutput{}, cancelImport.Output); err != nil {
		t.Fatalf("cancel_import.output 与实际回执不符: %v", err)
	}
}

// TestAvailableReadsMethodFlags：导出可用性只认目标卡上的 method 标志；
// 卡上没有对应动作的 method 一律不可用——只认 methods，没有第二条声明面可回退。
func TestAvailableReadsMethodFlags(t *testing.T) {
	addr := "ws://127.0.0.1:1/spv2"
	binding := func(name, service, action string, async bool) Binding {
		return Binding{Name: name, Service: service, Action: action, Async: async}
	}

	// method 声明 tool=false → 不可用。
	notTool := startGateway(t, Config{}, []protocol.ServiceCard{{
		Name: "files", Addr: addr,
		Methods: []spv2.Method{{Name: "read", Tool: false}},
	}}, `{"exports":["files__read"]}`)
	if notTool.available(binding("files__read", "files", "read", false)) {
		t.Fatal("method 声明 tool=false 时应不可用")
	}

	// 卡上根本没有这个动作：导出不可用（不回退读旧声明面）。
	missing := startGateway(t, Config{}, []protocol.ServiceCard{{
		Name: "files", Addr: addr,
	}}, `{"exports":["files__read"]}`)
	if missing.available(binding("files__read", "files", "read", false)) {
		t.Fatal("卡上没有对应 method 时应不可用")
	}

	// method 声明 tool=true 但 long_running 与绑定的 async 不一致 → 不可用。
	asyncMismatch := startGateway(t, Config{}, []protocol.ServiceCard{{
		Name: "timer", Addr: addr,
		Methods: []spv2.Method{{Name: "sleep", Tool: true, LongRunning: true}},
	}}, `{"exports":["timer__sleep"]}`)
	if asyncMismatch.available(binding("timer__sleep", "timer", "sleep", false)) {
		t.Fatal("绑定异步属性与 method.long_running 不一致时应不可用")
	}
	if !asyncMismatch.available(binding("timer__sleep", "timer", "sleep", true)) {
		t.Fatal("绑定异步属性与 method.long_running 一致时应可用")
	}
}

// TestImportMethodDescriptionsStayShort：Input 不再塞「JSON Schema: …」长文本，
// 卡片里的 Schema 本身就是契约（防止回退到迁移前的拼接写法）。
func TestImportMethodDescriptionsStayShort(t *testing.T) {
	i, err := NewImports([]RemoteConfig{{ID: "demo", URL: "http://127.0.0.1:1/mcp"}},
		[]ImportConfig{lookupImport()}, time.Second, 16384, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(i.Close)
	encoded, err := json.Marshal(i.NativeMethods())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), "JSON Schema:") {
		t.Fatalf("method 的 Input 不应再拼接 JSON Schema 文本: %s", encoded)
	}
}
