package reportsig_test

import (
	"bytes"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"reflect"
	"testing"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/protocol/reportsig"
	"github.com/vmihailenco/msgpack/v5"
)

func fixtureSeed() []byte {
	seed := make([]byte, ed25519.SeedSize)
	for i := range seed {
		seed[i] = byte(i)
	}
	return seed
}

func fixtureEnvelope(t *testing.T) (reportsig.Envelope, reportsig.RawFields) {
	t.Helper()
	raw := reportsig.RawFields{
		Work:          " work-raw ",
		CallID:        "call-0001",
		SourceService: "shell",
		ReportID:      "report-0001",
		ReportSeq:     1,
		RemoteItemID:  " item-1 ",
		RawPhase:      " Rejected ",
		Final:         true,
		Text:          "原始正文 🚀\n第二行",
		Data:          []byte{0x82, 0xa1, 0x7a, 0x92, 0x01, 0xc3, 0xa1, 0x61, 0xc4, 0x02, 0x00, 0xff},
	}
	env, err := reportsig.Sign(raw, reportsig.RoleOwnerTool, fixtureSeed())
	if err != nil {
		t.Fatalf("签发夹具失败: %v", err)
	}
	return env, raw
}

func fullAsyncPayload(env reportsig.Envelope, raw reportsig.RawFields) protocol.AsyncResultPayload {
	return protocol.AsyncResultPayload{
		ItemID:      "item-1",
		Phase:       "done",
		Text:        raw.Text,
		Data:        append([]byte(nil), raw.Data...),
		Final:       true,
		ReportID:    raw.ReportID,
		ReportSeq:   int(raw.ReportSeq),
		SigAlg:      env.SigAlg,
		SignerKeyFP: env.SignerKeyFP,
		Sig:         append([]byte(nil), env.Sig...),
	}
}

func asyncEnvelope(p protocol.AsyncResultPayload) reportsig.Envelope {
	return reportsig.Envelope{SigAlg: p.SigAlg, SignerKeyFP: p.SignerKeyFP, Sig: p.Sig}
}

func fullStorePayload(env reportsig.Envelope, raw reportsig.RawFields) protocol.StorePayload {
	return protocol.StorePayload{
		ConversationID: "conv-1",
		Work:           "work-1",
		Boss:           "portal",
		Role:           "tool",
		Content:        raw.Text,
		Kind:           "tool_result",
		Meta:           `{"tool":"shell"}`,
		Seq:            7,
		TaskID:         "task-1",
		ClientItemID:   "report:shell:report-0001",
		Visibility:     "work",
		Report: &protocol.StoreReport{
			SourceService: raw.SourceService,
			ReportID:      raw.ReportID,
			ReportSeq:     raw.ReportSeq,
			CallID:        raw.CallID,
			Phase:         raw.RawPhase,
			Final:         raw.Final,
			Data:          append([]byte(nil), raw.Data...),
			RemoteItemID:  raw.RemoteItemID,
		},
		Wake: false,
		ReportSig: &protocol.ReportSignature{
			SigAlg:      env.SigAlg,
			SignerKeyFP: env.SignerKeyFP,
			Sig:         append([]byte(nil), env.Sig...),
		},
	}
}

func TestAsyncResultPayloadSignatureRoundTrip(t *testing.T) {
	env, raw := fixtureEnvelope(t)
	orig := fullAsyncPayload(env, raw)
	wire, err := msgpack.Marshal(orig)
	if err != nil {
		t.Fatalf("msgpack 编码失败: %v", err)
	}
	var fromMsg protocol.AsyncResultPayload
	if err := msgpack.Unmarshal(wire, &fromMsg); err != nil {
		t.Fatalf("msgpack 解码失败: %v", err)
	}
	if !reflect.DeepEqual(orig, fromMsg) {
		t.Fatalf("msgpack 往返不一致:\n原始 %+v\n解码 %+v", orig, fromMsg)
	}
	var wireMap map[string]any
	if err := msgpack.Unmarshal(wire, &wireMap); err != nil {
		t.Fatalf("msgpack 解码为 map 失败: %v", err)
	}
	for _, key := range []string{"sig_alg", "signer_key_fp", "sig"} {
		if _, ok := wireMap[key]; !ok {
			t.Fatalf("msgpack 线上缺少签名字段键 %q，实际键 %v", key, reflect.ValueOf(wireMap).MapKeys())
		}
	}
	wireSig, ok := wireMap["sig"].([]byte)
	if !ok || len(wireSig) != ed25519.SignatureSize || !bytes.Equal(wireSig, env.Sig) {
		t.Fatalf("msgpack sig 应为 64 原始字节，实际类型 %T 长度 %d", wireMap["sig"], len(wireSig))
	}

	jsonWire, err := json.Marshal(orig)
	if err != nil {
		t.Fatalf("JSON 编码失败: %v", err)
	}
	var fromJSON protocol.AsyncResultPayload
	if err := json.Unmarshal(jsonWire, &fromJSON); err != nil {
		t.Fatalf("JSON 解码失败: %v", err)
	}
	if !reflect.DeepEqual(orig, fromJSON) {
		t.Fatalf("JSON 往返不一致:\n原始 %+v\n解码 %+v", orig, fromJSON)
	}
	var jsonMap map[string]any
	if err := json.Unmarshal(jsonWire, &jsonMap); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"sig_alg", "signer_key_fp", "sig"} {
		if _, ok := jsonMap[key]; !ok {
			t.Fatalf("JSON 线上缺少签名字段键 %q，实际键 %v", key, reflect.ValueOf(jsonMap).MapKeys())
		}
	}
	for _, key := range []string{"SigAlg", "SignerKeyFP", "Sig"} {
		if _, ok := jsonMap[key]; ok {
			t.Fatalf("JSON 签名字段不得使用 Go 字段名 %q", key)
		}
	}
	if jsonMap["sig_alg"] != env.SigAlg || jsonMap["signer_key_fp"] != env.SignerKeyFP {
		t.Fatalf("JSON alg/fp 值与信封不一致: %v %v", jsonMap["sig_alg"], jsonMap["signer_key_fp"])
	}
	sigBytes, err := base64.StdEncoding.DecodeString(jsonMap["sig"].(string))
	if err != nil || !bytes.Equal(sigBytes, env.Sig) {
		t.Fatalf("JSON sig 应可解回 64 原始字节: err=%v len=%d", err, len(sigBytes))
	}
	if err := reportsig.Verify(mustPublicKey(t, fixtureSeed()), raw, reportsig.RoleOwnerTool, asyncEnvelope(fromMsg)); err != nil {
		t.Fatalf("往返后信封应可验签: %v", err)
	}
}

func mustPublicKey(t *testing.T, seed []byte) ed25519.PublicKey {
	t.Helper()
	return ed25519.NewKeyFromSeed(seed).Public().(ed25519.PublicKey)
}

func TestAsyncResultPayloadMissingSignatureKeepsOldWireShape(t *testing.T) {
	plain := protocol.AsyncResultPayload{
		ItemID: "item-legacy",
		Phase:  "done",
		Text:   "旧调用方不带签名",
		Data:   []byte{0x01},
		Final:  true,
	}
	wire, err := msgpack.Marshal(plain)
	if err != nil {
		t.Fatal(err)
	}
	var wireMap map[string]any
	if err := msgpack.Unmarshal(wire, &wireMap); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"sig_alg", "signer_key_fp", "sig"} {
		if _, ok := wireMap[key]; ok {
			t.Fatalf("缺省签名时不得编码键 %q（旧线上形状不变）", key)
		}
	}
	var fromMsg protocol.AsyncResultPayload
	if err := msgpack.Unmarshal(wire, &fromMsg); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(plain, fromMsg) {
		t.Fatalf("缺省 msgpack 往返不一致:\n%+v\n%+v", plain, fromMsg)
	}
	if !asyncEnvelope(fromMsg).IsMissing() {
		t.Fatalf("缺省字段应判定为全部缺失")
	}
	jsonWire, err := json.Marshal(plain)
	if err != nil {
		t.Fatal(err)
	}
	var jsonMap map[string]any
	if err := json.Unmarshal(jsonWire, &jsonMap); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"sig_alg", "signer_key_fp", "sig"} {
		if _, ok := jsonMap[key]; ok {
			t.Fatalf("缺省签名时 JSON 不得编码键 %q", key)
		}
	}
	var fromJSON protocol.AsyncResultPayload
	if err := json.Unmarshal(jsonWire, &fromJSON); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(plain, fromJSON) {
		t.Fatalf("缺省 JSON 往返不一致:\n%+v\n%+v", plain, fromJSON)
	}
	if !asyncEnvelope(fromJSON).IsMissing() {
		t.Fatalf("JSON 缺省字段应判定为全部缺失")
	}

	legacyWire, err := msgpack.Marshal(map[string]any{
		"item_id": "legacy-item",
		"phase":   "done",
		"text":    "旧帧",
		"final":   true,
	})
	if err != nil {
		t.Fatal(err)
	}
	var legacyDecoded protocol.AsyncResultPayload
	if err := msgpack.Unmarshal(legacyWire, &legacyDecoded); err != nil {
		t.Fatalf("旧帧解码失败: %v", err)
	}
	if legacyDecoded.ItemID != "legacy-item" || legacyDecoded.Phase != "done" || legacyDecoded.Text != "旧帧" || !legacyDecoded.Final {
		t.Fatalf("旧帧字段解码错误: %+v", legacyDecoded)
	}
	if !asyncEnvelope(legacyDecoded).IsMissing() {
		t.Fatalf("旧帧缺省签名字段应全空")
	}
}

type legacyAsyncResultPayload struct {
	ItemID    string             `msgpack:"item_id"`
	Phase     string             `msgpack:"phase"`
	Text      string             `msgpack:"text,omitempty"`
	Data      msgpack.RawMessage `msgpack:"data,omitempty"`
	Final     bool               `msgpack:"final,omitempty"`
	ReportID  string             `msgpack:"report_id,omitempty"`
	ReportSeq int                `msgpack:"report_seq,omitempty"`
}

func TestOldDecoderIgnoresNewSignatureFields(t *testing.T) {
	env, raw := fixtureEnvelope(t)
	orig := fullAsyncPayload(env, raw)
	wire, err := msgpack.Marshal(orig)
	if err != nil {
		t.Fatal(err)
	}
	var old legacyAsyncResultPayload
	if err := msgpack.Unmarshal(wire, &old); err != nil {
		t.Fatalf("旧解码器不得因未知签名字段报错: %v", err)
	}
	want := legacyAsyncResultPayload{
		ItemID: orig.ItemID, Phase: orig.Phase, Text: orig.Text, Data: orig.Data,
		Final: orig.Final, ReportID: orig.ReportID, ReportSeq: orig.ReportSeq,
	}
	if !reflect.DeepEqual(old, want) {
		t.Fatalf("旧解码器结果不符:\n得到 %+v\n期望 %+v", old, want)
	}
	jsonWire, err := json.Marshal(orig)
	if err != nil {
		t.Fatal(err)
	}
	var oldJSON struct {
		ItemID    string
		Phase     string
		Text      string
		Data      msgpack.RawMessage
		Final     bool
		ReportID  string `json:"report_id"`
		ReportSeq int    `json:"report_seq"`
	}
	if err := json.Unmarshal(jsonWire, &oldJSON); err != nil {
		t.Fatalf("旧 JSON 解码器不得因未知签名字段报错: %v", err)
	}
	if oldJSON.ItemID != orig.ItemID || oldJSON.Phase != orig.Phase || oldJSON.Text != orig.Text || oldJSON.Final != orig.Final || oldJSON.ReportID != orig.ReportID || oldJSON.ReportSeq != orig.ReportSeq || !bytes.Equal(oldJSON.Data, orig.Data) {
		t.Fatalf("旧 JSON 解码器结果不符: %+v", oldJSON)
	}
}

func TestAsyncResultPayloadIgnoresUnknownFields(t *testing.T) {
	env, raw := fixtureEnvelope(t)
	known := fullAsyncPayload(env, raw)
	wire, err := msgpack.Marshal(known)
	if err != nil {
		t.Fatal(err)
	}
	var wireMap map[string]any
	if err := msgpack.Unmarshal(wire, &wireMap); err != nil {
		t.Fatal(err)
	}
	wireMap["data"] = msgpack.RawMessage(append([]byte(nil), known.Data...))
	wireMap["future_field"] = "ignored"
	wireMap["future_extension"] = map[string]any{"nested": []any{1, "x"}}
	wire, err = msgpack.Marshal(wireMap)
	if err != nil {
		t.Fatal(err)
	}
	var fromMsg protocol.AsyncResultPayload
	if err := msgpack.Unmarshal(wire, &fromMsg); err != nil {
		t.Fatalf("msgpack 未知字段应被忽略: %v", err)
	}
	if !reflect.DeepEqual(known, fromMsg) {
		t.Fatalf("带未知字段的 msgpack 解码结果不符:\n期望 %+v\n得到 %+v", known, fromMsg)
	}

	jsonWire, err := json.Marshal(known)
	if err != nil {
		t.Fatal(err)
	}
	var jsonMap map[string]any
	if err := json.Unmarshal(jsonWire, &jsonMap); err != nil {
		t.Fatal(err)
	}
	jsonMap["future_field"] = 42
	jsonMap["future_extension"] = []string{"x"}
	jsonWire, err = json.Marshal(jsonMap)
	if err != nil {
		t.Fatal(err)
	}
	var fromJSON protocol.AsyncResultPayload
	if err := json.Unmarshal(jsonWire, &fromJSON); err != nil {
		t.Fatalf("JSON 未知字段应被忽略: %v", err)
	}
	if !reflect.DeepEqual(known, fromJSON) {
		t.Fatalf("带未知字段的 JSON 解码结果不符:\n期望 %+v\n得到 %+v", known, fromJSON)
	}
}

func TestAsyncResultPayloadMalformedSignatureCombinations(t *testing.T) {
	env, raw := fixtureEnvelope(t)
	base := fullAsyncPayload(env, raw)
	cases := []struct {
		name    string
		mutate  func(*protocol.AsyncResultPayload)
		missing bool
		shapeOK bool
	}{
		{"complete", func(p *protocol.AsyncResultPayload) {}, false, true},
		{"all_missing", func(p *protocol.AsyncResultPayload) {
			p.SigAlg, p.SignerKeyFP, p.Sig = "", "", nil
		}, true, false},
		{"all_empty_non_nil", func(p *protocol.AsyncResultPayload) {
			p.SigAlg, p.SignerKeyFP, p.Sig = "", "", []byte{}
		}, true, false},
		{"alg_only", func(p *protocol.AsyncResultPayload) { p.SignerKeyFP, p.Sig = "", nil }, false, false},
		{"fp_only", func(p *protocol.AsyncResultPayload) { p.SigAlg, p.Sig = "", nil }, false, false},
		{"sig_only", func(p *protocol.AsyncResultPayload) { p.SigAlg, p.SignerKeyFP = "", "" }, false, false},
		{"alg_fp_missing_sig", func(p *protocol.AsyncResultPayload) { p.Sig = nil }, false, false},
		{"alg_sig_missing_fp", func(p *protocol.AsyncResultPayload) { p.SignerKeyFP = "" }, false, false},
		{"fp_sig_missing_alg", func(p *protocol.AsyncResultPayload) { p.SigAlg = "" }, false, false},
		{"alg_unsupported", func(p *protocol.AsyncResultPayload) { p.SigAlg = "EdDSA" }, false, false},
		{"alg_rsa", func(p *protocol.AsyncResultPayload) { p.SigAlg = "rsa" }, false, false},
		{"fp_uppercase", func(p *protocol.AsyncResultPayload) { p.SignerKeyFP = string(bytes.ToUpper([]byte(p.SignerKeyFP))) }, false, false},
		{"fp_short", func(p *protocol.AsyncResultPayload) { p.SignerKeyFP = p.SignerKeyFP[:63] }, false, false},
		{"fp_non_hex", func(p *protocol.AsyncResultPayload) { p.SignerKeyFP = string(bytes.Repeat([]byte("g"), 64)) }, false, false},
		{"sig_63_bytes", func(p *protocol.AsyncResultPayload) { p.Sig = append([]byte(nil), p.Sig[:63]...) }, false, false},
		{"sig_65_bytes", func(p *protocol.AsyncResultPayload) { p.Sig = append(append([]byte(nil), p.Sig...), 0) }, false, false},
		{"sig_flipped_bit_still_well_formed", func(p *protocol.AsyncResultPayload) {
			p.Sig = append([]byte(nil), p.Sig...)
			p.Sig[0] ^= 0x80
		}, false, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := base
			p.Data = append([]byte(nil), base.Data...)
			p.Sig = append([]byte(nil), base.Sig...)
			tc.mutate(&p)
			wire, err := msgpack.Marshal(p)
			if err != nil {
				t.Fatalf("msgpack 编码失败: %v", err)
			}
			var msgBack protocol.AsyncResultPayload
			if err := msgpack.Unmarshal(wire, &msgBack); err != nil {
				t.Fatalf("msgpack 解码失败: %v", err)
			}
			jsonWire, err := json.Marshal(p)
			if err != nil {
				t.Fatalf("JSON 编码失败: %v", err)
			}
			var jsonBack protocol.AsyncResultPayload
			if err := json.Unmarshal(jsonWire, &jsonBack); err != nil {
				t.Fatalf("JSON 解码失败: %v", err)
			}
			for label, got := range map[string]protocol.AsyncResultPayload{"msgpack": msgBack, "json": jsonBack} {
				env := asyncEnvelope(got)
				if env.IsMissing() != tc.missing {
					t.Fatalf("%s 往返后 IsMissing=%v，期望 %v", label, env.IsMissing(), tc.missing)
				}
				if (env.ValidateShape() == nil) != tc.shapeOK {
					t.Fatalf("%s 往返后 ValidateShape ok=%v，期望 %v", label, env.ValidateShape() == nil, tc.shapeOK)
				}
			}
			if tc.shapeOK && tc.name == "complete" {
				if err := reportsig.Verify(mustPublicKey(t, fixtureSeed()), raw, reportsig.RoleOwnerTool, asyncEnvelope(msgBack)); err != nil {
					t.Fatalf("完整信封往返后应验签通过: %v", err)
				}
			}
		})
	}
}

func TestStorePayloadReportSigRoundTrip(t *testing.T) {
	env, raw := fixtureEnvelope(t)
	orig := fullStorePayload(env, raw)
	wire, err := msgpack.Marshal(orig)
	if err != nil {
		t.Fatalf("StorePayload msgpack 编码失败: %v", err)
	}
	var fromMsg protocol.StorePayload
	if err := msgpack.Unmarshal(wire, &fromMsg); err != nil {
		t.Fatalf("StorePayload msgpack 解码失败: %v", err)
	}
	if !reflect.DeepEqual(orig, fromMsg) {
		t.Fatalf("StorePayload msgpack 往返不一致:\n原始 %+v\n解码 %+v", orig, fromMsg)
	}
	var wireMap map[string]any
	if err := msgpack.Unmarshal(wire, &wireMap); err != nil {
		t.Fatal(err)
	}
	reportSigMap, ok := wireMap["report_sig"].(map[string]any)
	if !ok {
		t.Fatalf("msgpack 线上 report_sig 应为嵌套 map，实际类型 %T", wireMap["report_sig"])
	}
	for _, key := range []string{"sig_alg", "signer_key_fp", "sig"} {
		if _, ok := reportSigMap[key]; !ok {
			t.Fatalf("msgpack report_sig 缺少键 %q，实际 %v", key, reportSigMap)
		}
	}
	if sigBytes, ok := reportSigMap["sig"].([]byte); !ok || !bytes.Equal(sigBytes, env.Sig) {
		t.Fatalf("msgpack report_sig.sig 应为 64 原始字节")
	}

	jsonWire, err := json.Marshal(orig)
	if err != nil {
		t.Fatalf("StorePayload JSON 编码失败: %v", err)
	}
	var fromJSON protocol.StorePayload
	if err := json.Unmarshal(jsonWire, &fromJSON); err != nil {
		t.Fatalf("StorePayload JSON 解码失败: %v", err)
	}
	if !reflect.DeepEqual(orig, fromJSON) {
		t.Fatalf("StorePayload JSON 往返不一致:\n原始 %+v\n解码 %+v", orig, fromJSON)
	}
	var jsonMap map[string]any
	if err := json.Unmarshal(jsonWire, &jsonMap); err != nil {
		t.Fatal(err)
	}
	jsonSigMap, ok := jsonMap["report_sig"].(map[string]any)
	if !ok {
		t.Fatalf("JSON 线上 report_sig 应为对象，实际类型 %T", jsonMap["report_sig"])
	}
	for _, key := range []string{"sig_alg", "signer_key_fp", "sig"} {
		if _, ok := jsonSigMap[key]; !ok {
			t.Fatalf("JSON report_sig 缺少键 %q，实际 %v", key, jsonSigMap)
		}
	}
	rebuilt := reportsig.Envelope{
		SigAlg:      fromMsg.ReportSig.SigAlg,
		SignerKeyFP: fromMsg.ReportSig.SignerKeyFP,
		Sig:         fromMsg.ReportSig.Sig,
	}
	if err := reportsig.Verify(mustPublicKey(t, fixtureSeed()), raw, reportsig.RoleOwnerTool, rebuilt); err != nil {
		t.Fatalf("StorePayload 往返后信封应可验签: %v", err)
	}
}

func TestStorePayloadDefaultAndOrdinaryStoreReportSig(t *testing.T) {
	plain := protocol.StorePayload{ConversationID: "c-1", Role: "user", Content: "普通消息", Kind: "user", Seq: 1}
	wire, err := msgpack.Marshal(plain)
	if err != nil {
		t.Fatal(err)
	}
	var wireMap map[string]any
	if err := msgpack.Unmarshal(wire, &wireMap); err != nil {
		t.Fatal(err)
	}
	if _, ok := wireMap["report_sig"]; ok {
		t.Fatalf("缺省 report_sig 不得出现在 msgpack 线上")
	}
	var msgBack protocol.StorePayload
	if err := msgpack.Unmarshal(wire, &msgBack); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(plain, msgBack) || msgBack.ReportSig != nil || msgBack.Report != nil {
		t.Fatalf("普通 store msgpack 往返不符: %+v", msgBack)
	}
	jsonWire, err := json.Marshal(plain)
	if err != nil {
		t.Fatal(err)
	}
	var jsonMap map[string]any
	if err := json.Unmarshal(jsonWire, &jsonMap); err != nil {
		t.Fatal(err)
	}
	if _, ok := jsonMap["report_sig"]; ok {
		t.Fatalf("缺省 report_sig 不得出现在 JSON 线上")
	}
	var jsonBack protocol.StorePayload
	if err := json.Unmarshal(jsonWire, &jsonBack); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(plain, jsonBack) || jsonBack.ReportSig != nil {
		t.Fatalf("普通 store JSON 往返不符: %+v", jsonBack)
	}

	env, _ := fixtureEnvelope(t)
	ordinary := protocol.StorePayload{
		ConversationID: "c-1",
		Role:           "tool",
		Content:        "普通 store 误带签名",
		Kind:           "tool_result",
		Report:         nil,
		ReportSig: &protocol.ReportSignature{
			SigAlg:      env.SigAlg,
			SignerKeyFP: env.SignerKeyFP,
			Sig:         append([]byte(nil), env.Sig...),
		},
	}
	wrongWire, err := msgpack.Marshal(ordinary)
	if err != nil {
		t.Fatal(err)
	}
	var wrongBack protocol.StorePayload
	if err := msgpack.Unmarshal(wrongWire, &wrongBack); err != nil {
		t.Fatalf("协议层应保留普通 store 的 report_sig 供入站门禁判定: %v", err)
	}
	if wrongBack.Report != nil || wrongBack.ReportSig == nil || !reflect.DeepEqual(wrongBack.ReportSig, ordinary.ReportSig) {
		t.Fatalf("普通 store 携带的 report_sig 必须在解码后可观察: %+v", wrongBack)
	}
	wrongJSON, err := json.Marshal(ordinary)
	if err != nil {
		t.Fatal(err)
	}
	var wrongJSONBack protocol.StorePayload
	if err := json.Unmarshal(wrongJSON, &wrongJSONBack); err != nil {
		t.Fatal(err)
	}
	if wrongJSONBack.Report != nil || wrongJSONBack.ReportSig == nil || !reflect.DeepEqual(wrongJSONBack.ReportSig, ordinary.ReportSig) {
		t.Fatalf("普通 store JSON 携带的 report_sig 必须在解码后可观察: %+v", wrongJSONBack)
	}
}

func TestStorePayloadReportSigMalformedShapes(t *testing.T) {
	env, raw := fixtureEnvelope(t)
	cases := []struct {
		name    string
		sig     *protocol.ReportSignature
		missing bool
		shapeOK bool
	}{
		{"nil_signature", nil, true, false},
		{"empty_struct", &protocol.ReportSignature{}, true, false},
		{"alg_only", &protocol.ReportSignature{SigAlg: env.SigAlg}, false, false},
		{"fp_only", &protocol.ReportSignature{SignerKeyFP: env.SignerKeyFP}, false, false},
		{"sig_only", &protocol.ReportSignature{Sig: append([]byte(nil), env.Sig...)}, false, false},
		{"alg_fp", &protocol.ReportSignature{SigAlg: env.SigAlg, SignerKeyFP: env.SignerKeyFP}, false, false},
		{"alg_sig", &protocol.ReportSignature{SigAlg: env.SigAlg, Sig: append([]byte(nil), env.Sig...)}, false, false},
		{"fp_sig", &protocol.ReportSignature{SignerKeyFP: env.SignerKeyFP, Sig: append([]byte(nil), env.Sig...)}, false, false},
		{"alg_unsupported", &protocol.ReportSignature{SigAlg: "rsa", SignerKeyFP: env.SignerKeyFP, Sig: append([]byte(nil), env.Sig...)}, false, false},
		{"fp_uppercase", &protocol.ReportSignature{SigAlg: env.SigAlg, SignerKeyFP: string(bytes.ToUpper([]byte(env.SignerKeyFP))), Sig: append([]byte(nil), env.Sig...)}, false, false},
		{"sig_short", &protocol.ReportSignature{SigAlg: env.SigAlg, SignerKeyFP: env.SignerKeyFP, Sig: append([]byte(nil), env.Sig[:63]...)}, false, false},
		{"sig_long", &protocol.ReportSignature{SigAlg: env.SigAlg, SignerKeyFP: env.SignerKeyFP, Sig: append(append([]byte(nil), env.Sig...), 1)}, false, false},
		{"complete", &protocol.ReportSignature{SigAlg: env.SigAlg, SignerKeyFP: env.SignerKeyFP, Sig: append([]byte(nil), env.Sig...)}, false, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := fullStorePayload(env, raw)
			p.ReportSig = tc.sig
			wire, err := msgpack.Marshal(p)
			if err != nil {
				t.Fatalf("msgpack 编码失败: %v", err)
			}
			var fromMsg protocol.StorePayload
			if err := msgpack.Unmarshal(wire, &fromMsg); err != nil {
				t.Fatalf("msgpack 解码失败: %v", err)
			}
			jsonWire, err := json.Marshal(p)
			if err != nil {
				t.Fatalf("JSON 编码失败: %v", err)
			}
			var fromJSON protocol.StorePayload
			if err := json.Unmarshal(jsonWire, &fromJSON); err != nil {
				t.Fatalf("JSON 解码失败: %v", err)
			}
			for label, sig := range map[string]*protocol.ReportSignature{"msgpack": fromMsg.ReportSig, "json": fromJSON.ReportSig} {
				var env reportsig.Envelope
				if sig != nil {
					env = reportsig.Envelope{SigAlg: sig.SigAlg, SignerKeyFP: sig.SignerKeyFP, Sig: sig.Sig}
				}
				if env.IsMissing() != tc.missing {
					t.Fatalf("%s 往返后 IsMissing=%v，期望 %v（sig指针=%v）", label, env.IsMissing(), tc.missing, sig != nil)
				}
				if (env.ValidateShape() == nil) != tc.shapeOK {
					t.Fatalf("%s 往返后 ValidateShape ok=%v，期望 %v", label, env.ValidateShape() == nil, tc.shapeOK)
				}
			}
		})
	}
}

func TestStorePayloadIgnoresUnknownFieldsIncludingReportSig(t *testing.T) {
	env, raw := fixtureEnvelope(t)
	orig := fullStorePayload(env, raw)
	wire, err := msgpack.Marshal(orig)
	if err != nil {
		t.Fatal(err)
	}
	var wireMap map[string]any
	if err := msgpack.Unmarshal(wire, &wireMap); err != nil {
		t.Fatal(err)
	}
	reportMap := wireMap["report"].(map[string]any)
	reportMap["data"] = msgpack.RawMessage(append([]byte(nil), orig.Report.Data...))
	reportMap["future_report"] = 1
	sigMap := wireMap["report_sig"].(map[string]any)
	sigMap["future_inner"] = "ignored"
	wireMap["future_store"] = map[string]any{"x": 1}
	wire, err = msgpack.Marshal(wireMap)
	if err != nil {
		t.Fatal(err)
	}
	var fromMsg protocol.StorePayload
	if err := msgpack.Unmarshal(wire, &fromMsg); err != nil {
		t.Fatalf("msgpack 未知字段应被忽略: %v", err)
	}
	if !reflect.DeepEqual(orig, fromMsg) {
		t.Fatalf("带未知字段的 StorePayload msgpack 解码不符:\n期望 %+v\n得到 %+v", orig, fromMsg)
	}

	jsonWire, err := json.Marshal(orig)
	if err != nil {
		t.Fatal(err)
	}
	var jsonMap map[string]any
	if err := json.Unmarshal(jsonWire, &jsonMap); err != nil {
		t.Fatal(err)
	}
	jsonMap["future_store"] = map[string]any{"x": 1}
	jsonSigMap := jsonMap["report_sig"].(map[string]any)
	jsonSigMap["future_inner"] = "ignored"
	jsonWire, err = json.Marshal(jsonMap)
	if err != nil {
		t.Fatal(err)
	}
	var fromJSON protocol.StorePayload
	if err := json.Unmarshal(jsonWire, &fromJSON); err != nil {
		t.Fatalf("JSON 未知字段应被忽略: %v", err)
	}
	if !reflect.DeepEqual(orig, fromJSON) {
		t.Fatalf("带未知字段的 StorePayload JSON 解码不符:\n期望 %+v\n得到 %+v", orig, fromJSON)
	}
}

func TestOldStoreDecoderIgnoresReportSig(t *testing.T) {
	env, raw := fixtureEnvelope(t)
	orig := fullStorePayload(env, raw)
	wire, err := msgpack.Marshal(orig)
	if err != nil {
		t.Fatal(err)
	}
	var old struct {
		ConversationID string                `msgpack:"conversation_id"`
		Work           string                `msgpack:"work,omitempty"`
		Role           string                `msgpack:"role"`
		Content        string                `msgpack:"content"`
		Report         *protocol.StoreReport `msgpack:"report,omitempty"`
	}
	if err := msgpack.Unmarshal(wire, &old); err != nil {
		t.Fatalf("旧 StorePayload 解码器不得因 report_sig 报错: %v", err)
	}
	if old.Content != orig.Content || old.Role != orig.Role || old.Report == nil || !reflect.DeepEqual(old.Report, orig.Report) {
		t.Fatalf("旧 StorePayload 解码结果不符: %+v", old)
	}
}

func TestStoreReportHasNoSignatureFields(t *testing.T) {
	typ := reflect.TypeOf(protocol.StoreReport{})
	forbiddenTags := map[string]bool{"sig_alg": true, "signer_key_fp": true, "sig": true, "report_sig": true}
	for i := 0; i < typ.NumField(); i++ {
		field := typ.Field(i)
		for _, tagName := range []string{"msgpack", "json"} {
			tag := field.Tag.Get(tagName)
			name := tag
			if idx := bytes.IndexByte([]byte(tag), ','); idx >= 0 {
				name = tag[:idx]
			}
			if forbiddenTags[name] {
				t.Fatalf("StoreReport 不得新增签名字段: %s 的 %s 标签为 %q", field.Name, tagName, tag)
			}
		}
		if field.Name == "SigAlg" || field.Name == "SignerKeyFP" || field.Name == "Sig" || field.Name == "ReportSig" {
			t.Fatalf("StoreReport 不得新增签名字段结构成员 %s", field.Name)
		}
	}
}
