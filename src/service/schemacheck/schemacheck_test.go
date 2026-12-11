package schemacheck

import (
	"strings"
	"testing"
)

type nested struct {
	Value string `msgpack:"value"`
}

type sample struct {
	Name    string         `msgpack:"name"`
	Count   int64          `msgpack:"count,omitempty"`
	Ratio   float64        `msgpack:"ratio"`
	Enabled bool           `msgpack:"enabled"`
	Tags    []string       `msgpack:"tags"`
	Fixed   [2]string      `msgpack:"fixed"`
	Nested  nested         `msgpack:"nested"`
	Extra   map[string]any `msgpack:"extra"`
	Any     any            `msgpack:"any"`
	Ignored string         `msgpack:"-"`
}

func validSchema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"name":    map[string]any{"type": "string"},
			"count":   map[string]any{"type": "integer"},
			"ratio":   map[string]any{"type": "number"},
			"enabled": map[string]any{"type": "boolean"},
			"tags":    map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
			"fixed":   map[string]any{"type": "array"},
			"nested":  map[string]any{"type": "object"},
			"extra":   map[string]any{"type": "object"},
			"any":     map[string]any{"type": "integer"},
		},
		"required": []any{"name", "count"},
	}
}

func TestCheckAcceptsCompatibleSchema(t *testing.T) {
	if err := Check(sample{}, validSchema()); err != nil {
		t.Fatalf("兼容的 Schema 不应报错: %v", err)
	}
	// 指针载荷取到同一个结构体类型。
	if err := Check(&sample{}, validSchema()); err != nil {
		t.Fatalf("指针载荷不应报错: %v", err)
	}
}

func TestCheckRejectsMissingField(t *testing.T) {
	schema := validSchema()
	delete(schema["properties"].(map[string]any), "ratio")
	err := Check(sample{}, schema)
	if err == nil || !strings.Contains(err.Error(), `字段 "ratio" 在 Schema properties 里缺失`) {
		t.Fatalf("缺字段应报错并指名字段，实际: %v", err)
	}
}

func TestCheckRejectsUnknownProperty(t *testing.T) {
	schema := validSchema()
	schema["properties"].(map[string]any)["typo"] = map[string]any{"type": "string"}
	err := Check(sample{}, schema)
	if err == nil || !strings.Contains(err.Error(), `property "typo"`) {
		t.Fatalf("多余/拼错的 property 应报错，实际: %v", err)
	}
}

func TestCheckRejectsTypeMismatch(t *testing.T) {
	cases := []struct {
		name  string
		field string
		typ   string
	}{
		{"string_vs_integer", "name", "integer"},
		{"integer_vs_string", "count", "string"},
		{"float_vs_string", "ratio", "string"},
		{"bool_vs_string", "enabled", "string"},
		{"slice_vs_object", "tags", "object"},
		{"struct_vs_array", "nested", "array"},
		{"map_vs_string", "extra", "string"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			schema := validSchema()
			schema["properties"].(map[string]any)[tc.field] = map[string]any{"type": tc.typ}
			err := Check(sample{}, schema)
			if err == nil || !strings.Contains(err.Error(), "类型不兼容") || !strings.Contains(err.Error(), tc.field) {
				t.Fatalf("类型不符应报错并指明字段 %q，实际: %v", tc.field, err)
			}
		})
	}
}

func TestCheckAcceptsNumberForInteger(t *testing.T) {
	schema := validSchema()
	schema["properties"].(map[string]any)["count"] = map[string]any{"type": "number"}
	if err := Check(sample{}, schema); err != nil {
		t.Fatalf("number 应接受整数字段: %v", err)
	}
}

func TestCheckRejectsRequiredNotInProperties(t *testing.T) {
	schema := validSchema()
	schema["required"] = []string{"name", "ghost"}
	err := Check(sample{}, schema)
	if err == nil || !strings.Contains(err.Error(), `required 里的 "ghost" 不在 properties 中`) {
		t.Fatalf("required 指空应报错，实际: %v", err)
	}
}

func TestCheckExemptions(t *testing.T) {
	schema := validSchema()
	props := schema["properties"].(map[string]any)
	delete(props, "ratio")                                   // 豁免字段：结构体有、schema 没有
	props["handler_read"] = map[string]any{"type": "string"} // 豁免 property：schema 有、结构体没有
	if err := Check(sample{}, schema); err == nil {
		t.Fatal("未豁免时应该报错")
	}
	if err := Check(sample{}, schema, Options{
		ExemptFields:     []string{"ratio"},
		ExemptProperties: []string{"handler_read"},
	}); err != nil {
		t.Fatalf("显式豁免后不应报错: %v", err)
	}
}

func TestCheckUsesJSONTagWhenMsgpackMissing(t *testing.T) {
	type jsonOnly struct {
		Value string `json:"value,omitempty"`
	}
	schema := map[string]any{
		"type":       "object",
		"properties": map[string]any{"value": map[string]any{"type": "string"}},
	}
	if err := Check(jsonOnly{}, schema); err != nil {
		t.Fatalf("json tag 应作为线上名: %v", err)
	}
}

func TestCheckRejectsNonStructPayload(t *testing.T) {
	if err := Check(42, validSchema()); err == nil || !strings.Contains(err.Error(), "必须是结构体") {
		t.Fatalf("非结构体载荷应报错，实际: %v", err)
	}
}

func TestCheckRejectsBadPropertiesShape(t *testing.T) {
	if err := Check(sample{}, map[string]any{"properties": "nope"}); err == nil || !strings.Contains(err.Error(), "properties 不是对象") {
		t.Fatalf("properties 形状不对应报错，实际: %v", err)
	}
}
