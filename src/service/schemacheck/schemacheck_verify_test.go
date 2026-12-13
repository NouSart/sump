package schemacheck

// 变异式验收：四种破坏（删字段对应属性、加不存在的属性名、类型改错、required 指空）
// 均被检出；合法情况（嵌套、指针、切片、map、interface{}）不误报；豁免只有显式才生效。

import (
	"strings"
	"testing"
)

// 用 shell 的 ShellRunPayload 结构体做变异源 —— 这是生产级结构体，不是玩具。
type shellRun struct {
	Command string `msgpack:"command"`
	WorkDir string `msgpack:"work_dir,omitempty"`
}

func shellSchema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"command":  map[string]any{"type": "string", "maxLength": 4096},
			"work_dir": map[string]any{"type": "string", "maxLength": 260},
		},
		"required": []any{"command"},
	}
}

func TestVerifySchemacheckLegalPasses(t *testing.T) {
	if err := Check(shellRun{}, shellSchema()); err != nil {
		t.Fatalf("合法 Schema 不应报错: %v", err)
	}
	if err := Check(&shellRun{}, shellSchema()); err != nil {
		t.Fatalf("指针载荷不应报错: %v", err)
	}
}

// 破坏 1：删掉一个字段对应的属性
func TestVerifySchemacheckMissingFieldProperty(t *testing.T) {
	schema := shellSchema()
	delete(schema["properties"].(map[string]any), "work_dir")
	err := Check(shellRun{}, schema)
	if err == nil || !strings.Contains(err.Error(), "work_dir") {
		t.Fatalf("缺属性应报错并指出 work_dir: %v", err)
	}
}

// 破坏 2：加一个不存在的属性名
func TestVerifySchemacheckExtraProperty(t *testing.T) {
	schema := shellSchema()
	schema["properties"].(map[string]any)["old_field"] = map[string]any{"type": "integer"}
	err := Check(shellRun{}, schema)
	if err == nil || !strings.Contains(err.Error(), "old_field") {
		t.Fatalf("多余属性应报错并指出 old_field: %v", err)
	}
}

// 破坏 3：把属性类型改错
func TestVerifySchemacheckWrongType(t *testing.T) {
	schema := shellSchema()
	schema["properties"].(map[string]any)["command"] = map[string]any{"type": "integer"}
	err := Check(shellRun{}, schema)
	if err == nil || !strings.Contains(err.Error(), "command") || !strings.Contains(err.Error(), "类型不兼容") {
		t.Fatalf("类型改错应报错: %v", err)
	}
}

// 破坏 4：required 里放一个不在 properties 的名字
func TestVerifySchemacheckGhostRequired(t *testing.T) {
	schema := shellSchema()
	schema["required"] = []any{"command", "ghost"}
	err := Check(shellRun{}, schema)
	if err == nil || !strings.Contains(err.Error(), "ghost") || !strings.Contains(err.Error(), "required") {
		t.Fatalf("required 指空应报错: %v", err)
	}
}

// 合法情况：嵌套结构体不误报
type outer struct {
	Inner nested   `msgpack:"inner"`
	Ptr   *nested  `msgpack:"ptr"`
	List  []nested `msgpack:"list"`
}

func nestedSchema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"inner": map[string]any{"type": "object"},
			"ptr":   map[string]any{"type": "object"},
			"list":  map[string]any{"type": "array"},
		},
	}
}

func TestVerifySchemacheckNestedStructOkay(t *testing.T) {
	if err := Check(outer{}, nestedSchema()); err != nil {
		t.Fatalf("嵌套/指针/切片字段应不误报: %v", err)
	}
}

// 合法情况：map[string]any 接受 object
type withMap struct {
	Extra map[string]any `msgpack:"extra"`
}

func TestVerifySchemacheckMapAnyOkay(t *testing.T) {
	schema := map[string]any{
		"type":       "object",
		"properties": map[string]any{"extra": map[string]any{"type": "object"}},
	}
	if err := Check(withMap{}, schema); err != nil {
		t.Fatalf("map[string]any 应匹配 object: %v", err)
	}
}

// 合法情况：interface{} 接受任意类型
type withAny struct {
	Data any `msgpack:"data"`
}

func TestVerifySchemacheckAnyOkay(t *testing.T) {
	schema := map[string]any{
		"type":       "object",
		"properties": map[string]any{"data": map[string]any{"type": "string"}},
	}
	if err := Check(withAny{}, schema); err != nil {
		t.Fatalf("interface{} 应接受任意 Schema 类型: %v", err)
	}
}

// 豁免只显式列出才生效 —— 不声明豁免时失败
func TestVerifySchemacheckExemptMustBeExplicit(t *testing.T) {
	// 缺属性 + 多余属性同时存在，未给豁免
	schema := shellSchema()
	delete(schema["properties"].(map[string]any), "work_dir")
	schema["properties"].(map[string]any)["extra"] = map[string]any{"type": "string"}

	err := Check(shellRun{}, schema)
	if err == nil {
		t.Fatal("未豁免时应报错")
	}
	msg := err.Error()
	if !strings.Contains(msg, "work_dir") || !strings.Contains(msg, "extra") {
		t.Fatalf("应同时报缺属性和多余属性: %v", err)
	}

	// 显式豁免后通过
	if err := Check(shellRun{}, schema, Options{
		ExemptFields:     []string{"work_dir"},
		ExemptProperties: []string{"extra"},
	}); err != nil {
		t.Fatalf("显式豁免后应通过: %v", err)
	}
}
