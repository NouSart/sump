package server

import (
	"context"
	"io"
	"log"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/service"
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

// 直连已经执行，而注册连接在结果通知期间被暂时摘牌。恢复时应核对
// 当时的执行结果，不能再次发送 configure，也不能只靠名册刷新。
func TestLateHeartbeatChecksMissedDecision(t *testing.T) {
	const name = "worker"
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	logger := log.New(io.Discard, "", 0)
	center, err := Start(Config{Addr: "127.0.0.1:0", KeyFile: "-", AuthMode: AuthModeOff, Sweep: time.Hour}, logger)
	if err != nil {
		t.Fatal(err)
	}
	defer center.Shutdown()
	peer := service.New(service.Config{Name: name, Center: "ws://" + center.Addr() + "/spv2", Listen: "127.0.0.1:0", KeyFile: "-", SecretFile: "-", Logger: logger, HeartbeatInterval: time.Second})
	var calls atomic.Int32
	peer.HandleSetting("mode", "base", func(v string) error {
		if v == "new" {
			calls.Add(1)
		}
		return nil
	})
	if err := peer.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer peer.Shutdown()
	wait := func(state string) protocol.SettingView {
		t.Helper()
		for until := time.Now().Add(3 * time.Second); ; {
			items := center.settings.Items(name)
			if len(items) == 1 && items[0].State == state && items[0].Registration != "" {
				return items[0]
			}
			if time.Now().After(until) {
				t.Fatalf("未恢复到 %s，当前 %+v", state, items)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	wait(protocol.SettingApplied)
	c, err := spv2.Dial(ctx, peer.WsURL(), spv2.WithHelloAuthSigner(center.signHello))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	value := "new"
	_, p, err := center.settings.Change(name, "mode", &value)
	if err != nil || !center.settings.BeginPush(name, &p) {
		t.Fatalf("受理失败: %v", err)
	}
	f, err := spv2.NewCall(spv2.NewID(), spv2.ServiceRef(selfServiceName), spv2.ServiceRef(name), "configure",
		protocol.ConfigurePayload{Registration: p.Registration, Revision: p.Revision, Key: p.Key, Value: p.Value, Default: p.Default, Overridden: p.Overridden})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = c.Call(ctx, f); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 1 {
		t.Fatal("原下发未执行")
	}
	// 丢弃已收到的直连回执。只在对端暂时离线期间发布结果未知的通知。
	if _, offline := center.hub.Sweep(time.Now().Add(2100*time.Millisecond), time.Second); !offline {
		t.Fatal("未暂时摘牌")
	}
	p.Unconfirmed = true
	r := protocol.SettingResult{Key: p.Key, Registration: p.Registration, Revision: p.Revision}
	center.completeSetting(name, p, &r)
	center.broadcastSettings(protocol.SettingsEventPayload{Cause: "set_setting", Service: name, Results: []protocol.SettingResult{r}})
	if r.State != protocol.SettingUnconfirmed {
		t.Fatal("未模拟回执丢失")
	}
	row := wait(protocol.SettingApplied)
	if row.Registration != p.Registration || row.Revision != p.Revision || row.Actual != "new" || !row.Reported || calls.Load() != 1 {
		t.Fatalf("核对结果有误: %+v, 回调次数 %d", row, calls.Load())
	}
}
