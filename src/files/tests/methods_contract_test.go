package tests

// 名册 methods 的契约：迁移前的手写公开动作清单（d80fe83 的 src/files/server/server.go）
// 作为显式期望钉在这里，证明改成 method 声明后既有公开动作的 Tool / LongRunning / Batchable
// 与 Input/Output 散文（各自 Schema 顶层 description）逐条不变，且控制面 method 不会被当作
// 工具暴露——模型的工具集不因这次迁移而改变。

import (
	"testing"
	"time"

	"github.com/NouSart/sump/protocol"
)

// legacyDecl 是迁移前名片里一个动作的声明：名称 + 三个暴露标志 + 输入/输出散文。
// 迁移前它是手写 provides 里的一条；provides 字段删除后这些期望值原样保留，用来和
// 注册名片里的 method 逐条比对。
type legacyDecl struct {
	Name        string
	Tool        bool
	LongRunning bool
	Batchable   bool
	Input       string
	Output      string
}

// legacyFileDeclarations 是迁移前的公开动作清单（一字未改，含散文与标志）。
var legacyFileDeclarations = []legacyDecl{
	{Name: "save", Tool: true, Input: "{url} 或 {data(base64), filename, mime}", Output: "{id, filename, mime, size}"},
	{Name: "fetch", Input: "{id}", Output: "{id, filename, mime, data(base64), size}"},
	{Name: "read", Tool: true, Input: "{id, offset?, limit?}", Output: "{id, filename, text, truncated, total, next, warnings}（文本类 / .xlsx 转 TSV / .docx/.pptx/.pdf 提取正文；next 非 0 时带 offset 续读）"},
	{Name: "write", Tool: true, Input: "{id, sheet, edits:[{cell, value}]}", Output: "{id, sheet, updated}（就地修改 .xlsx；先 read 看清坐标再改）"},
	{Name: "edit_word", Tool: true, Input: "{id, operations:[{op, old, new}]}", Output: "{id, replaced}（就地修改 .docx 正文；v0 仅 op='replace'）"},
	{Name: "edit_ppt", Tool: true, Input: "{id, operations:[{op, old, new}]}", Output: "{id, replaced}（就地修改 .pptx 幻灯片文本；v0 仅 op='replace'）"},
	{Name: "edit_pdf", Tool: true, Input: "{id, operations:[{op, pages?, degrees?, properties?}]}", Output: "{id, applied}（就地修改 .pdf；v0 支持 set_info/rotate/delete_pages/keep_pages）"},
	{Name: "outline", Tool: true, Input: "{id, depth?}", Output: "{id, doc_kind, digest, exact_digest, nodes:[{id, type, text, level, truncated, exact_anchor, children}], node_count, chars, tables, parts, warnings}（先看结构再决定读哪段；digest 规范化空白，exact_digest 不折叠）"},
	{Name: "read_range", Tool: true, Input: "{id, node?, offset?, limit?}", Output: "{id, doc_kind, digest, exact_digest, node, text, total, next}（按节点分页读；next 非 0 表示还有下一块）"},
	{Name: "find", Tool: true, Input: "{id, text, node?, regex?, limit?}", Output: "{id, digest, exact_digest, matches:[{node, run, start, end, context, exact_anchor}]}（只找位置不改文档；同段多处各占一条）"},
	{Name: "patch", Tool: true, Input: "{id, anchor?, exact_anchor?, operations:[{op, node, range?, text?, anchor?, exact_anchor?}]}", Output: "{id, applied, digest, exact_digest, diff, warnings}（按节点地址就地改 .docx；range 编辑用 exact_anchor；整批原子）"},
	{Name: "verify", Tool: true, Input: "{id, digest?, contains?, not_contains?}", Output: "{id, ok, digest, failures}（改完自查：指纹与片段核对）"},
}

// registeredFileCard 取 files 的注册名片：method 声明是名册内容的唯一来源。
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

// TestFileMethodsMatchMigratedDeclarations：注册名片里的 methods 与迁移前手写清单逐条相同
// （按动作名取），且多出来的只能是控制面 method（不暴露给模型）。
func TestFileMethodsMatchMigratedDeclarations(t *testing.T) {
	reg := registeredFileCard(t)
	if len(reg.Methods) == 0 {
		t.Fatal("注册名片没有携带 methods")
	}
	seen := map[string]bool{}
	for _, m := range reg.Methods {
		if seen[m.Name] {
			t.Fatalf("名册 methods 出现重复 method %q: %+v", m.Name, reg.Methods)
		}
		seen[m.Name] = true
	}

	// 1. 迁移前的公开动作逐项相同：三个暴露标志 + Input/Output 散文（取 Schema 顶层 description）。
	for _, want := range legacyFileDeclarations {
		got := fileMethod(t, reg.Methods, want.Name)
		if got.Tool != want.Tool || got.LongRunning != want.LongRunning || got.Batchable != want.Batchable {
			t.Fatalf("动作 %q 的标志与迁移前不同: got tool=%v long_running=%v batchable=%v, want tool=%v long_running=%v batchable=%v",
				want.Name, got.Tool, got.LongRunning, got.Batchable, want.Tool, want.LongRunning, want.Batchable)
		}
		gotIn, gotOut := protocol.SchemaDescription(got.Input), protocol.SchemaDescription(got.Output)
		if gotIn != want.Input || gotOut != want.Output {
			t.Fatalf("动作 %q 的散文应与迁移前原样一致（取 Schema 顶层 description）: got input=%q output=%q, want input=%q output=%q",
				want.Name, gotIn, gotOut, want.Input, want.Output)
		}
	}

	// 2. 多出来的 method 只能是控制面（configure / hello / health / metrics）：不是工具、
	//    不是长任务、不可批量——模型的工具集不因迁移而改变。
	legacySet := map[string]bool{}
	for _, d := range legacyFileDeclarations {
		legacySet[d.Name] = true
	}
	extra := 0
	for _, m := range reg.Methods {
		if legacySet[m.Name] {
			continue
		}
		extra++
		if m.Tool || m.LongRunning || m.Batchable {
			t.Fatalf("控制面 method %q 不应作为工具/长任务/批量动作暴露: %+v", m.Name, m)
		}
	}
	if extra == 0 {
		t.Fatal("名册 methods 应额外覆盖名片里的控制面 method（configure/hello/health/metrics）")
	}
}
