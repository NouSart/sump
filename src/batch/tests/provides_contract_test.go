package tests

// batch 名片的单一来源：注册名片的 provides 不再手写，由 registerNativeMethods
// 注册的 method 派生（骨架 service.registrationProvides → protocol.ProvidesFromMethods）。
//
// 迁移前手写的 5 条 provides（2026-12-10 的 src/batch/server/server.go）作为显式期望写在
// 这里：四项标志与 Input/Output 散文必须逐条相同（散文现在住在对应 Schema 顶层 description）。
// 派生会额外覆盖名片里的骨架/控制面 method（Tool=false），不改变模型可见的工具集。

import (
	"sort"
	"strings"
	"testing"

	"github.com/NouSart/sump/protocol"
)

// legacyBatchProvides 是迁移前手写的 provides（一字未改）；Tool/LongRunning/Batchable
// 除 run 的 LongRunning 外均为零值——batch 自己的动作不允许再被批量调用。
var legacyBatchProvides = []protocol.Provide{
	{
		Action: "run", Tool: true, LongRunning: true,
		Input: "{service, action, items:[{input, key?, tag?}], concurrency?, on_error?, timeout_ms?, kind?, wake?}——" +
			"对目标服务的某个动作批量执行；key 标记关键项，wake.mode=key 时关键项全部结束会提前叫你",
		Output: "受理回执 {item_id, total, phase, kind}；之后最多三条补报（key 唤醒 / 首次失败 / 终态）",
	},
	{
		Action: "status", Tool: true,
		Input:  "{item_id}——run 回执里的句柄",
		Output: "{phase, total, ok, failed, skipped, pending, key_total, key_done, woken, elapsed_ms}",
	},
	{
		Action: "result", Tool: true,
		Input:  "{item_id, offset?, limit?, status?}——分页取明细；status 可只看 ok / failed / skipped / pending",
		Output: "{matched, items:[{seq, tag, key, status, error, preview, size, ms}]}",
	},
	{
		Action: "list", Tool: true,
		Input:  "{phase?, limit?, caller?}——查任务队列（模型与前端共用）",
		Output: "{jobs:[...], counts:{running, paused, done, failed}}",
	},
	{
		Action: "control", Tool: true,
		Input:  "{op: pause|resume|cancel, scope?: one|all, item_id?}——暂停可恢复，停止是终态",
		Output: "{op, scope, affected, paused, running}",
	},
}

// TestBatchProvidesDerivedFromMethods：骨架派生出的 provides 与迁移前手写清单逐条相同，
// 且覆盖名片里的全部 method（派生新增的骨架/控制面动作都不是工具）。
func TestBatchProvidesDerivedFromMethods(t *testing.T) {
	f := startFixture(t, nil)

	f.center.mu.Lock()
	card := f.center.cards["batch"]
	f.center.mu.Unlock()
	if len(card.Methods) == 0 {
		t.Fatal("注册名片没有携带 methods")
	}

	byAction := map[string]protocol.Provide{}
	for _, p := range card.Provides {
		if _, dup := byAction[p.Action]; dup {
			t.Fatalf("provides 出现重复动作 %q: %+v", p.Action, card.Provides)
		}
		byAction[p.Action] = p
	}

	for _, want := range legacyBatchProvides {
		got, ok := byAction[want.Action]
		if !ok {
			t.Fatalf("派生 provides 丢了迁移前声明的动作 %q: %+v", want.Action, card.Provides)
		}
		if got.Tool != want.Tool || got.LongRunning != want.LongRunning || got.Batchable != want.Batchable {
			t.Fatalf("动作 %q 的标志与迁移前不同: got tool=%v long_running=%v batchable=%v, want tool=%v long_running=%v batchable=%v",
				want.Action, got.Tool, got.LongRunning, got.Batchable,
				want.Tool, want.LongRunning, want.Batchable)
		}
		if got.Input != want.Input || got.Output != want.Output {
			t.Fatalf("动作 %q 的散文应与迁移前原样一致（取 Schema 顶层 description）: got input=%q output=%q, want input=%q output=%q",
				want.Action, got.Input, got.Output, want.Input, want.Output)
		}
	}

	// 派生结果覆盖名片里的全部 method（与骨架「名片由已注册 method 生成」同一条规则）。
	var methodNames, provideActions []string
	for _, m := range card.Methods {
		methodNames = append(methodNames, m.Name)
	}
	for action := range byAction {
		provideActions = append(provideActions, action)
	}
	sort.Strings(methodNames)
	sort.Strings(provideActions)
	if strings.Join(methodNames, ",") != strings.Join(provideActions, ",") {
		t.Fatalf("provides 的 Action 集合应等于 methods 的名字集合:\n methods = %v\n provides = %v", methodNames, provideActions)
	}

	// 派生新增的骨架 / owner 控制面动作不是工具，也不是长任务 / 批量动作。
	legacy := map[string]bool{}
	for _, p := range legacyBatchProvides {
		legacy[p.Action] = true
	}
	for _, p := range card.Provides {
		if legacy[p.Action] {
			continue
		}
		if p.Tool || p.LongRunning || p.Batchable {
			t.Fatalf("控制面动作 %q 不应作为工具/长任务/批量动作暴露: %+v", p.Action, p)
		}
	}

	// 迁移后的五个业务动作不允许被 batch 自己再批量调用（BATCH_NESTED）。
	for _, p := range card.Provides {
		if legacy[p.Action] && p.Batchable {
			t.Fatalf("batch 自己的动作 %q 不应声明 Batchable: %+v", p.Action, p)
		}
	}
}
