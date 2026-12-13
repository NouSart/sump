package spv2

import (
	"testing"

	"github.com/vmihailenco/msgpack/v5"
)

func testCard() Card {
	return Card{
		Protocol: ProtocolVersion, Name: "svc", Actor: ServiceRef("svc"), Version: "0.1.0",
		Methods:       []Method{{Name: "echo", Shape: ShapeCall, Input: map[string]any{"type": "object"}}},
		Limits:        Limits{MaxBody: 1024, MaxStream: 4},
		Observability: Observability{Health: true, Metrics: true},
	}
}

func TestCardValidate(t *testing.T) {
	c := testCard()
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
	if _, ok := c.Method("echo"); !ok {
		t.Fatal("method missing")
	}
	dup := testCard()
	dup.Methods = append(dup.Methods, dup.Methods[0])
	if err := dup.Validate(); err == nil {
		t.Fatal("duplicate method must fail")
	}
	bad := testCard()
	bad.Methods[0].Tool = true
	bad.Methods[0].Input = nil
	if err := bad.Validate(); err == nil {
		t.Fatal("tool without input must fail")
	}
}

// TestMethodBatchableWireKeys 锁住 batchable 的线上键名（msgpack 与 JSON 一致）：
// 它是跨语言契约的一部分，缺标签会退回 Go 字段名 Batchable。
func TestMethodBatchableWireKeys(t *testing.T) {
	m := Method{Name: "run", Batchable: true}
	raw, err := msgpack.Marshal(m)
	if err != nil {
		t.Fatalf("msgpack.Marshal: %v", err)
	}
	var flat map[string]any
	if err := msgpack.Unmarshal(raw, &flat); err != nil {
		t.Fatalf("msgpack.Unmarshal: %v", err)
	}
	if got, ok := flat["batchable"]; !ok || got != true {
		t.Fatalf("线上 batchable = %#v（present=%v），want true", got, ok)
	}
	if _, ok := flat["Batchable"]; ok {
		t.Fatal("线上出现 Go 字段名 Batchable：缺 msgpack 标签")
	}
}
