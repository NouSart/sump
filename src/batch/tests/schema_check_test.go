package tests

// 名片 Schema 一致性：batch 每个 handler 实际解码 / 回复的载荷结构体字段，
// 都必须出现在对应 method 的 Input / Output properties 里（schemacheck 反射比对）。
// 五个动作都是工具 method，没有需要豁免的字段。

import (
	"context"
	"testing"
	"time"

	"github.com/NouSart/sump/batch/payloads"
	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/service/schemacheck"
	"github.com/NouSart/sump/spv2"
)

func helloBatchCard(t *testing.T, f *fixture) spv2.Card {
	t.Helper()
	// strict：以已登记身份取卡（Hello 的 actor 必须等于连接身份）。
	c := f.center.dialAs(t, "probe-schema", f.batch.WsURL())
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	card, err := c.Hello(ctx, spv2.ServiceRef("probe-schema"), spv2.ServiceRef("batch"))
	if err != nil {
		t.Fatalf("hello 取卡失败: %v", err)
	}
	return card
}

func TestBatchMethodSchemasMatchPayloads(t *testing.T) {
	f := startFixture(t, nil)
	card := helloBatchCard(t, f)

	cases := []struct {
		name    string
		payload any
		result  any
	}{
		{"run", payloads.BatchRunPayload{}, payloads.BatchRunResult{}},
		{"status", payloads.BatchStatusPayload{}, payloads.BatchStatusResult{}},
		{"result", payloads.BatchResultPayload{}, payloads.BatchResultResult{}},
		{"list", payloads.BatchListPayload{}, payloads.BatchListResult{}},
		{"control", payloads.BatchControlPayload{}, payloads.BatchControlResult{}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m, ok := card.Method(tc.name)
			if !ok {
				t.Fatalf("服务卡里没有 method %q", tc.name)
			}
			if err := schemacheck.Check(tc.payload, m.Input); err != nil {
				t.Fatalf("%s.input 与实际载荷不符: %v", tc.name, err)
			}
			if err := schemacheck.Check(tc.result, m.Output); err != nil {
				t.Fatalf("%s.output 与实际回执不符: %v", tc.name, err)
			}
			if protocol.SchemaDescription(m.Input) == "" || protocol.SchemaDescription(m.Output) == "" {
				t.Fatalf("%s 的 Input/Output 应保留声明散文（Schema 顶层 description）: input=%q output=%q",
					tc.name, protocol.SchemaDescription(m.Input), protocol.SchemaDescription(m.Output))
			}
		})
	}
}
