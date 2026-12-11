package tests

// 名册迁移（WP-1.2b）：reasoner 的名片不再手写 provides，由 service 骨架按已注册 method 派生
// （protocol.ProvidesFromMethods）。
//
// 迁移前手写的 5 条（HEAD d80fe83 的 src/reasoner/server/server.go）原样抄在
// reasonerLegacyProvides 里作为显式期望：Action / Tool / LongRunning / Batchable 必须逐条相同，
// Input/Output 散文取自 Schema 顶层 description。派生会额外覆盖两个入站 method
// （report_result / user_hold）与骨架控制面（configure / hello / health / metrics）——
// 零暗门是预期的，它们**不是模型工具**，模型可见工具集不因迁移改变。

import (
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/NouSart/sump/protocol"
)

// reasonerLegacyProvides 是迁移前手写的 provides（一字未改）。
var reasonerLegacyProvides = []protocol.Provide{
	{
		Action: "message",
		Tool:   true,
		Input:  "统一消息 {text, sender?, intent?, reply_to?, conversation?}（human=authority owner / agent=authority none）",
		Output: "受理回执（最终结果由 deliver 另行送达）",
	},
	{
		Action: "think",
		Input:  "单步推理 {prompt, system?, model?, max_tokens?}",
		Output: "{text}（一次补全：不带工具、不开任务、不进黑板；所有非任务型模型调用的统一出口）",
	},
	{
		Action: "echo",
		Input:  "任意",
		Output: "原样返回（测试用）",
	},
	{
		Action: "debug_call",
		Input:  "{to, action, input}",
		Output: "目标服务的响应数据（调试用）",
	},
	{
		Action: "retry",
		Input:  "{conversation_id}（门户专用：对上一轮失败、任务还开着的会话再跑一轮）",
		Output: "{retried, conversation_id}",
	},
}

// reasonerNewlyRostered 是迁移前**不在** provides 里、迁移后随派生进入名册的 method：
// 两个入站动作（别人调它 / 入口服务的控制面）与骨架控制面。进名册是为了零暗门，
// 但它们都不是模型工具、不是长耗时受理、也不能攒批重放。
var reasonerNewlyRostered = []string{
	"report_result", // 入站：异步动作的补报回灌
	"user_hold",     // 入站：门户停手 / 继续的控制面
	"configure",     // 骨架：设置中心下发单个设置项
	"hello",         // 骨架：取服务卡
	"health",        // 骨架：健康探针
	"metrics",       // 骨架：指标快照
}

// reasonerRegister 取 reasoner 的注册载荷（迁移后名片与 methods 同一份来源）。
func reasonerRegister(t *testing.T, sc *stubCenter) protocol.RegisterPayload {
	t.Helper()
	for _, reg := range sc.Registers() {
		if reg.Name == "reasoner" {
			return reg
		}
	}
	t.Fatalf("reasoner 没有向设置中心注册: %+v", sc.Registers())
	return protocol.RegisterPayload{}
}

// TestReasonerProvidesDerivedFromMethods：注册名片的 provides 由 methods 派生，
// 且与迁移前手写清单逐条相同（顺序按动作名排序比较）。
func TestReasonerProvidesDerivedFromMethods(t *testing.T) {
	sc := startStubCenter(t)
	startReasoner(t, sc.URL())
	reg := reasonerRegister(t, sc)

	if len(reg.Methods) == 0 {
		t.Fatal("注册名片没有携带 methods（迁移后 method 是唯一声明）")
	}
	// 单一来源：provides 必须等于由同一份 methods 派生的结果（没有第二份手写声明残留）。
	if derived := protocol.ProvidesFromMethods(reg.Methods); !reflect.DeepEqual(reg.Provides, derived) {
		t.Fatalf("provides 应等于由注册 methods 派生的结果:\n got = %+v\nwant = %+v", reg.Provides, derived)
	}

	byAction := map[string]protocol.Provide{}
	for _, p := range reg.Provides {
		if _, dup := byAction[p.Action]; dup {
			t.Fatalf("provides 出现重复动作 %q: %+v", p.Action, reg.Provides)
		}
		byAction[p.Action] = p
	}

	// 1. 迁移前手写的 5 条逐项相同（四项标志 + 散文）。
	for _, want := range reasonerLegacyProvides {
		got, ok := byAction[want.Action]
		if !ok {
			t.Fatalf("派生 provides 丢了迁移前声明的动作 %q: %+v", want.Action, reg.Provides)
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

	// 2. 迁移后新进入名册的 method 都在，且都不是工具（零暗门的代价必须只是"看得见"）。
	for _, name := range reasonerNewlyRostered {
		got, ok := byAction[name]
		if !ok {
			t.Fatalf("派生 provides 缺少新进入名册的 method %q: %+v", name, reg.Provides)
		}
		if got.Tool || got.LongRunning || got.Batchable {
			t.Fatalf("新进入名册的 method %q 不应作为工具/长任务/批量动作暴露: %+v", name, got)
		}
	}

	// 3. 名册动作集合 = 迁移前 5 条 ∪ 新进入名册的 method（多一条少一条都要红）。
	var names []string
	for _, p := range reg.Provides {
		names = append(names, p.Action)
	}
	wantActions := make([]string, 0, len(reasonerLegacyProvides)+len(reasonerNewlyRostered))
	for _, p := range reasonerLegacyProvides {
		wantActions = append(wantActions, p.Action)
	}
	wantActions = append(wantActions, reasonerNewlyRostered...)
	sort.Strings(names)
	sort.Strings(wantActions)
	if strings.Join(names, ",") != strings.Join(wantActions, ",") {
		t.Fatalf("名册动作集合不符:\n got = %v\nwant = %v", names, wantActions)
	}
}
