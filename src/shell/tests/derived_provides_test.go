package tests

// 名册迁移（WP-1.2b）：shell 的名片不再手写 provides，由 service 骨架按已注册 method 派生。
//
// 迁移前手写的 run（HEAD d80fe83 的 server.go）原样抄在 legacyShellProvides 里作为显式期望：
// Action / Tool / LongRunning / Batchable 必须逐条相同，Input/Output 散文取自 Schema 顶层
// description。派生会额外覆盖骨架控制面与 owner 控制面 method（Tool=false）——模型可见
// 工具集仍然只有 run。

import (
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/shell/server"
)

// legacyShellProvides 是迁移前手写的 provides（一字未改）。
var legacyShellProvides = []protocol.Provide{
	{
		Action:      "run",
		Tool:        true,
		LongRunning: true,
		Input:       "{command: 要执行的命令行（交给服务的 shell 解释）; work_dir?: 工作目录（须在服务根目录内，可省略）}",
		Output:      "受理回执 {item_id, phase}；执行结果稍后由 report_result 补报送达（可能在你收尾之后才到）。并行还是串行由你决定：一次派发几条就并行几条，要串行就等上一条的结果再发",
	},
}

func TestShellProvidesDerivedFromMethods(t *testing.T) {
	sc := startStubCenter(t)
	_ = startShell(t, sc, server.Config{})

	sc.mu.Lock()
	card := sc.cards["shell"]
	sc.mu.Unlock()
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

	// 1. 迁移前的手写清单逐项相同（四项标志 + Input/Output 散文）。
	for _, want := range legacyShellProvides {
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

	// 3. 派生新增的动作（configure/hello/health/metrics/owner_*）不是工具——模型的工具集不因迁移改变。
	legacy := map[string]bool{}
	for _, p := range legacyShellProvides {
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
