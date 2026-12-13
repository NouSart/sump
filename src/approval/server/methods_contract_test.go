package server

// 名册契约（WP-1.2d）：动作的唯一声明是注册名片里的 Methods。
//
// 迁移前手写的四条（HEAD d80fe83 的 server.go）原样抄在 legacyApprovalMethods 里作为显式期望：
// 名字 / Tool / LongRunning / Batchable 必须逐条相同，Input/Output 散文取自 Schema 顶层
// description。名片还会带骨架控制面与 owner 控制面 method（Tool=false）——approval 本来
// 就没有工具，模型可见工具集不因迁移改变。

import (
	"context"
	"io"
	"log"
	"path/filepath"
	"testing"
	"time"

	"github.com/NouSart/sump/approval/engine"
	"github.com/NouSart/sump/approval/policy"
	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/service/schemacheck"
	"github.com/NouSart/sump/spv2"
)

// legacyMethodSpec 是迁移前名片项的等价期望：名字、三项标志与 Input/Output 散文。
// 散文的家现在是 method 的 Schema（顶层 description），比对时就从那里取。
type legacyMethodSpec struct {
	Name        string
	Tool        bool
	LongRunning bool
	Batchable   bool
	Input       string
	Output      string
}

// legacyApprovalMethods 是迁移前手写的四条（一字未改）；四条都不是工具、不是长任务、不可批量。
var legacyApprovalMethods = []legacyMethodSpec{
	{
		Name:   protocol.ApprovalAction,
		Input:  "{schema_version,item_id,plan}",
		Output: "{decision,reason_code,llm_feedback,plan_digest,policy_version}",
	},
	{
		Name:   protocol.ApprovalDecideAction,
		Input:  "{item_id,decision(allow|deny),note?}",
		Output: "{status,item_id,decision}（仅门户可调）",
	},
	{
		Name:   protocol.ApprovalListAction,
		Input:  "{}",
		Output: "{items:[{item_id,command,work_dir,reason_code,summary,expires_ms}]}（仅门户可调）",
	},
	{
		Name:   "capabilities",
		Input:  "{}",
		Output: "{dialects,other_dialects,review_*}（能自动分析的方言、其它方言的处理方式、第二层状态）",
	},
}

// startApprovalForCard 起一个真实 approval 服务（最小中心替身 + 假解析器），返回注册到中心的名片。
func startApprovalForCard(t *testing.T) protocol.ServiceCard {
	t.Helper()
	center := startNativeTestCenter(t)
	exe := filepath.Join(t.TempDir(), "pwsh.exe")
	e, err := engine.New(echoParser{path: exe}, policy.DefaultJSON)
	if err != nil {
		t.Fatal(err)
	}
	s, err := New(Config{
		Name: "approval", Listen: "127.0.0.1:0", Center: center.URL(),
		Engine: e, PolicyJSON: policy.DefaultJSON, Logger: log.New(io.Discard, "", 0),
		// 显式 strict（默认也是它）；密钥只放内存，测试不往仓库目录写文件。
		AuthMode: "strict", KeyFile: "-",
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	if err := s.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Shutdown)

	center.mu.Lock()
	card, ok := center.cards["approval"]
	center.mu.Unlock()
	if !ok {
		t.Fatal("设置中心替身没收到 approval 的注册名片")
	}
	return card
}

func TestApprovalMethodsMatchLegacyContract(t *testing.T) {
	card := startApprovalForCard(t)
	if len(card.Methods) == 0 {
		t.Fatal("注册名片没有携带 methods")
	}

	// 名字是名册的键：重复即两名一体，直接判红。
	byName := map[string]spv2.Method{}
	for _, m := range card.Methods {
		if _, dup := byName[m.Name]; dup {
			t.Fatalf("名片 methods 出现重复名字 %q: %+v", m.Name, card.Methods)
		}
		byName[m.Name] = m
	}

	// 1. 迁移前的四条逐项相同（名字 + 三项标志 + Input/Output 散文）。
	for _, want := range legacyApprovalMethods {
		got, ok := byName[want.Name]
		if !ok {
			t.Fatalf("名片 methods 丢了迁移前声明的动作 %q: %+v", want.Name, card.Methods)
		}
		if got.Tool != want.Tool || got.LongRunning != want.LongRunning || got.Batchable != want.Batchable {
			t.Fatalf("动作 %q 的标志与迁移前不同: got tool=%v long_running=%v batchable=%v, want tool=%v long_running=%v batchable=%v",
				want.Name, got.Tool, got.LongRunning, got.Batchable, want.Tool, want.LongRunning, want.Batchable)
		}
		if methodDescription(got.Input) != want.Input || methodDescription(got.Output) != want.Output {
			t.Fatalf("动作 %q 的散文应与迁移前原样一致（取 Schema 顶层 description）: got input=%q output=%q, want input=%q output=%q",
				want.Name, methodDescription(got.Input), methodDescription(got.Output), want.Input, want.Output)
		}
	}

	// 2. 迁移前清单之外只有控制面 method（configure/hello/health/metrics/owner_*）：它们
	//    都不是工具、不是长任务、不可批量——approval 的模型可见工具集在迁移前后都是空集。
	legacy := map[string]bool{}
	for _, want := range legacyApprovalMethods {
		legacy[want.Name] = true
	}
	for _, m := range card.Methods {
		if legacy[m.Name] {
			continue
		}
		if m.Tool || m.LongRunning || m.Batchable {
			t.Fatalf("迁移后新增的 method %q 不应作为工具/长任务/批量动作暴露: %+v", m.Name, m)
		}
	}
}

// methodDescription 取 method 的 Schema 顶层 description（迁移前名片散文的家）。
func methodDescription(schema map[string]any) string {
	if schema == nil {
		return ""
	}
	desc, _ := schema["description"].(string)
	return desc
}

func TestApprovalSchemasMatchPayloads(t *testing.T) {
	card := startApprovalForCard(t)

	approve := approvalMethod(t, card.Methods, protocol.ApprovalAction)
	if err := schemacheck.Check(protocol.CommandApprovalRequest{}, approve.Input); err != nil {
		t.Fatalf("approval_request.input 与实际载荷不符: %v", err)
	}
	if err := schemacheck.Check(protocol.CommandApprovalResult{}, approve.Output); err != nil {
		t.Fatalf("approval_request.output 与实际回执不符: %v", err)
	}
	// 嵌套结构同样是实现解码 / 回复的对象，单独比对（schemacheck 只查一层）。
	if err := schemacheck.Check(protocol.ExecutionPlan{}, approvalSchemaProp(t, approve.Input, "plan")); err != nil {
		t.Fatalf("approval_request.input.plan 与实际执行描述不符: %v", err)
	}
	if err := schemacheck.Check(protocol.ModelFeedback{}, approvalSchemaProp(t, approve.Output, "llm_feedback")); err != nil {
		t.Fatalf("approval_request.output.llm_feedback 与实现不符: %v", err)
	}

	decide := approvalMethod(t, card.Methods, protocol.ApprovalDecideAction)
	if err := schemacheck.Check(protocol.ApprovalDecision{}, decide.Input); err != nil {
		t.Fatalf("approval_decide.input 与实际载荷不符: %v", err)
	}
	// 显式豁免：decide 的回复由 decide() 直接拼 map[string]any（status/item_id/decision），
	// 没有可反射的结果结构体；Schema 里三个 property 与 map 的键一致，语义由 native_test 钉住。

	list := approvalMethod(t, card.Methods, protocol.ApprovalListAction)
	if err := schemacheck.Check(protocol.PendingApprovalList{}, list.Output); err != nil {
		t.Fatalf("approval_list.output 与实际回执不符: %v", err)
	}
	if err := schemacheck.Check(protocol.PendingApproval{}, approvalSchemaItems(t, approvalSchemaProp(t, list.Output, "items"))); err != nil {
		t.Fatalf("approval_list.output.items 与待审项结构不符: %v", err)
	}
	// 显式豁免：list 的 handler 不读请求体（Input 是空对象占位），没有载荷结构体可比。

	// 显式豁免：capabilities 的 handler 不读请求体，回复是 capabilities() 直接拼的
	// map[string]any（调试投影，字段随指标增减）；两端都没有可反射的结构体。
	if caps := approvalMethod(t, card.Methods, "capabilities"); len(caps.Input) == 0 || len(caps.Output) == 0 {
		t.Fatalf("capabilities 缺 Input/Output schema: %+v", caps)
	}
}

// approvalMethod 按名取名片里的 method。
func approvalMethod(t *testing.T, methods []spv2.Method, name string) spv2.Method {
	t.Helper()
	for _, m := range methods {
		if m.Name == name {
			return m
		}
	}
	t.Fatalf("approval 名片里没有 method %q: %+v", name, methods)
	return spv2.Method{}
}

// approvalSchemaProp 取 Schema properties 里的一个子对象 Schema。
func approvalSchemaProp(t *testing.T, schema map[string]any, name string) map[string]any {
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

// approvalSchemaItems 取数组 Schema 的元素 Schema。
func approvalSchemaItems(t *testing.T, schema map[string]any) map[string]any {
	t.Helper()
	items, ok := schema["items"].(map[string]any)
	if !ok {
		t.Fatalf("Schema 没有 items 对象: %+v", schema)
	}
	return items
}
