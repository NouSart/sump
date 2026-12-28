package service

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/spv2"
)

func rosterEvent(t *testing.T, revision int64, name string) spv2.Frame {
	t.Helper()
	services := []protocol.ServiceCard{}
	if name != "" {
		services = append(services, protocol.ServiceCard{Name: name, Addr: "ws://127.0.0.1:1/spv2"})
	}
	f, err := spv2.NewEvent("control", spv2.ServiceRef("settings-center"), spv2.ServiceRef("caller"),
		"roster", protocol.RosterPayload{Services: services, Revision: revision})
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func TestCenterEventRequiresMatchingEndpointsAndBody(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(*spv2.Frame)
	}{
		{"other_sender", func(f *spv2.Frame) { f.From = spv2.ServiceRef("another") }},
		{"other_receiver", func(f *spv2.Frame) { f.To = spv2.ServiceRef("another") }},
		{"sender_kind", func(f *spv2.Frame) { f.From = spv2.AgentRef(f.From.ID) }},
		{"receiver_kind", func(f *spv2.Frame) { f.To = spv2.AgentRef(f.To.ID) }},
		{"text", func(f *spv2.Frame) { f.ContentType = spv2.ContentTypeText }},
		{"binary", func(f *spv2.Frame) { f.ContentType = spv2.ContentTypeBinary }},
		{"missing_services", func(f *spv2.Frame) { f.Body, _ = spv2.EncodeBody(map[string]int{"revision": 9}) }},
		{"missing_address", func(f *spv2.Frame) {
			f.Body, _ = spv2.EncodeBody(protocol.RosterPayload{Revision: 9, Services: []protocol.ServiceCard{{Name: "bad"}}})
		}},
		{"duplicate_service", func(f *spv2.Frame) {
			a := protocol.ServiceCard{Name: "bad", Addr: "ws://127.0.0.1:1/spv2"}
			f.Body, _ = spv2.EncodeBody(protocol.RosterPayload{Revision: 9, Services: []protocol.ServiceCard{a, a}})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newPoolCaller(t, Config{})
			events := &centerEvents{s: s, seq: s.beginCenterConnection(), ready: true}
			events.receive(rosterEvent(t, 2, "initial"))
			bad := rosterEvent(t, 9, "unexpected")
			tc.edit(&bad)
			events.receive(bad)
			if got := s.Roster(); len(got) != 1 || got[0].Name != "initial" {
				t.Fatalf("无效广播覆盖了旧名册: %+v", got)
			}
			events.receive(rosterEvent(t, 3, ""))
			if got := s.Roster(); len(got) != 0 {
				t.Fatalf("合法空名册被跳过: %+v", got)
			}
		})
	}
}

func TestCenterEventIsBoundToLiveGeneration(t *testing.T) {
	s := newPoolCaller(t, Config{})
	old := &centerEvents{s: s, seq: s.beginCenterConnection(), ready: true}
	old.receive(rosterEvent(t, 8, "old"))
	current := &centerEvents{s: s, seq: s.beginCenterConnection(), ready: true}
	current.receive(rosterEvent(t, 0, "new"))
	old.receive(rosterEvent(t, 9, "late"))
	s.Shutdown()
	current.receive(rosterEvent(t, 1, "closed"))
	if got := s.Roster(); len(got) != 1 || got[0].Name != "new" {
		t.Fatalf("旧连接或服务关闭后的广播仍生效: %+v", got)
	}
}

func TestPendingRostersPublishOnlyAfterRegistration(t *testing.T) {
	s := newPoolCaller(t, Config{})
	callerRoster(s, "previous", "ws://127.0.0.1:1/spv2")
	events := &centerEvents{s: s, seq: s.beginCenterConnection()}
	events.receive(rosterEvent(t, 4, ""))
	events.receive(rosterEvent(t, 4, "current"))
	events.receive(rosterEvent(t, 4, ""))
	events.receive(rosterEvent(t, 3, "older"))
	if got := s.Roster(); len(got) != 1 || got[0].Name != "previous" {
		t.Fatalf("注册生效前不应发布广播: %+v", got)
	}
	if events.activate(protocol.RosterPayload{Revision: 4, Services: []protocol.ServiceCard{}}) {
		t.Fatal("同版本的注册回执不应使名册缩小")
	}
	if got := s.Roster(); len(got) != 1 || got[0].Name != "current" {
		t.Fatalf("未保留最新完整名册: %+v", got)
	}
	events.receive(rosterEvent(t, 5, "after"))
	if got := s.Roster(); len(got) != 1 || got[0].Name != "after" {
		t.Fatalf("后续广播未生效: %+v", got)
	}
}

func TestFailedCenterRegistrationPreservesRoster(t *testing.T) {
	for _, mode := range []string{"rejected", "no_body", "no_revision", "no_services"} {
		t.Run(mode, func(t *testing.T) {
			center, err := spv2.NewServer(spv2.Card{
				Protocol: spv2.ProtocolVersion, Name: "settings-center", Actor: spv2.ServiceRef("settings-center"),
				Version: "test", Methods: []spv2.Method{{Name: "register", Shape: spv2.ShapeCall, Version: 1}},
			})
			if err != nil {
				t.Fatal(err)
			}
			center.Handle("register", func(_ context.Context, c *spv2.Call) error {
				err := c.SendEvent("roster", protocol.RosterPayload{Revision: 5, Services: []protocol.ServiceCard{
					{Name: "pending", Addr: "ws://127.0.0.1:1/spv2"},
				}})
				if err != nil {
					return err
				}
				switch mode {
				case "rejected":
					return c.ReplyError(spv2.CodePermissionDenied, "registration declined", false, nil)
				case "no_revision":
					return c.Reply(map[string]any{"services": []protocol.ServiceCard{}})
				case "no_services":
					return c.Reply(map[string]int{"revision": 6})
				default:
					return c.Reply(nil)
				}
			})
			server := httptest.NewServer(center.Handler())
			defer server.Close()
			s := newPoolCaller(t, Config{Center: nativeURL(server)})
			callerRoster(s, "keep", "ws://127.0.0.1:1/spv2")
			err = s.connectAndRegister(t.Context())
			if err == nil || !strings.Contains(err.Error(), "register") {
				t.Errorf("期望明确的注册错误，实际 %v", err)
			}
			if got := s.Roster(); len(got) != 1 || got[0].Name != "keep" {
				t.Errorf("未注册连接更改了名册: %+v", got)
			}
		})
	}
}
