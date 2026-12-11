package tests

// 设置中心自己的名册条目：provides 不再手写，由 selfMethods() 派生。
//
// 迁移前的手写清单（acbf325 的 src/settings-center/server/server.go）作为显式期望写在这里，
// 证明派生不改变既有公开动作的 Action / Tool / LongRunning / Batchable，且 Input/Output
// 散文原样取自 Schema 顶层的 description。派生会额外覆盖名片里的控制面 method（骨架同一条
// 规则：名片即注册内容），这些动作 Tool=false，不改变模型可见的工具集。

import (
	"sort"
	"strings"
	"testing"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/spv2"
)

// legacySelfProvides 是迁移前手写的 provides（一字未改）；Tool/LongRunning/Batchable 均为零值。
var legacySelfProvides = []protocol.Provide{
	{Action: "ping", Output: "pong（连通性测试）"},
	{Action: "roster", Output: "最新全量服务清单（DNS 式拉取）"},
	{Action: "report", Input: "{kind?, message}", Output: "回执（中心记日志并交给消费挂点）"},
}

func TestSelfProvidesDerivedFromMethods(t *testing.T) {
	s := startMethodCenter(t)
	c := dialCenter(t, centerURL(s))

	var roster protocol.RosterPayload
	if err := callCenter(t, c, "roster", nil, &roster); err != nil {
		t.Fatal(err)
	}
	self, ok := cardByName(roster, "settings-center")
	if !ok {
		t.Fatalf("名册里没有设置中心自己: %+v", roster)
	}
	if len(self.Methods) == 0 {
		t.Fatal("设置中心自己的名片没有 methods")
	}

	byAction := map[string]protocol.Provide{}
	for _, p := range self.Provides {
		if _, dup := byAction[p.Action]; dup {
			t.Fatalf("provides 出现重复动作 %q: %+v", p.Action, self.Provides)
		}
		byAction[p.Action] = p
	}

	// 1. 迁移前的手写清单逐项相同（四项标志 + Input/Output 散文）。
	for _, want := range legacySelfProvides {
		got, ok := byAction[want.Action]
		if !ok {
			t.Fatalf("派生 provides 丢了迁移前声明的动作 %q: %+v", want.Action, self.Provides)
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

	// 2. 派生结果覆盖名片里的全部 method（与骨架「名片由已注册 method 生成」同一条规则）。
	var methodNames, provideActions []string
	for _, m := range self.Methods {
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

	// 3. 派生新增的控制面动作（register / heartbeat / list_settings / set_setting /
	//    reset_setting / report_setting）不是工具——模型的工具集不因迁移而改变。
	legacy := map[string]bool{}
	for _, p := range legacySelfProvides {
		legacy[p.Action] = true
	}
	for _, p := range self.Provides {
		if legacy[p.Action] {
			continue
		}
		if p.Tool || p.LongRunning || p.Batchable {
			t.Fatalf("控制面动作 %q 不应作为工具/长任务/批量动作暴露: %+v", p.Action, p)
		}
	}
}

// TestProvidesFromMethods 钉死共用派生函数的四项口径（骨架与设置中心都走这一份）。
func TestProvidesFromMethods(t *testing.T) {
	methods := []spv2.Method{
		{
			Name: "sleep", Tool: true, LongRunning: true, Batchable: true,
			Input:  map[string]any{"type": "object", "description": "输入散文"},
			Output: map[string]any{"type": "object", "description": "输出散文"},
		},
		{Name: "ping", Input: map[string]any{"type": "object"}},
	}
	got := protocol.ProvidesFromMethods(methods)
	if len(got) != 2 {
		t.Fatalf("每个 method 应派生一条 provide: %+v", got)
	}
	if got[0].Action != "sleep" || !got[0].Tool || !got[0].LongRunning || !got[0].Batchable {
		t.Fatalf("标志没有从 method 派生: %+v", got[0])
	}
	if got[0].Input != "输入散文" || got[0].Output != "输出散文" {
		t.Fatalf("Input/Output 应取 Schema 顶层 description: %+v", got[0])
	}
	if got[1].Action != "ping" || got[1].Input != "" || got[1].Output != "" || got[1].Tool {
		t.Fatalf("没有 description 时应留空、标志为零值: %+v", got[1])
	}
}
