package service

// owner_status / owner_control 的 Schema 一致性：骨架在 SetOwnerControl 里注册的
// input/output 必须覆盖 handler 实际解码 / 回复的 protocol 载荷结构体（schemacheck 反射比对）。
//
// 这两个 method 不属于任何业务服务，声明只在骨架这一处；timer / shell / batch / mcp 四个
// 接入方共用它，所以测试也放在骨架里（不用逐个服务再验一遍同一个声明）。

import (
	"testing"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/service/schemacheck"
)

func TestOwnerMethodSchemasMatchPayloads(t *testing.T) {
	peer, _ := startOwnerPeer(t, "owner", &fakeOwner{})
	card := peer.spv2Srv.Card()

	status, ok := card.Method("owner_status")
	if !ok {
		t.Fatalf("服务卡缺少 owner_status: %+v", card.Methods)
	}
	if err := schemacheck.Check(protocol.OwnerStatusPayload{}, status.Input); err != nil {
		t.Fatalf("owner_status.input 与实际载荷不符: %v", err)
	}
	if err := schemacheck.Check(protocol.OwnerStatusResult{}, status.Output); err != nil {
		t.Fatalf("owner_status.output 与实际回执不符: %v", err)
	}

	control, ok := card.Method("owner_control")
	if !ok {
		t.Fatalf("服务卡缺少 owner_control: %+v", card.Methods)
	}
	if err := schemacheck.Check(protocol.OwnerControlPayload{}, control.Input); err != nil {
		t.Fatalf("owner_control.input 与实际载荷不符: %v", err)
	}
	if err := schemacheck.Check(protocol.OwnerControlResult{}, control.Output); err != nil {
		t.Fatalf("owner_control.output 与实际回执不符: %v", err)
	}
}
