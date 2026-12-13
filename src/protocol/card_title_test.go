package protocol

// 名册名片的展示名（ServiceCard.Title / 键 `title`）：
// 服务给自己起的名字，核心服务按它渲染「入口怎么显示给人看」，不在通用服务里写死门户名。
// 只增不改：未声明时线上不出现该键；声明后原样穿过「注册载荷 → 名片 → 名册」。

import (
	"testing"

	"github.com/vmihailenco/msgpack/v5"
)

// TestRegisterCardTitleRoundTrip 注册载荷的 title 进名片、也进名册（编码 → 解码不丢）。
func TestRegisterCardTitleRoundTrip(t *testing.T) {
	reg := RegisterPayload{Name: "frontend", Addr: "ws://127.0.0.1:1/spv2", Title: "门户"}
	raw, err := EncodePayload(reg)
	if err != nil {
		t.Fatalf("注册载荷编码失败: %v", err)
	}
	var decoded RegisterPayload
	if err := DecodeRaw(raw, &decoded); err != nil {
		t.Fatalf("注册载荷解码失败: %v", err)
	}
	if decoded.Title != "门户" {
		t.Fatalf("注册载荷往返丢了 title: %+v", decoded)
	}
	if card := decoded.Card(); card.Title != "门户" {
		t.Fatalf("名片没带上注册载荷声明的 title: %+v", card)
	}

	roster := RosterPayload{Services: []ServiceCard{decoded.Card()}, Revision: 3}
	rosterRaw, err := EncodePayload(roster)
	if err != nil {
		t.Fatalf("名册编码失败: %v", err)
	}
	var rosterBack RosterPayload
	if err := DecodeRaw(rosterRaw, &rosterBack); err != nil {
		t.Fatalf("名册解码失败: %v", err)
	}
	if len(rosterBack.Services) != 1 || rosterBack.Services[0].Title != "门户" {
		t.Fatalf("名册往返丢了名片 title: %+v", rosterBack.Services)
	}
}

// TestServiceCardTitleOmittedWhenEmpty 没声明展示名时线上根本不出现该键（只增不改的形状）。
func TestServiceCardTitleOmittedWhenEmpty(t *testing.T) {
	raw, err := EncodePayload(ServiceCard{Name: "session", Addr: "ws://127.0.0.1:1/spv2"})
	if err != nil {
		t.Fatalf("名片编码失败: %v", err)
	}
	var fields map[string]any
	if err := msgpack.Unmarshal(raw, &fields); err != nil {
		t.Fatalf("名片解码成字段表失败: %v", err)
	}
	if _, ok := fields["title"]; ok {
		t.Fatalf("title 为空时不该出现在线上: %+v", fields)
	}
}
