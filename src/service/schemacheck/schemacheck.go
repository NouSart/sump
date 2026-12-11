// Package schemacheck 按反射比对服务名片里的 JSON Schema 与实际解码的载荷结构体。
//
// 目的：名片的 methods[].input/output 是对外承诺，实现真正解码的字段是事实。
// 两者漂移（schema 缺字段、property 拼错、类型不符、required 指空）时在这里尽早报错，
// 而不是等模型按 schema 传参、服务侧解码失败才发现。
//
// 口径（WP-1.2a）：
//   - 结构体每个可导出字段（线上名取 msgpack tag，其次 json tag，最后 Go 字段名）必须出现在
//     Schema 的 properties 里；
//   - properties 里的每个名字必须是结构体的真实字段（防拼错与过期字段）；
//   - 类型兼容：string↔string、整数↔integer、float↔number（number 也接受整数）、
//     bool↔boolean、切片/数组↔array、结构体/map↔object、interface{}↔任意；
//   - required 里的名字必须在 properties 中；
//   - 确实要豁免的字段/property 用 Options 显式列出（不靠猜）。
package schemacheck

import (
	"fmt"
	"reflect"
	"sort"
	"strings"
)

// Options 是显式豁免。
//
// ExemptFields 是**结构体字段的线上名**：该字段不要求出现在 Schema 的 properties 里；
// ExemptProperties 是**Schema property 名**：允许它不来自被解码的结构体
// （例如 handler 从原始 body 另外读取的字段）。
// 豁免必须写在这里，不要用「schema 里没有就不查」的方式静默放过。
type Options struct {
	ExemptFields     []string
	ExemptProperties []string
}

// Check 比对 payload 的结构体字段与 schema 的 properties / required。
// payload 传结构体值或指向结构体的指针均可（只取其类型）；schema 为 method 的
// input/output JSON Schema。opts 至多一个，零值表示无豁免。
func Check(payload any, schema map[string]any, opts ...Options) error {
	var opt Options
	if len(opts) > 0 {
		opt = opts[0]
	}
	if len(opts) > 1 {
		return fmt.Errorf("schemacheck: 只接受一个 Options，收到 %d 个", len(opts))
	}
	t := reflect.TypeOf(payload)
	for t != nil && t.Kind() == reflect.Ptr {
		t = t.Elem()
	}
	if t == nil || t.Kind() != reflect.Struct {
		return fmt.Errorf("schemacheck: payload 必须是结构体（或指向结构体的指针），收到 %T", payload)
	}
	if schema == nil {
		return fmt.Errorf("schemacheck: %s 的 Schema 为空", t.Name())
	}

	props, err := properties(schema)
	if err != nil {
		return fmt.Errorf("schemacheck: %s: %w", t.Name(), err)
	}

	fields := structFields(t)
	exemptField, exemptProp := stringSet(opt.ExemptFields), stringSet(opt.ExemptProperties)

	var problems []string

	// 结构体字段 → Schema：每个可导出字段都必须在 properties 里，且类型兼容。
	for _, name := range sortedKeys(fields) {
		if exemptField[name] {
			continue
		}
		prop, ok := props[name]
		if !ok {
			problems = append(problems, fmt.Sprintf("字段 %q 在 Schema properties 里缺失", name))
			continue
		}
		if reason := typeProblem(fields[name], prop); reason != "" {
			problems = append(problems, fmt.Sprintf("字段 %q 类型不兼容：%s", name, reason))
		}
	}

	// Schema → 结构体：property 必须是真实字段（防拼错与过期字段）。
	for _, name := range sortedKeys(props) {
		if exemptProp[name] {
			continue
		}
		if _, ok := fields[name]; !ok {
			problems = append(problems, fmt.Sprintf("Schema property %q 不是 %s 的字段（拼错或已过期）", name, t.Name()))
		}
	}

	// required 必须指向存在的 property。
	if raw, ok := schema["required"]; ok {
		for _, name := range stringList(raw) {
			if _, ok := props[name]; !ok {
				problems = append(problems, fmt.Sprintf("required 里的 %q 不在 properties 中", name))
			}
		}
	}

	if len(problems) > 0 {
		return fmt.Errorf("%s 的 Schema 与载荷结构体不一致：\n- %s", t.Name(), strings.Join(problems, "\n- "))
	}
	return nil
}

func properties(schema map[string]any) (map[string]any, error) {
	raw, ok := schema["properties"]
	if !ok || raw == nil {
		return map[string]any{}, nil
	}
	props, ok := raw.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("properties 不是对象（%T）", raw)
	}
	return props, nil
}

// structFields 返回「线上名 → 字段类型」；只取可导出字段，跳过 msgpack:"-"。
func structFields(t reflect.Type) map[string]reflect.Type {
	out := make(map[string]reflect.Type, t.NumField())
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		if f.PkgPath != "" { // 未导出
			continue
		}
		name := wireName(f)
		if name == "" {
			continue
		}
		out[name] = f.Type
	}
	return out
}

// wireName 取线上字段名：msgpack tag 优先（与默认线协议一致），其次 json tag，最后 Go 字段名。
func wireName(f reflect.StructField) string {
	for _, tag := range []string{f.Tag.Get("msgpack"), f.Tag.Get("json")} {
		if tag == "" {
			continue
		}
		name := strings.Split(tag, ",")[0]
		if name == "-" {
			return ""
		}
		if name != "" {
			return name
		}
	}
	return f.Name
}

// typeProblem 判断 Go 字段类型与 property Schema 的 type 是否兼容；空串表示兼容。
func typeProblem(field reflect.Type, prop any) string {
	schema, ok := prop.(map[string]any)
	if !ok {
		return fmt.Sprintf("property Schema 不是对象（%T）", prop)
	}
	raw, ok := schema["type"]
	if !ok || raw == nil {
		return "" // 未声明类型：不额外收紧
	}
	wanted := stringList(raw)
	if len(wanted) == 0 {
		return ""
	}
	for _, typ := range wanted {
		if typeMatches(field, typ) {
			return ""
		}
	}
	return fmt.Sprintf("Schema 声明 %s，Go 字段是 %s", strings.Join(wanted, "|"), kindName(field))
}

func typeMatches(field reflect.Type, schemaType string) bool {
	for field.Kind() == reflect.Ptr {
		field = field.Elem()
	}
	if field.Kind() == reflect.Interface {
		return true // interface{} / any 可承接任意类型
	}
	switch schemaType {
	case "string":
		return field.Kind() == reflect.String
	case "integer":
		return isInteger(field.Kind())
	case "number":
		return isInteger(field.Kind()) || field.Kind() == reflect.Float32 || field.Kind() == reflect.Float64
	case "boolean":
		return field.Kind() == reflect.Bool
	case "array":
		return field.Kind() == reflect.Slice || field.Kind() == reflect.Array
	case "object":
		return field.Kind() == reflect.Struct || field.Kind() == reflect.Map
	case "null":
		return field.Kind() == reflect.Ptr || field.Kind() == reflect.Interface ||
			field.Kind() == reflect.Slice || field.Kind() == reflect.Map
	case "any":
		return true
	default:
		return true // Schema 用了本助手未涉及的 type：不做错误判定
	}
}

func isInteger(k reflect.Kind) bool {
	switch k {
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return true
	default:
		return false
	}
}

func kindName(t reflect.Type) string {
	for t.Kind() == reflect.Ptr {
		t = t.Elem()
	}
	return t.Kind().String()
}

// stringList 把 []string / []any 统一成 []string（Schema 的 type 与 required 两种形态都接受）。
func stringList(v any) []string {
	switch t := v.(type) {
	case []string:
		return t
	case []any:
		out := make([]string, 0, len(t))
		for _, item := range t {
			if s, ok := item.(string); ok {
				out = append(out, s)
			}
		}
		return out
	case string:
		return []string{t}
	default:
		return nil
	}
}

func stringSet(names []string) map[string]bool {
	out := make(map[string]bool, len(names))
	for _, name := range names {
		out[name] = true
	}
	return out
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
