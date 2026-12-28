package tests

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"sync/atomic"
	"testing"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/service"
	"github.com/NouSart/sump/spv2"
)

func (sc *stubCenter) orderSettings(id string) {
	sc.mu.Lock()
	sc.settingRegistration = id
	sc.mu.Unlock()
}

func sendConfigure(t *testing.T, c *spv2.Client, from, to, token string, body any) (protocol.ConfigureResult, error) {
	t.Helper()
	f, err := spv2.NewCall(spv2.NewID(), spv2.ServiceRef(from), spv2.ServiceRef(to), "configure", body)
	if err != nil {
		t.Fatal(err)
	}
	f.Cap = token
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	var r protocol.ConfigureResult
	err = c.CallDecode(ctx, f, &r)
	return r, err
}

// 中心的受理顺序由注册关系和键界定，不靠连接抵达顺序、值比较或请求编号。
func TestOrderedConfigureDecisions(t *testing.T) {
	const name = "ordered"
	sc := startStubCenter(t)
	sc.orderSettings("first")
	s := service.New(service.Config{Name: name, Center: sc.URL(), Listen: "127.0.0.1:0", KeyFile: "-", SecretFile: "-"})
	t.Cleanup(s.Shutdown)
	record, values := newRecorder()
	s.HandleSetting("mode", "base", func(v string) error {
		_ = record(v)
		if v == "bad" {
			return errors.New("拒绝该值")
		}
		return nil
	})
	if err := s.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	c := dialAsCenter(t, sc, s.WsURL())
	do := func(rev uint64, value string, override, wantOK bool, wantValue string, calls int) {
		t.Helper()
		p := protocol.ConfigurePayload{Registration: "first", Revision: rev, Key: "mode", Value: value, Default: "base", Overridden: override}
		r, err := sendConfigure(t, c, "settings-center", name, "", p)
		if (err == nil) != wantOK {
			t.Fatalf("rev=%d value=%q result=%+v error=%v", rev, value, r, err)
		}
		if wantOK && (r.Status != protocol.SettingApplied || r.Report == nil || r.Report.Registration != "first" ||
			r.Report.Revision != rev || r.Report.Value == nil || *r.Report.Value != wantValue || r.Report.Seq <= 0) {
			t.Fatalf("缺少当前操作回执 %+v", r)
		}
		if got := s.SettingValue("mode"); got != wantValue || len(values()) != calls {
			t.Fatalf("rev=%d 实际=%q 回调=%v", rev, got, values())
		}
	}
	do(2, "bad", true, false, "base", 1)
	do(1, "A", true, false, "base", 1)
	do(2, "bad", true, false, "base", 1)
	do(2, "other", true, false, "base", 1)
	do(3, "A", true, true, "A", 2)
	do(4, "B", true, true, "B", 3)
	do(5, "A", true, true, "A", 4)
	do(5, "A", true, true, "A", 4)
	do(5, "B", true, false, "A", 4)
	do(6, "A", true, true, "A", 5)
	do(7, "", true, true, "", 6)
	do(8, "base", false, true, "base", 7)
	do(7, "", true, false, "base", 7)
	do(8, "base", true, false, "base", 7)
	do(9, "bad", true, false, "base", 8)
	// 普通拉取不能再执行被拒版本，也不能以同版本的不同载荷改写已知决定。
	for _, v := range []string{"bad", "other"} {
		sc.SetSettings(protocol.SettingsResult{Services: []protocol.ServiceSettings{{Service: name, Settings: []protocol.SettingView{
			{Key: "mode", Value: v, Default: "base", Overridden: true, Registration: "first", Revision: 9, State: protocol.SettingPending},
		}}}})
		s.RefreshSettings(t.Context())
	}
	if got := values(); !reflect.DeepEqual(got, []string{"bad", "A", "B", "A", "A", "", "base", "bad"}) {
		t.Fatalf("重复执行：%v", got)
	}
}

func TestOnlyCurrentCenterCanOrderSettings(t *testing.T) {
	const name = "ordered-admin"
	sc := startStubCenter(t)
	sc.orderSettings("current")
	s, applied := startConfigureService(t, sc, name, service.AuthModeStrict)
	c := dialAsCenter(t, sc, s.WsURL())
	good := protocol.ConfigurePayload{Registration: "current", Revision: 1, Key: "demo.mode", Value: "ok", Default: "each", Overridden: true}
	wrong := good
	wrong.Revision = 100
	for label, change := range map[string]func(*protocol.ConfigurePayload){
		"wrong registration": func(p *protocol.ConfigurePayload) { p.Registration = "old" },
		"no version":         func(p *protocol.ConfigurePayload) { p.Revision = 0 },
		"oversized":          func(p *protocol.ConfigurePayload) { p.Revision = 1 << 53 },
		"partial":            func(p *protocol.ConfigurePayload) { p.Registration = "" },
		"downgrade":          func(p *protocol.ConfigurePayload) { p.Registration = ""; p.Revision = 0 },
		"wrong default":      func(p *protocol.ConfigurePayload) { p.Default = "other" },
		"malformed reset":    func(p *protocol.ConfigurePayload) { p.Overridden = false },
	} {
		p := wrong
		change(&p)
		if _, err := sendConfigure(t, c, "settings-center", name, "", p); err == nil {
			t.Errorf("接受了 %s", label)
		}
	}
	missing := map[string]any{"key": good.Key, "default": "each", "overridden": true, "registration": "current", "revision": 123}
	if _, err := sendConfigure(t, c, "settings-center", name, "", missing); err == nil {
		t.Fatal("缺少 value 不能当作空值")
	}
	if _, err := sendConfigure(t, c, "settings-center", "other", "", wrong); err == nil {
		t.Fatal("投错服务的下发被接受")
	}
	seed, pub := newTestIdentity(t)
	sc.PutCard(protocol.ServiceCard{Name: "portal", Addr: sc.URL(), Pubkey: pub, Capabilities: []string{protocol.CapPortal}})
	waitRosterHas(t, s, "portal")
	admin := dialCapCaller(t, s.WsURL(), "portal", seed)
	claims := capClaims()
	claims.Iss = "portal"
	token := capToken(t, seed, claims)
	for _, cap := range []string{"", token} {
		if _, err := sendConfigure(t, admin, "portal", name, cap, wrong); err == nil {
			t.Fatal("其他连接不能代替中心推进版本")
		}
	}
	if len(applied()) != 0 {
		t.Fatalf("无效请求触发了回调 %v", applied())
	}
	if _, err := sendConfigure(t, admin, "portal", name, token, protocol.ConfigurePayload{Key: good.Key, Value: "local"}); err != nil {
		t.Fatal(err)
	}
	if _, err := sendConfigure(t, c, "settings-center", name, "", good); err != nil || !reflect.DeepEqual(applied(), []string{"local", "ok"}) {
		t.Fatalf("有效低序号被污染：%v %v", err, applied())
	}
}

func TestOrderedReconnectRejectsOldGeneration(t *testing.T) {
	const name = "ordered-reconnect"
	sc := startStubCenter(t)
	sc.orderSettings("old")
	s, applied := startConfigureService(t, sc, name, service.AuthModeStrict)
	c := dialAsCenter(t, sc, s.WsURL())
	p := protocol.ConfigurePayload{Registration: "old", Revision: 99, Key: "demo.mode", Value: "a", Default: "each", Overridden: true}
	if _, err := sendConfigure(t, c, "settings-center", name, "", p); err != nil {
		t.Fatal(err)
	}
	sc.orderSettings("new")
	sc.DropConnections()
	for until := time.Now().Add(5 * time.Second); len(sc.Registers()) < 2; {
		if time.Now().After(until) {
			t.Fatal("未重新注册")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if _, err := sendConfigure(t, c, "settings-center", name, "", p); err == nil {
		t.Fatal("未拒绝旧注册")
	}
	p.Registration, p.Revision, p.Value = "new", 1, "b"
	if _, err := sendConfigure(t, c, "settings-center", name, "", p); err != nil {
		t.Fatal(err)
	}
	p.Registration, p.Revision, p.Value = "old", 100, "late"
	if _, err := sendConfigure(t, c, "settings-center", name, "", p); err == nil || !reflect.DeepEqual(applied(), []string{"a", "b"}) {
		t.Fatalf("旧注册迟报 %v", applied())
	}
}

func TestOrderedSecretAcknowledgement(t *testing.T) {
	const name = "ordered-secret"
	sc := startStubCenter(t)
	sc.orderSettings("test")
	var calls atomic.Int32
	s := service.New(service.Config{Name: name, Center: sc.URL(), Listen: "127.0.0.1:0", KeyFile: "-", SecretFile: "-"})
	s.HandleSecret("token", func(value string) error {
		calls.Add(1)
		if value == "synthetic-refused" {
			return fmt.Errorf("包含输入 %s", value)
		}
		return nil
	})
	t.Cleanup(s.Shutdown)
	if err := s.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	c := dialAsCenter(t, sc, s.WsURL())
	p := protocol.ConfigurePayload{Registration: "test", Revision: 1, Key: "token", Value: "synthetic"}
	for range 2 {
		r, err := sendConfigure(t, c, "settings-center", name, "", p)
		if err != nil || r.Report == nil || r.Report.Set == nil || !*r.Report.Set || r.Report.Value != nil {
			t.Fatal("秘密项回执不符合要求")
		}
	}
	p.Revision, p.Value = 2, "synthetic-refused"
	for range 2 {
		_, err := sendConfigure(t, c, "settings-center", name, "", p)
		if err == nil || err.Error() != "invalid_argument: 秘密项未能应用" {
			t.Fatal("应脱敏拒绝回执")
		}
	}
	p.Revision, p.Value = 3, ""
	r, err := sendConfigure(t, c, "settings-center", name, "", p)
	if err != nil || r.Report == nil || r.Report.Set == nil || *r.Report.Set || r.Report.Value != nil || calls.Load() != 3 {
		t.Fatalf("清空秘密项或回调次数错误 %d", calls.Load())
	}
}

func TestOrderedEventChecksNeverReplay(t *testing.T) {
	const name = "ordered-check"
	sc := startStubCenter(t)
	sc.orderSettings("current")
	s, applied := startConfigureService(t, sc, name, service.AuthModeStrict)
	c := dialAsCenter(t, sc, s.WsURL())
	notify := func(reg string, rev uint64) {
		sc.Broadcast("settings", protocol.SettingsEventPayload{Cause: "set_setting", Service: name,
			Results: []protocol.SettingResult{{Key: "demo.mode", Registration: reg, Revision: rev, State: protocol.SettingUnconfirmed}}})
	}
	notify("previous", 999)
	notify("current", 5)
	notify("current", 4)
	for until := time.Now().Add(3 * time.Second); len(sc.Announcements()) == 0; {
		if time.Now().After(until) {
			t.Fatal("核对未回复")
		}
		time.Sleep(10 * time.Millisecond)
	}
	got := sc.Announcements()[0].P
	if got.State != protocol.SettingNotApplied || got.Value == nil || *got.Value != "each" || got.Revision != 5 || got.Registration != "current" {
		t.Fatalf("不应执行从未收到的设置 %+v", got)
	}
	p := protocol.ConfigurePayload{Registration: "current", Revision: 5, Key: "demo.mode", Value: "late", Default: "each", Overridden: true}
	if _, err := sendConfigure(t, c, "settings-center", name, "", p); err == nil {
		t.Fatal("确认未执行后，迟到的下发不得生效")
	}
	p.Revision, p.Value = 6, "next"
	if _, err := sendConfigure(t, c, "settings-center", name, "", p); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(applied(), []string{"next"}) {
		t.Fatalf("回调不符 %v", applied())
	}
}

func TestOrderedPullCannotReplayUnknown(t *testing.T) {
	const name = "ordered-pull"
	sc := startStubCenter(t)
	sc.orderSettings("current")
	s, applied := startConfigureService(t, sc, name, service.AuthModeStrict)
	// 未确认的设置在拉取时只能核对。已结束的版本、错误默认值都不得执行。
	view := protocol.SettingView{Key: "demo.mode", Registration: "current", Revision: 50, Value: "not-sent", Default: "each", Overridden: true}
	refresh := func(v protocol.SettingView) {
		sc.SetSettings(protocol.SettingsResult{Services: []protocol.ServiceSettings{{Service: name, Settings: []protocol.SettingView{v}}}})
		s.RefreshSettings(t.Context())
	}
	for _, state := range []string{protocol.SettingUnconfirmed, protocol.SettingNotApplied, protocol.SettingRejected, protocol.SettingApplied, protocol.SettingUndelivered} {
		view.State = state
		refresh(view)
	}
	if len(applied()) != 0 {
		t.Fatalf("核对时执行了业务 %v", applied())
	}
	view.Revision, view.State, view.Default = 100, protocol.SettingPending, "foreign"
	refresh(view)
	view.Revision, view.Value, view.Default = 51, "next", "each"
	refresh(view)
	refresh(view)
	c := dialAsCenter(t, sc, s.WsURL())
	p := protocol.ConfigurePayload{Registration: "current", Revision: view.Revision, Key: view.Key, Value: view.Value, Default: view.Default, Overridden: true}
	if _, err := sendConfigure(t, c, "settings-center", name, "", p); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(applied(), []string{"next"}) {
		t.Fatalf("无效快照抢占版本或重放回调 %v", applied())
	}
}

// 仅靠注册后的拉取也能分别推进各键。主动核对与正在运行的慢键不能相互阻塞。
func TestOrderedPullIndependentProgress(t *testing.T) {
	const name = "pull-parallel"
	sc := startStubCenter(t)
	sc.orderSettings("scope")
	s := service.New(service.Config{Name: name, Center: sc.URL(), Listen: "127.0.0.1:0", KeyFile: "-", SecretFile: "-"})
	t.Cleanup(s.Shutdown)
	slow, fast, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
	defer close(release)
	s.HandleSetting("slow", "base", func(string) error { close(slow); <-release; return nil })
	s.HandleSetting("fast", "base", func(string) error { close(fast); return nil })
	sc.SetSettings(protocol.SettingsResult{Services: []protocol.ServiceSettings{{Service: name, Settings: []protocol.SettingView{
		{Key: "slow", Registration: "scope", Revision: 1, State: protocol.SettingPending, Default: "base", Value: "slow", Overridden: true},
		{Key: "fast", Registration: "scope", Revision: 1, State: protocol.SettingPending, Default: "base", Value: "fast", Overridden: true},
	}}}})
	if err := s.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	for _, entered := range []chan struct{}{slow, fast} {
		select {
		case <-entered:
		case <-time.After(2 * time.Second):
			t.Fatal("同批拉取不应等待前一键的业务回调结束")
		}
	}
	for until := time.Now().Add(time.Second); s.SettingValue("fast") != "fast"; {
		if time.Now().After(until) {
			t.Fatal("快项未独立生效")
		}
		time.Sleep(time.Millisecond)
	}
}

func TestOrderedRefreshChecksMissedEvent(t *testing.T) {
	const name = "pull-check"
	sc := startStubCenter(t)
	sc.orderSettings("scope")
	s, applied := startConfigureService(t, sc, name, service.AuthModeStrict)
	c := dialAsCenter(t, sc, s.WsURL())
	p := protocol.ConfigurePayload{Registration: "scope", Revision: 7, Key: "demo.mode", Default: "each", Value: "once", Overridden: true}
	if _, err := sendConfigure(t, c, "settings-center", name, "", p); err != nil {
		t.Fatal(err)
	}
	// 没有发送 settings 事件。显式刷新须补报同一版本的执行结果。
	sc.SetSettings(protocol.SettingsResult{Services: []protocol.ServiceSettings{{Service: name, Settings: []protocol.SettingView{
		{Key: p.Key, Registration: p.Registration, Revision: p.Revision, State: protocol.SettingUnconfirmed, Default: p.Default, Value: p.Value, Overridden: true},
	}}}})
	s.RefreshSettings(t.Context())
	for until := time.Now().Add(3 * time.Second); len(sc.Announcements()) == 0; {
		if time.Now().After(until) {
			t.Fatal("刷新没有补报执行结果")
		}
		time.Sleep(5 * time.Millisecond)
	}
	got := sc.Announcements()[0].P
	if got.State != protocol.SettingApplied || got.Registration != p.Registration || got.Revision != p.Revision || got.Value == nil || *got.Value != p.Value || !reflect.DeepEqual(applied(), []string{"once"}) {
		t.Fatalf("核对不应重放业务 %+v %v", got, applied())
	}
}
