package tests

// 名册契约（WP-1.2d）：动作的唯一声明是注册名片里的 Methods。
//
// 迁移前手写的三条（HEAD d80fe83 的 server.go）原样抄在 legacyTimerMethods 里作为显式期望：
// 名字 / Tool / LongRunning / Batchable 必须逐条相同，Input/Output 散文取自 Schema 顶层
// description。名片还会带骨架控制面与 owner 控制面 method（Tool=false）——模型可见工具集
// 仍然只有 sleep 与 cancel。

import (
	"testing"

	"github.com/NouSart/sump/spv2"
	"github.com/NouSart/sump/timer/server"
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

// legacyTimerMethods 是迁移前手写的三条（一字未改）。
var legacyTimerMethods = []legacyMethodSpec{
	{
		Name:        "sleep",
		Tool:        true,
		LongRunning: true,
		Input:       "{ms, note?}——ms 是时长（毫秒）；note 是到点补报里原样带回来的一句话（给你自己看的备注）",
		Output:      "受理回执 {item_id, phase, fire_at}；到点后由 report_result 补报送达（可能在你收尾之后才到）",
	},
	{
		Name:   "cancel",
		Tool:   true,
		Input:  "{item_id}——sleep 受理回执里给出的句柄",
		Output: "{item_id, status}——canceled（已撤销，补报已发出）/ unknown（没有这个句柄或已到点）",
	},
	{
		// 给门户（或任何想知道"现在有哪些计时在跑"的服务）用；不作为 LLM 工具暴露。
		Name:   "list",
		Input:  "{}",
		Output: "{seq, timers:[{item_id, caller, ms, fire_at, note}]}——seq 单调递增，用来丢弃乱序的旧快照",
	},
}

func TestTimerMethodsMatchLegacyContract(t *testing.T) {
	sc := startStubCenter(t)
	_ = startTimer(t, sc, server.Config{})

	sc.mu.Lock()
	card := sc.cards["timer"]
	sc.mu.Unlock()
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

	// 1. 迁移前的手写清单逐项相同（名字 + 三项标志 + Input/Output 散文）。
	for _, want := range legacyTimerMethods {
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
	//    都不是工具、不是长任务、不可批量——模型的工具集不因迁移改变。
	legacy := map[string]bool{}
	for _, want := range legacyTimerMethods {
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
