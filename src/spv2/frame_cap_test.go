package spv2

// 帧头 cap（能力令牌，第四步 D）的线格式：编码 / 解码往返保留原值，
// 未设置时线上不出现该键（omitempty，旧实现照旧互通）。
//
// 只测"过路"这一段：spv2 不解析、不验签，格式由 protocol 包与服务骨架负责
// （见 src/protocol/capability.go、src/service/capability.go）。

import (
	"encoding/json"
	"testing"

	"github.com/vmihailenco/msgpack/v5"
)

// TestFrameCapRoundTrip：带 cap 的帧编码后再解码，cap 原样回得来（逐字节），
// 线上键名是 "cap"，且不影响其它帧头字段。
func TestFrameCapRoundTrip(t *testing.T) {
	const token = "eyJ2IjoxfQ.c2lnbmF0dXJl" // 形状对得上即可：spv2 不看内容
	f, err := NewCall("w1", ServiceRef("frontend"), ServiceRef("shell"), "run", []byte("body"))
	if err != nil {
		t.Fatal(err)
	}
	f.CallID = "call-1"
	f.Cap = token
	if err := f.Validate(); err != nil {
		t.Fatalf("带 cap 的合法帧不应被拒: %v", err)
	}

	raw, err := Marshal(f)
	if err != nil {
		t.Fatalf("编码失败: %v", err)
	}
	// 线上键名必须正好是 cap（msgpack 标签丢了会退回 Go 字段名 Cap）。
	var onWire map[string]msgpack.RawMessage
	if err := msgpack.Unmarshal(raw, &onWire); err != nil {
		t.Fatal(err)
	}
	if _, ok := onWire["cap"]; !ok {
		t.Fatalf("线上没有 cap 键（键名漂移？）: %v", keysOf(onWire))
	}
	if _, ok := onWire["Cap"]; ok {
		t.Fatalf("线上出现了 Go 字段名 Cap：msgpack 标签丢了")
	}

	got, err := Unmarshal(raw)
	if err != nil {
		t.Fatalf("解码失败: %v", err)
	}
	if got.Cap != token {
		t.Fatalf("cap 往返不一致: got %q, want %q", got.Cap, token)
	}
	if got.CallID != f.CallID || got.Work != f.Work || got.From.ID != f.From.ID || got.To.ID != f.To.ID {
		t.Fatalf("加了 cap 之后其它帧头字段应保持不变: got %+v, want %+v", got, f)
	}

	// 任意非空字符串都收（格式不在 spv2 判断）：这里用一个明显不是 base64url 的值，
	// 证明校验没有偷偷按格式拒帧——否则旧实现的错误格式令牌会表现为"帧被拒"而不是
	// "框架层的 permission_denied"，排障时会指错方向。
	f.Cap = "not-a-token-at-all"
	if err := f.Validate(); err != nil {
		t.Fatalf("cap 的格式不在 spv2 校验范围内，不该因此拒帧: %v", err)
	}
}

// TestFrameCapOmittedWhenEmpty：未设置 cap 时，msgpack 与 json 两种编码都不出现该键
// （这是「只增不改」的互通前提：旧实现不认识 cap，新实现不填时不改变线上字节）。
func TestFrameCapOmittedWhenEmpty(t *testing.T) {
	f, err := NewCall("w1", ServiceRef("frontend"), ServiceRef("shell"), "run", nil)
	if err != nil {
		t.Fatal(err)
	}
	if f.Cap != "" {
		t.Fatalf("新构造的帧不应带 cap，实际 %q", f.Cap)
	}

	raw, err := Marshal(f)
	if err != nil {
		t.Fatal(err)
	}
	var onWire map[string]msgpack.RawMessage
	if err := msgpack.Unmarshal(raw, &onWire); err != nil {
		t.Fatal(err)
	}
	if _, ok := onWire["cap"]; ok {
		t.Fatal("未设置 cap 时 msgpack 线上不应出现 cap 键")
	}

	js, err := json.Marshal(f)
	if err != nil {
		t.Fatal(err)
	}
	var jsonWire map[string]json.RawMessage
	if err := json.Unmarshal(js, &jsonWire); err != nil {
		t.Fatal(err)
	}
	if _, ok := jsonWire["cap"]; ok {
		t.Fatal("未设置 cap 时 JSON 线上不应出现 cap 键")
	}
}

// keysOf 返回线上键名列表（失败信息用）。
func keysOf(m map[string]msgpack.RawMessage) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}
