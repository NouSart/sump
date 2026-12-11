package facade

// context method 的 Schema 一致性测试：实现真正解码的结构体是 protocol.ContextRequest/ContextResponse。

import (
	"testing"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/service/schemacheck"
)

func TestContextMethodSchemaMatchesPayload(t *testing.T) {
	m := contextMethod()
	if err := schemacheck.Check(protocol.ContextRequest{}, m.Input); err != nil {
		t.Fatalf("context.input 与实际载荷不符: %v", err)
	}
	if err := schemacheck.Check(protocol.ContextResponse{}, m.Output); err != nil {
		t.Fatalf("context.output 与实际回执不符: %v", err)
	}
}
