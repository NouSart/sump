package tests

// files 的名册 provides 不再手写：骨架据已注册 method 派生（WP-1.2b）。
//
// 迁移前的手写清单（d80fe83 的 src/files/server/server.go）作为显式期望钉在这里，
// 证明派生不改变既有公开动作的 Action / Tool / LongRunning / Batchable，且原来 provides
// 里的 Input/Output 散文原样来自对应 Schema 顶层的 description。

import (
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/NouSart/sump/protocol"
)

// legacyFileProvides 是迁移前手写的 provides（一字未改，含散文与标志）。
var legacyFileProvides = []protocol.Provide{
	{Action: "save", Tool: true, Input: "{url} 或 {data(base64), filename, mime}", Output: "{id, filename, mime, size}"},
	{Action: "fetch", Input: "{id}", Output: "{id, filename, mime, data(base64), size}"},
	{Action: "read", Tool: true, Input: "{id, offset?, limit?}", Output: "{id, filename, text, truncated, total, next, warnings}（文本类 / .xlsx 转 TSV / .docx/.pptx/.pdf 提取正文；next 非 0 时带 offset 续读）"},
	{Action: "write", Tool: true, Input: "{id, sheet, edits:[{cell, value}]}", Output: "{id, sheet, updated}（就地修改 .xlsx；先 read 看清坐标再改）"},
	{Action: "edit_word", Tool: true, Input: "{id, operations:[{op, old, new}]}", Output: "{id, replaced}（就地修改 .docx 正文；v0 仅 op='replace'）"},
	{Action: "edit_ppt", Tool: true, Input: "{id, operations:[{op, old, new}]}", Output: "{id, replaced}（就地修改 .pptx 幻灯片文本；v0 仅 op='replace'）"},
	{Action: "edit_pdf", Tool: true, Input: "{id, operations:[{op, pages?, degrees?, properties?}]}", Output: "{id, applied}（就地修改 .pdf；v0 支持 set_info/rotate/delete_pages/keep_pages）"},
	{Action: "outline", Tool: true, Input: "{id, depth?}", Output: "{id, doc_kind, digest, exact_digest, nodes:[{id, type, text, level, truncated, exact_anchor, children}], node_count, chars, tables, parts, warnings}（先看结构再决定读哪段；digest 规范化空白，exact_digest 不折叠）"},
	{Action: "read_range", Tool: true, Input: "{id, node?, offset?, limit?}", Output: "{id, doc_kind, digest, exact_digest, node, text, total, next}（按节点分页读；next 非 0 表示还有下一块）"},
	{Action: "find", Tool: true, Input: "{id, text, node?, regex?, limit?}", Output: "{id, digest, exact_digest, matches:[{node, run, start, end, context, exact_anchor}]}（只找位置不改文档；同段多处各占一条）"},
	{Action: "patch", Tool: true, Input: "{id, anchor?, exact_anchor?, operations:[{op, node, range?, text?, anchor?, exact_anchor?}]}", Output: "{id, applied, digest, exact_digest, diff, warnings}（按节点地址就地改 .docx；range 编辑用 exact_anchor；整批原子）"},
	{Action: "verify", Tool: true, Input: "{id, digest?, contains?, not_contains?}", Output: "{id, ok, digest, failures}（改完自查：指纹与片段核对）"},
}

// registeredFileCard 取 files 的注册名片：派生 provides 与 methods 都来自这一份数据。
func registeredFileCard(t *testing.T) protocol.RegisterPayload {
	t.Helper()
	sc := startStubCenter(t)
	_ = startFiles(t, sc.URL(), 4000)
	deadline := time.Now().Add(5 * time.Second)
	for {
		for _, reg := range sc.Registers() {
			if reg.Name == "files" {
				return reg
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("files 没有在 5s 内向设置中心注册")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestFileProvidesDerivedFromMethods：派生 provides 与迁移前手写清单逐条相同（按动作名排序），
// 且 Action 集合等于 methods 的名字集合；派生额外带出的控制面 method 不是工具。
func TestFileProvidesDerivedFromMethods(t *testing.T) {
	reg := registeredFileCard(t)
	if len(reg.Methods) == 0 {
		t.Fatal("注册名片没有携带 methods")
	}

	byAction := map[string]protocol.Provide{}
	for _, p := range reg.Provides {
		if _, dup := byAction[p.Action]; dup {
			t.Fatalf("provides 出现重复动作 %q: %+v", p.Action, reg.Provides)
		}
		byAction[p.Action] = p
	}

	// 1. 迁移前的手写清单逐项相同：四项标志 + Input/Output 散文。
	legacy := append([]protocol.Provide(nil), legacyFileProvides...)
	sort.Slice(legacy, func(i, j int) bool { return legacy[i].Action < legacy[j].Action })
	for _, want := range legacy {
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

	// 2. provides 的 Action 集合等于 methods 的名字集合（名片即注册内容）。
	var methodNames, provideActions []string
	for _, m := range reg.Methods {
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

	// 3. 派生额外带来的控制面 method（configure / hello / health / metrics）不是工具、
	//    不是长任务、不可批量——模型的工具集不因迁移而改变。
	legacySet := map[string]bool{}
	for _, p := range legacyFileProvides {
		legacySet[p.Action] = true
	}
	extra := 0
	for _, p := range reg.Provides {
		if legacySet[p.Action] {
			continue
		}
		extra++
		if p.Tool || p.LongRunning || p.Batchable {
			t.Fatalf("控制面动作 %q 不应作为工具/长任务/批量动作暴露: %+v", p.Action, p)
		}
	}
	if extra == 0 {
		t.Fatal("派生 provides 应额外覆盖名片里的控制面 method（configure/hello/health/metrics）")
	}
}
