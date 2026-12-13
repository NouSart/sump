package protocol

// 注册名字所有权的协议加法：register 载荷的 enroll_token / pubkey，名册卡片的 pubkey。
// 三个字段都是**可选**：不设置时线上键不出现（与旧实现互通）；设置后能原样往返。
// enroll_token 只走注册帧，不允许漏进名册（Card 不带它）。

import (
	"testing"

	"github.com/vmihailenco/msgpack/v5"
)

// wireKeys 把载荷编码后解成「线上键 → 值」，用来断言键出现 / 缺席。
func wireKeys(t *testing.T, v any) map[string]any {
	t.Helper()
	raw, err := msgpack.Marshal(v)
	if err != nil {
		t.Fatalf("编码失败: %v", err)
	}
	var out map[string]any
	if err := msgpack.Unmarshal(raw, &out); err != nil {
		t.Fatalf("解码为 map 失败: %v", err)
	}
	return out
}

func TestRegisterPayloadIdentityFieldsRoundtrip(t *testing.T) {
	reg := RegisterPayload{
		Name:        "svc-id",
		Addr:        "ws://127.0.0.1:1/spv2",
		EnrollToken: "tok-abc",
		Pubkey:      "pub-xyz",
	}
	keys := wireKeys(t, reg)
	if got := keys["enroll_token"]; got != "tok-abc" {
		t.Fatalf("enroll_token 应为 tok-abc，实际 %#v（键: %v）", got, keys)
	}
	if got := keys["pubkey"]; got != "pub-xyz" {
		t.Fatalf("pubkey 应为 pub-xyz，实际 %#v（键: %v）", got, keys)
	}

	var decoded RegisterPayload
	raw, err := msgpack.Marshal(reg)
	if err != nil {
		t.Fatal(err)
	}
	if err := msgpack.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded.EnrollToken != "tok-abc" || decoded.Pubkey != "pub-xyz" {
		t.Fatalf("往返后字段不符: %+v", decoded)
	}
}

func TestRegisterPayloadIdentityFieldsOmittedWhenEmpty(t *testing.T) {
	keys := wireKeys(t, RegisterPayload{Name: "svc-old", Addr: "ws://127.0.0.1:2/spv2"})
	for _, name := range []string{"enroll_token", "pubkey"} {
		if _, ok := keys[name]; ok {
			t.Fatalf("未设置 %s 时线上不应出现该键（旧实现互通依赖这一点）: %v", name, keys)
		}
	}
}

func TestCardCarriesPubkeyButNotEnrollToken(t *testing.T) {
	card := RegisterPayload{
		Name:        "svc-card",
		Addr:        "ws://127.0.0.1:3/spv2",
		EnrollToken: "tok-secret",
		Pubkey:      "pub-card",
	}.Card()
	if card.Pubkey != "pub-card" {
		t.Fatalf("名片应带 pubkey，实际 %+v", card)
	}
	keys := wireKeys(t, card)
	if got := keys["pubkey"]; got != "pub-card" {
		t.Fatalf("名片线上 pubkey 应为 pub-card，实际 %#v", got)
	}
	if _, ok := keys["enroll_token"]; ok {
		t.Fatalf("注册令牌绝不能进名册: %v", keys)
	}

	if _, ok := wireKeys(t, ServiceCard{Name: "svc-empty", Addr: "ws://127.0.0.1:4/spv2"})["pubkey"]; ok {
		t.Fatal("未登记公钥的名片线上不应出现 pubkey")
	}
}
