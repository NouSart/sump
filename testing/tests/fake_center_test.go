package tests

// 最小假设置中心：收注册、回名册、接受心跳。给「只起一两个真服务进程」的用例用
// （真 session / experience 子进程注册到它，名册广播走它）。
//
// 原文件名为 fake_peer_test.go：它曾经同时承载「进程内假 experience 对端」，
// 那部分只服务于已被删除的 memory 门面，随门面一起删除，只剩这个假中心。

import (
	"context"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/spv2"
)

// fakePeerCenter 是最小设置中心：收注册、回名册、接受心跳。
type fakePeerCenter struct {
	srv  *spv2.Server
	http *httptest.Server

	mu    sync.Mutex
	cards []protocol.ServiceCard
}

func startFakePeerCenter(t *testing.T) *fakePeerCenter {
	t.Helper()
	srv, err := spv2.NewServer(spv2.Card{
		Protocol: spv2.ProtocolVersion, Name: "settings-center", Actor: spv2.ServiceRef("settings-center"),
		Version: "fake/1", Methods: []spv2.Method{
			{Name: "register", Shape: spv2.ShapeCall},
			{Name: "heartbeat", Shape: spv2.ShapeEvent},
			{Name: "list_settings", Shape: spv2.ShapeCall},
		},
		Limits: spv2.Limits{MaxBody: 1 << 20},
	})
	if err != nil {
		t.Fatal(err)
	}
	c := &fakePeerCenter{srv: srv}
	srv.Handle("register", func(_ context.Context, call *spv2.Call) error {
		var reg protocol.RegisterPayload
		if err := call.Frame.DecodeBody(&reg); err != nil {
			return call.ReplyError(spv2.CodeInvalidArgument, err.Error(), false, nil)
		}
		c.mu.Lock()
		c.cards = append(c.cards, reg.Card())
		roster := protocol.RosterPayload{Services: append([]protocol.ServiceCard(nil), c.cards...), Revision: 1}
		c.mu.Unlock()
		return call.Reply(roster)
	})
	srv.Handle("heartbeat", func(_ context.Context, _ *spv2.Call) error { return nil })
	srv.Handle("list_settings", func(_ context.Context, call *spv2.Call) error {
		return call.Reply(protocol.SettingsResult{})
	})
	c.http = httptest.NewServer(srv.Handler())
	t.Cleanup(c.http.Close)
	return c
}

func (c *fakePeerCenter) URL() string {
	return "ws" + strings.TrimPrefix(c.http.URL, "http") + "/spv2"
}
