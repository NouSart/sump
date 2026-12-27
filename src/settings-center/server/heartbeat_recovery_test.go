package server

import (
	"context"
	"io"
	"log"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/settings-center/hub"
	"github.com/NouSart/sump/spv2"
)

// 在保留注册连接的情况下越过摘牌时点，等三次下发完成后才发送心跳。
// 中心与目标服务均在回环接口运行，只有时间扫描和管理员修改入口由测试直接驱动。
func TestLateHeartbeatRecoversUnsentSetting(t *testing.T) {
	const name = "worker"
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	target, err := spv2.NewServer(spv2.Card{
		Protocol: spv2.ProtocolVersion, Name: name, Actor: spv2.ServiceRef(name), Version: "test/1",
		Methods: []spv2.Method{{Name: "configure", Shape: spv2.ShapeCall}},
		Limits:  spv2.Limits{MaxBody: 1 << 20},
	})
	if err != nil {
		t.Fatal(err)
	}
	applied := make(chan protocol.ConfigurePayload, 8)
	target.Handle("configure", func(_ context.Context, c *spv2.Call) error {
		var p protocol.ConfigurePayload
		if err := c.Frame.DecodeBody(&p); err != nil {
			return err
		}
		select {
		case applied <- p:
		case <-ctx.Done():
			return ctx.Err()
		}
		return c.Reply(map[string]bool{"ok": true})
	})
	listener := httptest.NewServer(target.Handler())
	defer listener.Close()
	defer target.Close()
	s, err := Start(Config{Addr: "127.0.0.1:0", KeyFile: "-", AuthMode: AuthModeOff, Sweep: time.Hour, Heartbeat: time.Minute}, log.New(io.Discard, "", 0))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Shutdown()
	events := make(chan protocol.SettingsEventPayload, 8)
	rosters := make(chan protocol.RosterPayload, 8)
	client, err := spv2.Dial(ctx, "ws://"+s.Addr()+"/spv2", spv2.WithOnEvent(func(f spv2.Frame) {
		switch f.Method {
		case protocol.TypeSettings:
			var e protocol.SettingsEventPayload
			if f.DecodeBody(&e) == nil && e.Service == name {
				select {
				case events <- e:
				case <-ctx.Done():
				}
			}
		case protocol.TypeRoster:
			var r protocol.RosterPayload
			if f.DecodeBody(&r) == nil {
				select {
				case rosters <- r:
				case <-ctx.Done():
				}
			}
		}
	}))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	from, to := spv2.ServiceRef(name), spv2.ServiceRef(selfServiceName)
	reg := protocol.RegisterPayload{Name: name, Addr: "ws" + strings.TrimPrefix(listener.URL, "http") + "/spv2", HeartbeatMS: 60000,
		Settings: []protocol.Setting{{Key: "mode", Default: "base"}, {Key: "token", Secret: true}, {Key: "fixed", ReadOnly: true}}}
	f, err := spv2.NewCall(spv2.NewID(), from, to, "register", reg)
	if err != nil {
		t.Fatal(err)
	}
	var initial protocol.RosterPayload
	if err := client.CallDecode(ctx, f, &initial); err != nil {
		t.Fatal(err)
	}
	check := func(cause, want string) {
		t.Helper()
		select {
		case e := <-events:
			if e.Cause != cause || len(e.Results) != 1 || !e.Results[0].OK || e.Results[0].Key != "mode" || e.Results[0].Value != want {
				t.Fatalf("下发结果不符: %+v", e)
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("缺少 %s 结果，中心记录 %+v", cause, s.settings.Items(name))
		}
		select {
		case p := <-applied:
			if p.Key != "mode" || p.Value != want {
				t.Fatalf("应用了其他设置: %s", p.Key)
			}
		default:
			t.Fatal("先收到成功通知，目标服务却未收到 configure")
		}
	}
	check("register", "base")
	if _, offline := s.hub.Sweep(time.Now().Add(121*time.Second), time.Minute); !offline {
		t.Fatal("未摘牌")
	}
	value := "new"
	_, p, err := s.settings.Change(name, "mode", &value)
	if err != nil {
		t.Fatal(err)
	}
	s.pushSettings(name, []hub.Push{p}, "set_setting")
	if len(applied) != 0 || s.settings.Items(name)[0].Actual != "base" {
		t.Fatal("未送达却误判为已生效")
	}
	heartbeat, err := spv2.NewEvent(spv2.NewID(), from, to, "heartbeat", protocol.HeartbeatPayload{Status: "ok"})
	if err != nil {
		t.Fatal(err)
	}
	if err := client.Send(heartbeat); err != nil {
		t.Fatal(err)
	}
	select {
	case r := <-rosters:
		if r.Revision != initial.Revision+2 {
			t.Fatalf("名册版本 %d", r.Revision)
		}
	case <-ctx.Done():
		t.Fatal("原连接未恢复名册")
	}
	check("set_setting", "new")
	if v := s.settings.Items(name)[0]; v.Actual != "new" || v.Value != "new" {
		t.Fatalf("目标值与服务实际值未对齐: %+v", v)
	}
}
