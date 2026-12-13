package tests

// 名册契约（WP-1.2d）：动作的唯一声明是注册名片里的 Methods。
//
// 迁移前手写的那 1 条（HEAD d80fe83 的 src/qq/server/server.go）原样抄在
// legacyQQMethods 里作为显式期望：动作名、tool / long_running / batchable 必须逐条相同，
// 输入 / 输出散文（现在只剩 Schema 顶层 description 这一个家）也必须一致。骨架控制面
// （configure / hello / health / metrics）随 methods 进入名册——零暗门是预期的，
// 它们**不是模型工具**。

import (
	"sort"
	"strings"
	"testing"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/spv2"
)

// legacyMethodSpec 是迁移前手写清单里的一条（值一字未改），只作为本测试的期望。
type legacyMethodSpec struct {
	Name        string
	Tool        bool
	LongRunning bool
	Batchable   bool
	Input       string
	Output      string
}

var legacyQQMethods = []legacyMethodSpec{
	{
		Name:   "deliver",
		Input:  "{text, conversation_id}",
		Output: "回执（已发回 QQ）",
	},
}

// qqNewlyRostered 是迁移前**不在**手写清单里、迁移后随 methods 进入名册的骨架控制面：
// 进名册是为了零暗门，但都不是模型工具、不是长耗时受理、也不能攒批重放。
var qqNewlyRostered = []string{"configure", "hello", "health", "metrics"}

// qqCard 取 qq 在替身中心里的名册条目（名片的动作声明就是注册载荷里的 methods）。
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

// TestQQMethodsMatchLegacyContract：注册名片的 methods 与迁移前手写清单逐条相同
// （顺序按动作名排序比较）。
func TestQQMethodsMatchLegacyContract(t *testing.T) {
	sc := startStubCenter(t)
	nc := startStubNapCat(t)
	startQQ(t, sc, nc, "2271917353")
	card := qqCard(t, sc)

	if len(card.Methods) == 0 {
		t.Fatal("注册名片没有携带 methods（method 是唯一声明）")
	}

	// 第四步 D：qq 是入口（替主人 / 群友签发能力令牌），名片必须声明 portal 能力标签——
	// 执行类服务据此认「这枚自签令牌是不是入口签的」（见 service.RequireCap 的直调口径）。
	hasPortal := false
	for _, capability := range card.Capabilities {
		if capability == protocol.CapPortal {
			hasPortal = true
		}
	}
	if !hasPortal {
		t.Fatalf("qq 名片应声明 %q 能力标签，实际 %+v", protocol.CapPortal, card.Capabilities)
	}

	// 入口展示名由 qq 自己在名片上声明：核心服务（session / experience）按名册渲染
	// 「入口怎么显示给人看」，不再写死「qq → QQ」这张翻译表。
	if card.Title != "QQ" {
		t.Fatalf("qq 名片应声明展示名 %q，实际 %q", "QQ", card.Title)
	}

	byName := map[string]spv2.Method{}
	for _, m := range card.Methods {
		if _, dup := byName[m.Name]; dup {
			t.Fatalf("methods 出现重复动作 %q: %+v", m.Name, card.Methods)
		}
		byName[m.Name] = m
	}

	// 1. 迁移前手写的那 1 条逐项相同（三项标志 + 散文）。
	for _, want := range legacyQQMethods {
		got, ok := byName[want.Name]
		if !ok {
			t.Fatalf("注册 methods 丢了迁移前声明的动作 %q: %+v", want.Name, card.Methods)
		}
		if got.Tool != want.Tool || got.LongRunning != want.LongRunning || got.Batchable != want.Batchable {
			t.Fatalf("动作 %q 的标志与迁移前不同: got tool=%v long_running=%v batchable=%v, want tool=%v long_running=%v batchable=%v",
				want.Name, got.Tool, got.LongRunning, got.Batchable, want.Tool, want.LongRunning, want.Batchable)
		}
		in, out := protocol.SchemaDescription(got.Input), protocol.SchemaDescription(got.Output)
		if in != want.Input || out != want.Output {
			t.Fatalf("动作 %q 的散文应与迁移前原样一致（取 Schema 顶层 description）: got input=%q output=%q, want input=%q output=%q",
				want.Name, in, out, want.Input, want.Output)
		}
	}

	// 2. 迁移后新进入名册的 method 都在，且都不是工具。
	for _, name := range qqNewlyRostered {
		got, ok := byName[name]
		if !ok {
			t.Fatalf("注册 methods 缺少新进入名册的 method %q: %+v", name, card.Methods)
		}
		if got.Tool || got.LongRunning || got.Batchable {
			t.Fatalf("新进入名册的 method %q 不应作为工具/长任务/批量动作暴露: %+v", name, got)
		}
	}

	// 3. 名册动作集合 = 迁移前 1 条 ∪ 新进入名册的 method（多一条少一条都要红）。
	var names []string
	for _, m := range card.Methods {
		names = append(names, m.Name)
	}
	wantNames := make([]string, 0, len(legacyQQMethods)+len(qqNewlyRostered))
	for _, m := range legacyQQMethods {
		wantNames = append(wantNames, m.Name)
	}
	wantNames = append(wantNames, qqNewlyRostered...)
	sort.Strings(names)
	sort.Strings(wantNames)
	if strings.Join(names, ",") != strings.Join(wantNames, ",") {
		t.Fatalf("名册动作集合不符:\n got = %v\nwant = %v", names, wantNames)
	}
}
