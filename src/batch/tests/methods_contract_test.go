package tests

// batch 名片的单一来源：注册名片上的动作声明由 registerNativeMethods 注册的 method 生成
// （名册以 methods 为准，不再另写一份提供清单）。
//
// 迁移前手写的 5 条动作声明（2026-12-10 的 src/batch/server/server.go）作为显式期望写在
// 这里：三项标志与 Input/Output 散文必须逐条相同（散文现在住在对应 Schema 顶层 description）。
// 名片同时覆盖骨架 / 控制面 method（Tool=false），不改变模型可见的工具集。

import (
	"sort"
	"strings"
	"testing"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/spv2"
)

// legacyBatchAction 是迁移前手写的动作声明（一字未改）；Tool/LongRunning/Batchable
// 除 run 的 LongRunning 外均为零值——batch 自己的动作不允许再被批量调用。
type legacyBatchAction struct {
	name        string
	tool        bool
	longRunning bool
	batchable   bool
	input       string
	output      string
}

var legacyBatchActions = []legacyBatchAction{
	{
		name: "run", tool: true, longRunning: true,
		input: "{service, action, items:[{input, key?, tag?}], concurrency?, on_error?, timeout_ms?, kind?, wake?}——" +
			"对目标服务的某个动作批量执行；key 标记关键项，wake.mode=key 时关键项全部结束会提前叫你",
		output: "受理回执 {item_id, total, phase, kind}；之后最多三条补报（key 唤醒 / 首次失败 / 终态）",
	},
	{
		name: "status", tool: true,
		input:  "{item_id}——run 回执里的句柄",
		output: "{phase, total, ok, failed, skipped, pending, key_total, key_done, woken, elapsed_ms}",
	},
	{
		name: "result", tool: true,
		input:  "{item_id, offset?, limit?, status?}——分页取明细；status 可只看 ok / failed / skipped / pending",
		output: "{matched, items:[{seq, tag, key, status, error, preview, size, ms}]}",
	},
	{
		name: "list", tool: true,
		input:  "{phase?, limit?, caller?}——查任务队列（模型与前端共用）",
		output: "{jobs:[...], counts:{running, paused, done, failed}}",
	},
	{
		name: "control", tool: true,
		input:  "{op: pause|resume|cancel, scope?: one|all, item_id?}——暂停可恢复，停止是终态",
		output: "{op, scope, affected, paused, running}",
	},
}

// TestBatchMethodsOnRegisteredCard：注册名片上的 methods 与迁移前手写清单逐条相同，
// 且覆盖名片里的全部业务动作（骨架 / 控制面动作既不是工具，也不是长任务 / 批量动作）。
func TestBatchMethodsOnRegisteredCard(t *testing.T) {
	f := startFixture(t, nil)

	f.center.mu.Lock()
	card := f.center.cards["batch"]
	f.center.mu.Unlock()
	if len(card.Methods) == 0 {
		t.Fatal("注册名片没有携带 methods")
	}

	byName := map[string]spv2.Method{}
	for _, m := range card.Methods {
		if _, dup := byName[m.Name]; dup {
			t.Fatalf("methods 出现重复动作 %q: %v", m.Name, methodNames(card.Methods))
		}
		byName[m.Name] = m
	}

	for _, want := range legacyBatchActions {
		got, ok := byName[want.name]
		if !ok {
			t.Fatalf("名片 methods 丢了迁移前声明的动作 %q: %v", want.name, methodNames(card.Methods))
		}
		if got.Tool != want.tool || got.LongRunning != want.longRunning || got.Batchable != want.batchable {
			t.Fatalf("动作 %q 的标志与迁移前不同: got tool=%v long_running=%v batchable=%v, want tool=%v long_running=%v batchable=%v",
				want.name, got.Tool, got.LongRunning, got.Batchable,
				want.tool, want.longRunning, want.batchable)
		}
		if protocol.SchemaDescription(got.Input) != want.input || protocol.SchemaDescription(got.Output) != want.output {
			t.Fatalf("动作 %q 的散文应与迁移前原样一致（取 Schema 顶层 description）: got input=%q output=%q, want input=%q output=%q",
				want.name, protocol.SchemaDescription(got.Input), protocol.SchemaDescription(got.Output), want.input, want.output)
		}
	}

	// 名片里的工具集合恰好是迁移前的五个业务动作：新增的骨架 / owner 控制面动作不露出来。
	legacy := map[string]bool{}
	var wantTools []string
	for _, want := range legacyBatchActions {
		legacy[want.name] = true
		wantTools = append(wantTools, want.name)
	}
	var tools []string
	for _, m := range card.Methods {
		if m.Tool {
			tools = append(tools, m.Name)
		}
		if !legacy[m.Name] && (m.Tool || m.LongRunning || m.Batchable) {
			t.Fatalf("控制面动作 %q 不应作为工具/长任务/批量动作暴露: tool=%v long_running=%v batchable=%v",
				m.Name, m.Tool, m.LongRunning, m.Batchable)
		}
	}
	sort.Strings(tools)
	sort.Strings(wantTools)
	if strings.Join(tools, ",") != strings.Join(wantTools, ",") {
		t.Fatalf("名片 tools 应恰好是迁移前的五个业务动作:\n tools = %v\n want  = %v", tools, wantTools)
	}

	// 迁移后的五个业务动作不允许被 batch 自己再批量调用（BATCH_NESTED）。
	for _, want := range legacyBatchActions {
		if byName[want.name].Batchable {
			t.Fatalf("batch 自己的动作 %q 不应声明 Batchable: %+v", want.name, byName[want.name])
		}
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
