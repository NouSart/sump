package tests

import (
	"context"
	"testing"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/spv2"
)

// TestSettingsCenterNative 验证设置中心的 /spv2 控制面：register / roster / report。
func TestSettingsCenterNative(t *testing.T) {
	s := startCenter(t, "peer")

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c := dialCenter(t, centerURL(s))

	// strict 注册要出示该名字的注册令牌与验签公钥（夹具补上）。
	// Title 是服务给自己起的展示名：注册载荷带它，名册回执与 roster 拉取都必须原样带着。
	p := protocol.RegisterPayload{Name: "peer", Addr: "ws://127.0.0.1:1/spv2", Title: "对端展示名", Description: "native"}
	fillRegister(t, c, &p)
	reg, err := spv2.NewCall("w-reg", spv2.ServiceRef("peer"), spv2.ServiceRef("settings-center"), "register", p)
	if err != nil {
		t.Fatal(err)
	}
	var roster protocol.RosterPayload
	if err := c.CallDecode(ctx, reg, &roster); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, card := range roster.Services {
		if card.Name == "peer" {
			found = true
			if card.Title != "对端展示名" {
				t.Fatalf("注册回执的名册丢了名片 title: %+v", card)
			}
		}
	}
	if !found {
		t.Fatalf("注册后名册里没有 peer: %+v", roster)
	}

	rosterCall, err := spv2.NewCall("w-roster", spv2.ServiceRef("peer"), spv2.ServiceRef("settings-center"), "roster", nil)
	if err != nil {
		t.Fatal(err)
	}
	var snap protocol.RosterPayload
	if err := c.CallDecode(ctx, rosterCall, &snap); err != nil {
		t.Fatal(err)
	}
	if snap.Revision < roster.Revision {
		t.Fatalf("revision 回退: %d < %d", snap.Revision, roster.Revision)
	}
	// roster 拉取取自同一份名册：title 不因换一条读取路径而丢。
	var peerTitle string
	for _, card := range snap.Services {
		if card.Name == "peer" {
			peerTitle = card.Title
		}
	}
	if peerTitle != "对端展示名" {
		t.Fatalf("roster 拉取里的 peer title = %q，期望 %q", peerTitle, "对端展示名")
	}

	report, err := spv2.NewCall("w-report", spv2.ServiceRef("peer"), spv2.ServiceRef("settings-center"), "report",
		protocol.ReportPayload{Kind: "test", Message: "hello"})
	if err != nil {
		t.Fatal(err)
	}
	var ack map[string]any
	if err := c.CallDecode(ctx, report, &ack); err != nil {
		t.Fatal(err)
	}
	if ack["status"] != "ok" {
		t.Fatalf("report ack = %+v", ack)
	}
}
