package tests

// 名册迁移（WP-1.2b）：qq 的名片不再手写 provides，由 service 骨架按已注册 method 派生
// （protocol.ProvidesFromMethods）。
//
// 迁移前手写的那 1 条（HEAD d80fe83 的 src/qq/server/server.go）原样抄在
// qqLegacyProvides 里作为显式期望：Action / Tool / LongRunning / Batchable 必须逐条相同，
// Input/Output 散文取自 Schema 顶层 description。派生会额外覆盖骨架控制面
// （configure / hello / health / metrics）——零暗门是预期的，它们**不是模型工具**。

import (
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/NouSart/sump/protocol"
)

// qqLegacyProvides 是迁移前手写的 provides（一字未改）。
var qqLegacyProvides = []protocol.Provide{
	{
		Action: "deliver",
		Input:  "{text, conversation_id}",
		Output: "回执（已发回 QQ）",
	},
}

// qqNewlyRostered 是迁移前**不在** provides 里、迁移后随派生进入名册的骨架控制面：
// 进名册是为了零暗门，但都不是模型工具、不是长耗时受理、也不能攒批重放。
var qqNewlyRostered = []string{"configure", "hello", "health", "metrics"}

// qqCard 取 qq 在替身中心里的名册条目（provides 与 methods 来自同一份注册载荷）。
func qqCard(t *testing.T, sc *stubCenter) protocol.ServiceCard {
	t.Helper()
	sc.mu.Lock()
	card, ok := sc.cards["qq"]
	sc.mu.Unlock()
	if !ok {
		t.Fatal("qq 没有向设置中心注册")
	}
	return card
}

// TestQQProvidesDerivedFromMethods：注册名片的 provides 由 methods 派生，
// 且与迁移前手写清单逐条相同（顺序按动作名排序比较）。
func TestQQProvidesDerivedFromMethods(t *testing.T) {
	sc := startStubCenter(t)
	nc := startStubNapCat(t)
	startQQ(t, sc, nc, "2271917353")
	card := qqCard(t, sc)

	if len(card.Methods) == 0 {
		t.Fatal("注册名片没有携带 methods（迁移后 method 是唯一声明）")
	}
	// 单一来源：provides 必须等于由同一份 methods 派生的结果（没有第二份手写声明残留）。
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

	// 1. 迁移前手写的那 1 条逐项相同（四项标志 + 散文）。
	for _, want := range qqLegacyProvides {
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

	// 2. 迁移后新进入名册的 method 都在，且都不是工具。
	for _, name := range qqNewlyRostered {
		got, ok := byAction[name]
		if !ok {
			t.Fatalf("派生 provides 缺少新进入名册的 method %q: %+v", name, card.Provides)
		}
		if got.Tool || got.LongRunning || got.Batchable {
			t.Fatalf("新进入名册的 method %q 不应作为工具/长任务/批量动作暴露: %+v", name, got)
		}
	}

	// 3. 名册动作集合 = 迁移前 1 条 ∪ 新进入名册的 method（多一条少一条都要红）。
	var names []string
	for _, p := range card.Provides {
		names = append(names, p.Action)
	}
	wantActions := make([]string, 0, len(qqLegacyProvides)+len(qqNewlyRostered))
	for _, p := range qqLegacyProvides {
		wantActions = append(wantActions, p.Action)
	}
	wantActions = append(wantActions, qqNewlyRostered...)
	sort.Strings(names)
	sort.Strings(wantActions)
	if strings.Join(names, ",") != strings.Join(wantActions, ",") {
		t.Fatalf("名册动作集合不符:\n got = %v\nwant = %v", names, wantActions)
	}
}
