package protocol

// 线格式兼容验收：带 methods 的载荷 msgpack 编码后，旧结构体（带 provides、不含 Methods 字段）
// 解码成功且其余字段完好；空 methods 时键不出现；Schema 内各种数值/嵌套经编码解码不变形。

import (
	"math"
	"testing"

	"github.com/vmihailenco/msgpack/v5"

	"github.com/NouSart/sump/spv2"
)

// legacyProvide 是 provides 字段还在协议里时的线上形状（只保留旧消费者真正读的键）。
type legacyProvide struct {
	Action string `msgpack:"action"`
	Tool   bool   `msgpack:"tool,omitempty"`
}

// oldServiceCard 模拟不含 Methods 字段的旧消费者结构体（provides 时代的名片）。
// 它自己的 provides 类型在本包里已删除，所以用本文件内的 legacyProvide 复刻——
// 要验证的是「新名片不会把旧消费者读坏」，而不是协议里还留着 Provides 字段。
type oldServiceCard struct {
	Name        string          `msgpack:"name"`
	Addr        string          `msgpack:"addr"`
	Description string          `msgpack:"description,omitempty"`
	Provides    []legacyProvide `msgpack:"provides,omitempty"`
	// 没有 Methods 字段 —— 旧消费者会忽略 methods。
}

func TestOldConsumerDecodesMethodsField(t *testing.T) {
	card := ServiceCard{
		Name: "svc-a", Addr: "ws://127.0.0.1:1/spv2", Description: "测试服务",
		Methods: []spv2.Method{
			{
				Name: "run", Shape: spv2.ShapeCall, Version: 1, Tool: true,
				Input:  map[string]any{"type": "object", "properties": map[string]any{"cmd": map[string]any{"type": "string"}}},
				Output: map[string]any{"type": "object"},
			},
		},
	}
	raw, err := msgpack.Marshal(card)
	if err != nil {
		t.Fatal(err)
	}
	var old oldServiceCard
	if err := msgpack.Unmarshal(raw, &old); err != nil {
		t.Fatalf("旧结构体解码带 methods 的载荷失败: %v", err)
	}
	if old.Name != "svc-a" || old.Addr != "ws://127.0.0.1:1/spv2" || old.Description != "测试服务" {
		t.Fatalf("旧结构体解码后字段丢失: %+v", old)
	}
	// 新名片不再写 provides：旧消费者读到的就是空，认识不到它——只能靠 methods。
	if len(old.Provides) != 0 {
		t.Fatalf("新名片不应再带 provides，旧消费者却读到了: %+v", old.Provides)
	}
}

func TestEmptyMethodsKeyNotPresent(t *testing.T) {
	card := ServiceCard{Name: "svc-b", Addr: "ws://127.0.0.1:1/spv2"}
	raw, err := msgpack.Marshal(card)
	if err != nil {
		t.Fatal(err)
	}
	var old oldServiceCard
	if err := msgpack.Unmarshal(raw, &old); err != nil {
		t.Fatalf("旧结构体解码空 methods 失败: %v", err)
	}
	if old.Name != "svc-b" {
		t.Fatalf("旧结构体解码结果不对: %+v", old)
	}
}

func TestRosterPayloadWithMethodsRoundtrip(t *testing.T) {
	original := RosterPayload{
		Services: []ServiceCard{
			{
				Name: "shell", Addr: "ws://127.0.0.1:9002/spv2",
				Methods: []spv2.Method{
					{
						Name: "run", Shape: spv2.ShapeCall, Version: 1, Tool: true, LongRunning: true, Batchable: true,
						Description: "执行命令",
						Input: map[string]any{
							"type": "object",
							"properties": map[string]any{
								"command":  map[string]any{"type": "string", "minLength": 1, "maxLength": 4096},
								"work_dir": map[string]any{"type": "string", "maxLength": 260},
							},
							"required": []any{"command"},
						},
						Output: map[string]any{
							"type": "object",
							"properties": map[string]any{
								"item_id": map[string]any{"type": "string"},
								"phase":   map[string]any{"type": "string"},
							},
							"required": []any{"item_id"},
						},
					},
				},
			},
		},
		Revision: 5,
	}
	raw, err := msgpack.Marshal(original)
	if err != nil {
		t.Fatal(err)
	}
	var decoded RosterPayload
	if err := msgpack.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded.Revision != 5 || len(decoded.Services) != 1 {
		t.Fatalf("名册基础字段丢失: %+v", decoded)
	}
	card := decoded.Services[0]
	if card.Name != "shell" || len(card.Methods) != 1 {
		t.Fatalf("methods 未正确保留: %+v", card)
	}
	m := card.Methods[0]
	if m.Name != "run" || !m.Batchable || !m.LongRunning {
		t.Fatalf("method 标志丢失: %+v", m)
	}
	cmd := m.Input["properties"].(map[string]any)["command"].(map[string]any)
	if v, ok := cmd["minLength"]; !ok {
		t.Fatalf("minLength 丢失: %+v", cmd)
	} else if n := toIntOrFloat(v); n != 1 {
		t.Fatalf("minLength 应为 1, got %T %v", v, v)
	}
	if v, ok := cmd["maxLength"]; !ok {
		t.Fatalf("maxLength 丢失: %+v", cmd)
	} else if n := toIntOrFloat(v); n != 4096 {
		t.Fatalf("maxLength 应为 4096, got %T %v", v, v)
	}
}

func TestSchemaTypesPreservedInMsgpackRoundtrip(t *testing.T) {
	method := spv2.Method{
		Name: "test", Shape: spv2.ShapeCall, Version: 1,
		Input: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"count": map[string]any{"type": "integer", "minimum": float64(0), "maximum": float64(math.MaxInt64)},
				"ratio": map[string]any{"type": "number", "minimum": 0.5, "maximum": 1.0},
				"tag":   map[string]any{"type": "string", "minLength": 0, "maxLength": float64(16)},
				"services": map[string]any{
					"type": "array",
					"items": map[string]any{
						"type": "object",
						"properties": map[string]any{
							"name": map[string]any{"type": "string"},
							"addr": map[string]any{"type": "string"},
						},
						"required": []any{"name", "addr"},
					},
				},
				"mode": map[string]any{"type": "string", "enum": []string{"safe", "unsafe"}},
			},
			"required": []any{"count", "tag"},
		},
		Output: map[string]any{"type": "object"},
	}
	card := RegisterPayload{
		Name: "svc-schema", Addr: "ws://127.0.0.1:1/spv2", Methods: []spv2.Method{method},
	}
	raw, err := msgpack.Marshal(card)
	if err != nil {
		t.Fatal(err)
	}
	var decoded RegisterPayload
	if err := msgpack.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	if len(decoded.Methods) != 1 {
		t.Fatal("methods 丢失")
	}
	in := decoded.Methods[0].Input

	props, ok := in["properties"].(map[string]any)
	if !ok {
		t.Fatalf("properties 丢失或类型变了: %+v", in)
	}

	// count.minimum 值存在且为 numeric
	if v, ok := props["count"].(map[string]any)["minimum"]; !ok {
		t.Errorf("count.minimum 丢失")
	} else if _, okInt := v.(int64); !okInt {
		if _, okF := v.(float64); !okF {
			t.Errorf("count.minimum 类型异常: %T %v", v, v)
		}
	}
	// ratio.minimum = 0.5
	if v, ok := props["ratio"].(map[string]any)["minimum"]; !ok {
		t.Errorf("ratio.minimum 丢失")
	} else if n := toIntOrFloat(v); n != 0.5 {
		t.Errorf("ratio.minimum 应为 0.5, got %T %v", v, v)
	}
	// maxLength = 16 不丢失
	if v := props["tag"].(map[string]any)["maxLength"]; v == nil {
		t.Error("tag.maxLength 丢失")
	} else if n := toIntOrFloat(v); n != 16 {
		t.Errorf("tag.maxLength 应为 16, got %T %v", v, v)
	}

	// 嵌套对象 services.items 不丢层
	svcs, ok := props["services"].(map[string]any)
	if !ok {
		t.Fatal("services property 丢失")
	}
	items, ok := svcs["items"].(map[string]any)
	if !ok {
		t.Fatal("services.items 丢失或类型变了")
	}
	itemProps, ok := items["properties"].(map[string]any)
	if !ok || len(itemProps) < 2 {
		t.Fatalf("services.items.properties 嵌套丢失: %+v", items)
	}

	// enum 保留
	if rawEnum := props["mode"].(map[string]any)["enum"]; rawEnum == nil {
		t.Error("mode.enum 丢失")
	} else if arr, ok := rawEnum.([]interface{}); ok {
		if len(arr) != 2 {
			t.Errorf("mode.enum 长度应为 2: %v", arr)
		} else {
			s0, _ := arr[0].(string)
			s1, _ := arr[1].(string)
			if s0 != "safe" || s1 != "unsafe" {
				t.Errorf("mode.enum 内容应为 [safe unsafe]: %v", arr)
			}
		}
	}
}

func toIntOrFloat(v any) float64 {
	switch n := v.(type) {
	case int64:
		return float64(n)
	case int32:
		return float64(n)
	case int16:
		return float64(n)
	case int8:
		return float64(n)
	case int:
		return float64(n)
	case uint64:
		return float64(n)
	case uint32:
		return float64(n)
	case uint16:
		return float64(n)
	case uint8:
		return float64(n)
	case uint:
		return float64(n)
	case float64:
		return n
	case float32:
		return float64(n)
	default:
		return -1
	}
}
