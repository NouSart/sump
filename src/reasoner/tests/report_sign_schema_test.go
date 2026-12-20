package tests

import (
	"testing"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/service/schemacheck"
)

// TestReasonerReportResultSchemaDeclaresOptionalSignatureEnvelope：report_result 的 Input Schema
// 必须声明 PA-01 的可选签名字段（与 AsyncResultPayload 同形），且签名字段不得 required。
func TestReasonerReportResultSchemaDeclaresOptionalSignatureEnvelope(t *testing.T) {
	sc := startStubCenter(t)
	startReasoner(t, sc.URL())
	methods := reasonerMethodSchemas(t, reasonerRegister(t, sc))
	ms, ok := methods["report_result"]
	if !ok {
		t.Fatal("名片里没有 report_result")
	}
	if err := schemacheck.Check(protocol.AsyncResultPayload{}, ms.input); err != nil {
		t.Fatalf("report_result.input 与 AsyncResultPayload 不符: %v", err)
	}
	props, ok := ms.input["properties"].(map[string]any)
	if !ok {
		t.Fatalf("report_result.input 缺少 properties: %#v", ms.input)
	}
	for _, field := range []string{"sig_alg", "signer_key_fp", "sig"} {
		prop, ok := props[field].(map[string]any)
		if !ok || prop["description"] == "" {
			t.Fatalf("report_result.input 签名属性 %q 缺失或没有说明: %#v", field, props)
		}
	}
	if props["sig_alg"].(map[string]any)["type"] != "string" || props["signer_key_fp"].(map[string]any)["type"] != "string" {
		t.Fatalf("sig_alg/signer_key_fp 应为 string: %#v", props)
	}
	required, _ := ms.input["required"].([]any)
	for _, item := range required {
		switch item {
		case "sig_alg", "signer_key_fp", "sig":
			t.Fatalf("签名字段是可选加法字段，不应 required: %v", required)
		}
	}
}
