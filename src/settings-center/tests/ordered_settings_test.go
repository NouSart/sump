package tests

import (
	"context"
	"errors"
	"io"
	"log"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/service"
	"github.com/NouSart/sump/settings-center/server"
	"github.com/NouSart/sump/spv2"
)

func orderedPeer(t *testing.T, h *centerHarness, name string) *service.Service {
	t.Helper()
	s := service.New(service.Config{
		Name: name, Center: centerURL(h), Listen: "127.0.0.1:0", Logger: log.New(io.Discard, "", 0),
		EnrollFile: h.res.TokenPaths[name], KeyFile: filepath.Join(t.TempDir(), "test.key"), SecretFile: "-",
	})
	t.Cleanup(s.Shutdown)
	return s
}

func readOrdered(t *testing.T, c *spv2.Client, service, key string) protocol.SettingView {
	t.Helper()
	var res protocol.SettingsResult
	if err := callCenter(t, c, "list_settings", protocol.SettingsListPayload{Service: service}, &res); err != nil {
		t.Fatal(err)
	}
	return findSetting(t, res, service, key)
}

func waitState(t *testing.T, c *spv2.Client, name, key, state string) protocol.SettingView {
	t.Helper()
	for until := time.Now().Add(3 * time.Second); ; {
		v := readOrdered(t, c, name, key)
		if v.State == state && v.Registration != "" && v.Revision > 0 {
			return v
		}
		if time.Now().After(until) {
			t.Fatalf("等待 %s.%s=%s 超时，当前 %s，序号 %d", name, key, state, v.State, v.Revision)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func setOrdered(t *testing.T, c *spv2.Client, name, key, value string) protocol.SettingView {
	t.Helper()
	var res protocol.SettingsResult
	if err := callCenterAsAdmin(t, c, "set_setting", protocol.SetSettingPayload{Service: name, Key: key, Value: value}, &res); err != nil {
		t.Fatal(err)
	}
	v := findSetting(t, res, name, key)
	if v.State != protocol.SettingPending || v.Registration == "" || v.Revision == 0 {
		t.Fatalf("缺少受理标识 %q %d", v.State, v.Revision)
	}
	return v
}

func waitStarted(t *testing.T, ch <-chan struct{}) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(3 * time.Second):
		t.Fatal("回调未进入")
	}
}

// 注册时的并发也要验证。故意不释放慢键，同时从注册服务、中心快照和另一服务观察快键。
func TestIndependentConfigureProgress(t *testing.T) {
	h := startCenter(t, "one", "other", "watch")
	c := dialCenter(t, centerURL(h))
	_, events := registerService(t, centerURL(h), "watch", "ws://127.0.0.1:1/spv2", nil)
	slow, release := make(chan struct{}), make(chan struct{})
	resume := sync.OnceFunc(func() { close(release) })
	defer resume()
	one := orderedPeer(t, h, "one")
	var fastCalls, slowCalls atomic.Int32
	one.HandleSetting("slow", "a", func(v string) error {
		if slowCalls.Add(1) == 1 {
			close(slow)
		}
		<-release
		return nil
	})
	one.HandleSetting("fast", "b", func(string) error { fastCalls.Add(1); return nil })
	if err := one.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	waitStarted(t, slow)
	first := waitState(t, c, "one", "fast", protocol.SettingApplied)
	if first.Actual != "b" || !first.Reported || fastCalls.Load() != 1 || readOrdered(t, c, "one", "slow").State != protocol.SettingPending {
		t.Fatal("慢键阻塞注册对齐，或者推送与拉取重复执行")
	}
	setOrdered(t, c, "one", "fast", "next")
	if v := waitState(t, c, "one", "fast", protocol.SettingApplied); v.Actual != "next" || one.SettingValue("fast") != "next" || fastCalls.Load() != 2 {
		t.Fatal("独立键不能在慢键之前完成")
	}
	other := orderedPeer(t, h, "other")
	other.HandleSetting("slow", "default", nil)
	if err := other.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	waitState(t, c, "other", "slow", protocol.SettingApplied)
	setOrdered(t, c, "other", "slow", "ready")
	if v := waitState(t, c, "other", "slow", protocol.SettingApplied); v.Actual != "ready" || other.SettingValue("slow") != "ready" {
		t.Fatal("跨服务同名键不应互相阻塞")
	}
	resume()
	waitState(t, c, "one", "slow", protocol.SettingApplied)
	if fastCalls.Load() != 2 || slowCalls.Load() != 1 {
		t.Fatal("注册拉取与下发重复应用")
	}
	for until := time.Now().Add(3 * time.Second); ; {
		events.mu.Lock()
		logged := append([]protocol.SettingsEventPayload(nil), events.events...)
		events.mu.Unlock()
		for _, ev := range logged {
			if ev.Service == "one" && ev.Cause == "register" {
				if len(ev.Results) != 1 || ev.Results[0].Key != "slow" {
					t.Fatalf("早完成的旧快项不得回到后续事件 %+v", ev.Results)
				}
				return
			}
		}
		if time.Now().After(until) {
			t.Fatal("缺少本服务的汇总事件")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestOrderedActualAndRejection(t *testing.T) {
	const name = "state"
	h := startCenter(t, name)
	c := dialCenter(t, centerURL(h))
	s := orderedPeer(t, h, name)
	var calls atomic.Int32
	s.HandleSetting("mode", "base", func(v string) error {
		calls.Add(1)
		if v == "reject" {
			return errors.New("invalid mode")
		}
		return nil
	})
	if err := s.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	last := waitState(t, c, name, "mode", protocol.SettingApplied)
	current := "base"
	for i, value := range []string{"A", "B", "A", "A", "reject", "", "reject"} {
		accepted := setOrdered(t, c, name, "mode", value)
		state := protocol.SettingApplied
		if value == "reject" {
			state = protocol.SettingRejected
		} else {
			current = value
		}
		row := waitState(t, c, name, "mode", state)
		if row.Revision <= last.Revision || row.Revision != accepted.Revision || row.Registration != last.Registration ||
			!row.Overridden || !row.Reported || row.Value != value || row.Actual != current || s.SettingValue("mode") != current || calls.Load() != int32(i+2) {
			t.Fatalf("提交 %q, 实际 %+v, 服务 %q, 回调 %d", value, row, s.SettingValue("mode"), calls.Load())
		}
		last = row
	}
	// 受理值和实际值不同，刷新不能重复执行拒绝的回调。
	s.RefreshSettings(t.Context())
	if calls.Load() != 8 {
		t.Fatalf("拉取重复执行 %d", calls.Load())
	}
	if err := callCenterAsAdmin(t, c, "reset_setting", protocol.ResetSettingPayload{Service: name, Key: "mode"}, nil); err != nil {
		t.Fatal(err)
	}
	if v := waitState(t, c, name, "mode", protocol.SettingApplied); v.Overridden || v.Actual != "base" || calls.Load() != 9 {
		t.Fatalf("重置错误 %+v", v)
	}
}

func TestOrderedTimeoutRecoversWithoutReplay(t *testing.T) {
	const name = "late-apply"
	h := startCenter(t, name, "observer")
	c := dialCenter(t, centerURL(h))
	_, events := registerService(t, centerURL(h), "observer", "ws://127.0.0.1:1/spv2", nil)
	s := orderedPeer(t, h, name)
	start, release := make(chan struct{}), make(chan struct{})
	resume := sync.OnceFunc(func() { close(release) })
	defer resume()
	var calls atomic.Int32
	s.HandleSetting("mode", "base", func(v string) error {
		if v == "delayed" {
			if calls.Add(1) == 1 {
				close(start)
			}
			<-release
		}
		return nil
	})
	s.HandleSetting("unrelated", "base", nil)
	if err := s.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	waitState(t, c, name, "mode", protocol.SettingApplied)
	waitState(t, c, name, "unrelated", protocol.SettingApplied)
	if err := s.ApplySetting("unrelated", "local"); err != nil {
		t.Fatal(err)
	}
	accepted := setOrdered(t, c, name, "mode", "delayed")
	waitStarted(t, start)
	recorded := waitEventCause(t, events, "set_setting", 8*time.Second)
	ev := recorded[len(recorded)-1]
	if len(ev.Results) != 1 || ev.Results[0].State != protocol.SettingUnconfirmed || ev.Results[0].OK {
		t.Fatalf("超时错误 %+v", ev)
	}
	pending := readOrdered(t, c, name, "mode")
	if pending.State != protocol.SettingUnconfirmed || pending.Reported || pending.Value != "delayed" || s.SettingValue("mode") != "base" {
		t.Fatalf("未确认被当作成功 %+v", pending)
	}
	resume()
	resolved := waitState(t, c, name, "mode", protocol.SettingApplied)
	if !resolved.Reported || resolved.Actual != "delayed" || resolved.Revision != accepted.Revision || calls.Load() != 1 || s.SettingValue("mode") != "delayed" {
		t.Fatalf("未恢复或发生重放 %+v calls=%d", resolved, calls.Load())
	}
	if row := readOrdered(t, c, name, "unrelated"); row.Actual != "base" || s.SettingValue("unrelated") != "local" {
		t.Fatal("泄漏或改写了无关的本地设置")
	}
}

func TestOrderedCenterRestart(t *testing.T) {
	const name = "restart-peer"
	h := startCenter(t, name)
	addr := h.Addr()
	s := orderedPeer(t, h, name)
	s.HandleSetting("mode", "base", nil)
	if err := s.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	c := dialCenter(t, centerURL(h))
	waitState(t, c, name, "mode", protocol.SettingApplied)
	for _, value := range []string{"A", "B", "C"} {
		setOrdered(t, c, name, "mode", value)
		waitState(t, c, name, "mode", protocol.SettingApplied)
	}
	previous := readOrdered(t, c, name, "mode")
	old := dialSigned(t, s.WsURL(), centerAdminIssuer, h.centerSeed(t))
	if _, err := old.Hello(t.Context(), spv2.ServiceRef(centerAdminIssuer), spv2.ServiceRef(name)); err != nil {
		t.Fatal(err)
	}
	if err := h.Shutdown(); err != nil {
		t.Fatal(err)
	}
	restarted, err := server.Start(server.Config{Addr: addr, SettingsPath: filepath.Join(h.dir, "settings.json"), EnrollmentPath: h.res.ManifestPath, KeyFile: h.keyPath}, log.New(io.Discard, "", 0))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = restarted.Shutdown() })
	url := centerURL(restarted)
	waitInRoster(t, url, name, true, 6*time.Second)
	fresh := dialCenter(t, url)
	row := waitState(t, fresh, name, "mode", protocol.SettingApplied)
	if row.Registration == previous.Registration || row.Revision >= previous.Revision || row.Value != "C" || row.Actual != "C" {
		t.Fatalf("中心重启未建立新作用域 %+v", row)
	}
	if err := s.ApplySetting("mode", "runtime"); err != nil {
		t.Fatal(err)
	}
	f, err := spv2.NewCall(spv2.NewID(), spv2.ServiceRef(centerAdminIssuer), spv2.ServiceRef(name), "configure", protocol.ConfigurePayload{
		Registration: previous.Registration, Revision: previous.Revision + 1, Key: "mode", Default: "base", Value: "late", Overridden: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	if response, err := old.Call(ctx, f); err == nil || response.Error == nil || response.Error.Code != spv2.CodeConflict || s.SettingValue("mode") != "runtime" {
		t.Fatalf("旧下发越过了重新注册 %v", err)
	}
	setOrdered(t, fresh, name, "mode", "new")
	if got := waitState(t, fresh, name, "mode", protocol.SettingApplied); got.Actual != "new" || s.SettingValue("mode") != "new" {
		t.Fatal("新中心低版本未生效")
	}
}

// 少传字段或传 null 不能等价于用户主动清空。尤其不能误删秘密项。
func TestOrderedMissingValueCannotClear(t *testing.T) {
	const name = "required-value"
	h := startCenter(t, name)
	c := dialCenter(t, centerURL(h))
	s := orderedPeer(t, h, name)
	var calls atomic.Int32
	s.HandleSecret("token", func(v string) error { calls.Add(1); return nil })
	if err := s.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	setOrdered(t, c, name, "token", "fixture")
	before := waitState(t, c, name, "token", protocol.SettingApplied)
	if !before.Set || calls.Load() != 1 {
		t.Fatal("尚未提交初始值")
	}
	for _, input := range []map[string]any{
		{"service": name, "key": "token"},
		{"service": name, "key": "token", "value": nil},
		{"service": name, "key": "token", "value": 123},
	} {
		if err := callCenterAsAdmin(t, c, "set_setting", input, nil); err == nil {
			t.Fatal("接受了缺失或格式错误的 value")
		}
	}
	after := readOrdered(t, c, name, "token")
	if after.Revision != before.Revision || !after.Set || calls.Load() != 1 {
		t.Fatal("无效输入改变了设置或触发回调")
	}
	setOrdered(t, c, name, "token", "")
	if v := waitState(t, c, name, "token", protocol.SettingApplied); v.Set || calls.Load() != 2 {
		t.Fatal("显式空串未能清空")
	}
}

// 多个独立请求从同一连接并发到达，最终结果按中心返回的受理序号判断，
// 不依赖 goroutine 调度、发送顺序或响应抵达顺序。
func TestOrderedConcurrentSetAndReset(t *testing.T) {
	const name = "concurrent-write"
	h := startCenter(t, name)
	c := dialCenter(t, centerURL(h))
	s := orderedPeer(t, h, name)
	var active atomic.Int32
	var overlap atomic.Bool
	s.HandleSetting("mode", "base", func(v string) error {
		if active.Add(1) != 1 {
			overlap.Store(true)
		}
		defer active.Add(-1)
		return nil
	})
	if err := s.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	initial := waitState(t, c, name, "mode", protocol.SettingApplied)
	const n = 24
	type result struct {
		out protocol.SettingsResult
		err error
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	var answers [n]result
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range n {
		method := "set_setting"
		var p any = protocol.SetSettingPayload{Service: name, Key: "mode", Value: strconv.Itoa(i)}
		if i%3 == 0 {
			method, p = "reset_setting", protocol.ResetSettingPayload{Service: name, Key: "mode"}
		}
		f := newCenterCall(t, c, method, p)
		f.Cap = h.adminToken(t)
		wg.Go(func() {
			<-start
			answers[i].err = c.CallDecode(ctx, f, &answers[i].out)
		})
	}
	close(start)
	wg.Wait()
	seen := make(map[uint64]bool)
	newest := initial
	for i, a := range answers {
		if a.err != nil {
			t.Fatal(a.err)
		}
		row := findSetting(t, a.out, name, "mode")
		want := strconv.Itoa(i)
		if i%3 == 0 {
			want = "base"
		}
		if row.Registration != initial.Registration || row.Revision <= initial.Revision || seen[row.Revision] || row.State != protocol.SettingPending || row.Value != want || row.Overridden != (i%3 != 0) {
			t.Fatalf("第 %d 次受理的版本或目标值不匹配: %+v", i, row)
		}
		seen[row.Revision] = true
		if row.Revision > newest.Revision {
			newest = row
		}
	}
	row := waitState(t, c, name, "mode", protocol.SettingApplied)
	if row.Revision != newest.Revision || row.Value != newest.Value || row.Overridden != newest.Overridden || !row.Reported || row.Actual != newest.Value || s.SettingValue("mode") != newest.Value || overlap.Load() {
		t.Fatalf("并发设置时最终值不一致或同键回调重叠: %+v，最新受理 %+v", row, newest)
	}
}

// 直接向实际中心发送省略字段和显式零值，检查解码、注册归属与序号是否一致。
func TestOrderedReportPresence(t *testing.T) {
	const name = "report-presence"
	h := startCenter(t, name)
	c := dialCenter(t, centerURL(h))
	reg := protocol.RegisterPayload{Name: name, Addr: "ws://127.0.0.1:1/spv2", SettingOrder: true,
		Settings: []protocol.Setting{{Key: "mode", ReadOnly: true}, {Key: "token", Secret: true, Set: true}}}
	fillRegister(t, c, &reg)
	f, err := spv2.NewCall(spv2.NewID(), spv2.ServiceRef(name), spv2.ServiceRef("settings-center"), "register", reg)
	if err != nil {
		t.Fatal(err)
	}
	var roster protocol.RosterPayload
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := c.CallDecode(ctx, f, &roster); err != nil || roster.SettingRegistration == "" {
		t.Fatalf("未协商设置版本: %v", err)
	}
	for _, tc := range []struct {
		key, field string
		zero       any
	}{{"mode", "value", ""}, {"token", "set", false}} {
		p := map[string]any{"service": name, "key": tc.key, "registration": roster.SettingRegistration, "seq": int64(2)}
		for range 2 {
			if err := callCenter(t, c, "report_setting", p, nil); err == nil {
				t.Errorf("%s 采纳了缺失或空的快照字段", tc.key)
			}
			p[tc.field] = nil
		}
		if v := readOrdered(t, c, name, tc.key); v.Reported || v.Set != v.Secret {
			t.Fatalf("缺少快照改变了实际值 %+v", v)
		}
		// 无效上报也不能占用序号。
		p["seq"], p[tc.field] = int64(1), tc.zero
		if err := callCenter(t, c, "report_setting", p, nil); err != nil {
			t.Fatal(err)
		}
		if v := readOrdered(t, c, name, tc.key); v.Reported == v.Secret || v.Actual != "" || v.Set {
			t.Fatalf("明确零值没有生效 %+v", v)
		}
	}
}
