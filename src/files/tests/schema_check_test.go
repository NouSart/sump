package tests

// 名片与实现一致性：每个 method 的 Input/Output Schema 必须覆盖 handler 真正解码 / 回复的
// 结构体字段（schemacheck）。工具 method 与非工具 method 都查；edits / operations / nodes /
// matches / diff 这些嵌套结构逐层展开，不能只写一个空 object 糊过去。

import (
	"testing"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/service/schemacheck"
	"github.com/NouSart/sump/spv2"
)

// fileMethod 从文件名片里按名取 method。
func fileMethod(t *testing.T, methods []spv2.Method, name string) spv2.Method {
	t.Helper()
	for _, m := range methods {
		if m.Name == name {
			return m
		}
	}
	t.Fatalf("files 名片里没有 method %q: %+v", name, methods)
	return spv2.Method{}
}

// propertySchema 沿 properties 取子 Schema；路径上的数组取 items（数组元素形态）。
func propertySchema(t *testing.T, schema map[string]any, path ...string) map[string]any {
	t.Helper()
	cur := schema
	for _, name := range path {
		props, ok := cur["properties"].(map[string]any)
		if !ok {
			t.Fatalf("Schema 在 %q 处没有 properties: %v", name, cur)
		}
		next, ok := props[name].(map[string]any)
		if !ok {
			t.Fatalf("Schema 里没有 property %q: %v", name, props)
		}
		if next["type"] == "array" {
			items, ok := next["items"].(map[string]any)
			if !ok {
				t.Fatalf("property %q 是数组但没有 items Schema: %v", name, next)
			}
			next = items
		}
		cur = next
	}
	return cur
}

// TestFileMethodSchemasMatchPayloads：12 个动作的 input/output Schema 覆盖实际解码 / 回复的结构体。
func TestFileMethodSchemasMatchPayloads(t *testing.T) {
	reg := registeredFileCard(t)

	cases := []struct {
		method  string
		payload any
		result  any
	}{
		{"save", protocol.FileSavePayload{}, protocol.FileSaveResult{}},
		{"fetch", protocol.FileFetchPayload{}, protocol.FileFetchResult{}},
		{"read", protocol.FileReadPayload{}, protocol.FileReadResult{}},
		{"write", protocol.FileWritePayload{}, protocol.FileWriteResult{}},
		{"edit_word", protocol.FileWordEditPayload{}, protocol.FileWordEditResult{}},
		{"edit_ppt", protocol.FilePptEditPayload{}, protocol.FilePptEditResult{}},
		{"edit_pdf", protocol.FilePdfEditPayload{}, protocol.FilePdfEditResult{}},
		{"outline", protocol.DocOutlinePayload{}, protocol.DocOutlineResult{}},
		{"read_range", protocol.DocReadPayload{}, protocol.DocReadResult{}},
		{"find", protocol.DocFindPayload{}, protocol.DocFindResult{}},
		{"patch", protocol.DocPatchPayload{}, protocol.DocPatchResult{}},
		{"verify", protocol.DocVerifyPayload{}, protocol.DocVerifyResult{}},
	}
	if len(cases) != len(legacyFileDeclarations) {
		t.Fatalf("用例数 %d 与迁移前公开动作数 %d 不同：新增/删除动作时同步这里的清单", len(cases), len(legacyFileDeclarations))
	}
	for _, tc := range cases {
		m := fileMethod(t, reg.Methods, tc.method)
		if len(m.Input) == 0 || len(m.Output) == 0 {
			t.Fatalf("%s 的 Input/Output Schema 不完整: input=%v output=%v", tc.method, m.Input, m.Output)
		}
		if err := schemacheck.Check(tc.payload, m.Input); err != nil {
			t.Errorf("%s.input 与实际载荷不符: %v", tc.method, err)
		}
		if err := schemacheck.Check(tc.result, m.Output); err != nil {
			t.Errorf("%s.output 与实际回执不符: %v", tc.method, err)
		}
	}
}

// TestFileMethodSchemasCoverNestedPayloads：嵌套结构体必须展开到字段，不能只写 `{type: object}`。
func TestFileMethodSchemasCoverNestedPayloads(t *testing.T) {
	reg := registeredFileCard(t)
	check := func(what string, payload any, schema map[string]any) {
		t.Helper()
		if err := schemacheck.Check(payload, schema); err != nil {
			t.Errorf("%s: %v", what, err)
		}
	}

	write := fileMethod(t, reg.Methods, "write")
	check("write.input.edits[]", protocol.FileWriteEdit{}, propertySchema(t, write.Input, "edits"))

	for _, name := range []string{"edit_word", "edit_ppt"} {
		m := fileMethod(t, reg.Methods, name)
		var op any
		switch name {
		case "edit_word":
			op = protocol.WordEditOperation{}
		case "edit_ppt":
			op = protocol.PptEditOperation{}
		}
		check(name+".input.operations[]", op, propertySchema(t, m.Input, "operations"))
	}

	pdf := fileMethod(t, reg.Methods, "edit_pdf")
	check("edit_pdf.input.operations[]", protocol.PdfEditOperation{}, propertySchema(t, pdf.Input, "operations"))

	outline := fileMethod(t, reg.Methods, "outline")
	node := propertySchema(t, outline.Output, "nodes")
	check("outline.output.nodes[]", protocol.DocNode{}, node)
	// children 与父节点同形（递归），同样要展开到字段。
	check("outline.output.nodes[].children[]", protocol.DocNode{}, propertySchema(t, outline.Output, "nodes", "children"))

	find := fileMethod(t, reg.Methods, "find")
	check("find.output.matches[]", protocol.DocMatch{}, propertySchema(t, find.Output, "matches"))

	patch := fileMethod(t, reg.Methods, "patch")
	check("patch.input.operations[]", protocol.DocPatchOp{}, propertySchema(t, patch.Input, "operations"))
	check("patch.input.operations[].range", protocol.DocRange{}, propertySchema(t, patch.Input, "operations", "range"))
	check("patch.output.diff[]", protocol.DocDiff{}, propertySchema(t, patch.Output, "diff"))
}
