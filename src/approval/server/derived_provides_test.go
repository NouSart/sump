package server

// 名册迁移（WP-1.2b）：approval 的名片不再手写 provides，由 service 骨架按已注册 method 派生。
//
// 迁移前手写的四条（HEAD d80fe83 的 server.go）原样抄在 legacyApprovalProvides 里作为显式期望：
// Action / Tool / LongRunning / Batchable 必须逐条相同，Input/Output 散文取自 Schema 顶层
// description。派生会额外覆盖骨架控制面与 owner 控制面 method（Tool=false）——approval 本来
// 就没有工具，模型可见工具集不因迁移改变。

import (
	"context"
	"io"
	"log"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/NouSart/sump/approval/engine"
	"github.com/NouSart/sump/approval/policy"
	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/service/schemacheck"
	"github.com/NouSart/sump/spv2"
)

// legacyApprovalProvides 是迁移前手写的 provides（一字未改）；四条都不是工具、不是长任务、不可批量。
var legacyApprovalProvides = []protocol.Provide{
	{
		Action: protocol.ApprovalAction,
		Input:  "{schema_version,item_id,plan}",
		Output: "{decision,reason_code,llm_feedback,plan_digest,policy_version}",
	},
	{
		Action: protocol.ApprovalDecideAction,
		Input:  "{item_id,decision(allow|deny),note?}",
		Output: "{status,item_id,decision}（仅门户可调）",
	},
	{
		Action: protocol.ApprovalListAction,
		Input:  "{}",
		Output: "{items:[{item_id,command,work_dir,reason_code,summary,expires_ms}]}（仅门户可调）",
	},
	{
		Action: "capabilities",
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

func TestApprovalProvidesDerivedFromMethods(t *testing.T) {
	card := startApprovalForCard(t)
	if len(card.Methods) == 0 {
		t.Fatal("注册名片没有携带 methods")
	}

	// 注册名片上的 provides 必须等于由同一份 methods 派生的结果（单一来源，无第二份声明）。
	if derived := protocol.ProvidesFromMethods(card.Methods); !reflect.DeepEqual(card.Provides, derived) {
		t.Fatalf("provides 应等于由注册 methods 派生的结果:\n got = %+v\nwant = %+v", card.Provides, derived)
	}

	byAction := map[string]protocol.Provide{}
	for _, p := range card.Provides {
		if _, dup := byAction[p.Action]; dup {
			t.Fatalf("provides 出现重复动作 %q: %+v", p.Action, card.Provides)
		}
		byAction[p.Action] = p
	}

	// 1. 迁移前的四条逐项相同（四项标志 + Input/Output 散文）。
	for _, want := range legacyApprovalProvides {
		got, ok := byAction[want.Action]
		if !ok {
			t.Fatalf("派生 provides 丢了迁移前声明的动作 %q: %+v", want.Action, card.Provides)
		}
		if got.Tool != want.Tool || got.LongRunning != want.LongRunning || got.Batchable != want.Batchable {
			t.Fatalf("动作 %q 的标志与迁移前不同: got tool=%v long_running=%v batchable=%v, want tool=%v long_running=%v batchable=%v",
				want.Action, got.Tool, got.LongRunning, got.Batchable, want.Tool, want.LongRunning, want.Batchable)
		}
		if got.Input != want.Input || got.Output != want.Output {
			t.Fatalf("动作 %q 的散文应与迁移前原样一致（取 Schema 顶层 description）: got input=%q output=%q, want input=%q output=%q",
				want.Action, got.Input, got.Output, want.Input, want.Output)
		}
	}

	// 2. 派生结果覆盖名片里的全部 method（与骨架「名片即注册内容」同一条规则）。
	var methodNames, actions []string
	for _, m := range card.Methods {
		methodNames = append(methodNames, m.Name)
	}
	for action := range byAction {
		actions = append(actions, action)
	}
	sort.Strings(methodNames)
	sort.Strings(actions)
	if strings.Join(methodNames, ",") != strings.Join(actions, ",") {
		t.Fatalf("provides 的 Action 集合应等于 methods 的名字集合:\n methods = %v\n provides = %v", methodNames, actions)
	}

	// 3. 派生新增的动作（configure/hello/health/metrics/owner_*）不是工具、不是长任务、不可批量——
	//    approval 的模型可见工具集在迁移前后都是空集。
	legacy := map[string]bool{}
	for _, p := range legacyApprovalProvides {
		legacy[p.Action] = true
	}
	for _, p := range card.Provides {
		if legacy[p.Action] {
			continue
		}
		if p.Tool || p.LongRunning || p.Batchable {
			t.Fatalf("派生新增的动作 %q 不应作为工具/长任务/批量动作暴露: %+v", p.Action, p)
		}
	}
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
