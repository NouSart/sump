// 骨架设置能力测试：configure 下发（校验/应用/拒绝）与注册后拉取兜底。
package tests

import (
	"context"
	"fmt"
	"log"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/service"
	"github.com/NouSart/sump/spv2"
)

// pushConfigure 以设置中心身份向服务地址推送一条 configure（单键）并取回执。
// strict：连接要用替身中心的密钥签 hello（公钥在 settings-center 名片里）。
func pushConfigure(t *testing.T, sc *stubCenter, addr, to string, p protocol.ConfigurePayload) error {
	t.Helper()
	c := dialAsCenter(t, sc, addr)
	f, err := spv2.NewCall("trace-cfg", spv2.ServiceRef("settings-center"), spv2.ServiceRef(to), "configure", p)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var out map[string]any
	return c.CallDecode(ctx, f, &out)
}

// newRecorder 返回线程安全的应用记录器。
func newRecorder() (func(v string) error, func() []string) {
	var mu sync.Mutex
	var got []string
	rec := func(v string) error {
		mu.Lock()
		got = append(got, v)
		mu.Unlock()
		return nil
	}
	snapshot := func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), got...)
	}
	return rec, snapshot
}

// TestSettingConfigure 验证：声明进名片、configure 单键应用、非法值被拒且保持旧值、未声明键被拒。
func TestSettingConfigure(t *testing.T) {
	sc := startStubCenter(t)
	logger := log.New(os.Stdout, "[svc-test] ", log.LstdFlags)

	recMode, gotMode := newRecorder()
	s := service.New(service.Config{
		Name:              "svc-s",
		Listen:            "127.0.0.1:0",
		Center:            sc.URL(),
		HeartbeatInterval: 100 * time.Millisecond,
		Logger:            logger,
	})
	s.HandleSetting("demo.mode", "each", func(v string) error {
		if v != "each" && v != "batch" {
			return fmt.Errorf("不接受值 %q（可选 each / batch）", v)
		}
		return recMode(v)
	})
	s.HandleSetting("demo.size", "10", func(v string) error { return recMode(v) })

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := s.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Shutdown)

	regs := sc.Registers()
	if len(regs) == 0 {
		t.Fatal("未收到注册")
	}
	if got := regs[0].Settings; len(got) != 2 || got[0].Key != "demo.mode" || got[0].Default != "each" || got[1].Key != "demo.size" || got[1].Default != "10" {
		t.Fatalf("名片设置声明不符: %+v", got)
	}
	if v := s.SettingValue("demo.mode"); v != "each" {
		t.Fatalf("未下发时 SettingValue 应为预设 each，实际 %q", v)
	}

	// 正常下发：立即应用并回执。
	if err := pushConfigure(t, sc, s.WsURL(), "svc-s", protocol.ConfigurePayload{Key: "demo.mode", Value: "batch", Default: "each", Overridden: true}); err != nil {
		t.Fatalf("configure 应成功: %v", err)
	}
	if v := s.SettingValue("demo.mode"); v != "batch" {
		t.Fatalf("生效值应为 batch，实际 %q", v)
	}
	if got := gotMode(); len(got) != 1 || got[0] != "batch" {
		t.Fatalf("应用回调记录不符: %+v", got)
	}

	// 非法值：拒绝、保持旧值。
	err := pushConfigure(t, sc, s.WsURL(), "svc-s", protocol.ConfigurePayload{Key: "demo.mode", Value: "nope", Default: "each", Overridden: true})
	if err == nil || !strings.Contains(err.Error(), "不接受值") || !strings.Contains(err.Error(), "demo.mode") {
		t.Fatalf("非法值应被拒绝并带上下文: %v", err)
	}
	if v := s.SettingValue("demo.mode"); v != "batch" {
		t.Fatalf("拒绝后应保持旧值 batch，实际 %q", v)
	}
	if got := gotMode(); len(got) != 1 {
		t.Fatalf("拒绝的值不应进入回调: %+v", got)
	}

	// 未声明键：拒绝。
	err = pushConfigure(t, sc, s.WsURL(), "svc-s", protocol.ConfigurePayload{Key: "ghost", Value: "x"})
	if err == nil || !strings.Contains(err.Error(), "未声明的设置项") {
		t.Fatalf("未声明键应被拒绝: %v", err)
	}
}

// TestSettingPullOnRegister 验证：注册成功后骨架自动拉取，只应用覆盖项；手动 RefreshSettings 幂等。
func TestSettingPullOnRegister(t *testing.T) {
	sc := startStubCenter(t)
	sc.SetSettings(protocol.SettingsResult{Services: []protocol.ServiceSettings{{
		Service: "svc-s",
		Settings: []protocol.SettingView{
			{Key: "demo.mode", Value: "batch", Default: "each", Overridden: true},
			{Key: "demo.plain", Value: "p", Default: "p"},
		},
	}}})
	logger := log.New(os.Stdout, "[svc-test] ", log.LstdFlags)

	recMode, gotMode := newRecorder()
	recPlain, gotPlain := newRecorder()
	s := service.New(service.Config{
		Name:              "svc-s",
		Listen:            "127.0.0.1:0",
		Center:            sc.URL(),
		HeartbeatInterval: 100 * time.Millisecond,
		Logger:            logger,
	})
	s.HandleSetting("demo.mode", "each", recMode)
	s.HandleSetting("demo.plain", "p", recPlain)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := s.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Shutdown)

	// 自动拉取：覆盖项应生效。
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if got := gotMode(); len(got) > 0 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if got := gotMode(); len(got) == 0 || got[0] != "batch" {
		t.Fatalf("注册后应自动拉取并应用覆盖项，实际 %+v", got)
	}
	if v := s.SettingValue("demo.mode"); v != "batch" {
		t.Fatalf("拉取后生效值应为 batch，实际 %q", v)
	}

	// 手动刷新：幂等（重复应用同一值，无副作用）。
	s.RefreshSettings(ctx)
	time.Sleep(100 * time.Millisecond)
	for _, v := range gotMode() {
		if v != "batch" {
			t.Fatalf("手动刷新只应重复应用覆盖值，实际 %+v", gotMode())
		}
	}

	// 非覆盖项不得被拉取应用。
	if got := gotPlain(); len(got) != 0 {
		t.Fatalf("非覆盖项不应被应用，实际 %+v", got)
	}
}

func holdNextSettingsReply(t *testing.T, sc *stubCenter) (<-chan struct{}, func()) {
	t.Helper()
	taken, release := make(chan struct{}), make(chan struct{})
	resume := sync.OnceFunc(func() { close(release) })
	t.Cleanup(resume)
	sc.mu.Lock()
	sc.beforeSettingsReply = func() {
		close(taken)
		<-release
	}
	sc.mu.Unlock()
	return taken, resume
}

func TestSettingPullPreservesNewerUpdates(t *testing.T) {
	sc := startStubCenter(t)
	set := func(items ...protocol.SettingView) {
		sc.SetSettings(protocol.SettingsResult{Services: []protocol.ServiceSettings{{
			Service: "svc-s", Settings: items,
		}}})
	}
	var old []protocol.SettingView
	for _, key := range []string{"changed", "same", "refreshed", "reset", "rejected", "other"} {
		old = append(old, protocol.SettingView{Key: key, Value: "old", Overridden: true})
	}
	set(old...)
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	s := service.New(service.Config{Name: "svc-s", Listen: "127.0.0.1:0", Center: sc.URL(), KeyFile: "-", SecretFile: "-"})
	t.Cleanup(s.Shutdown)
	taken, resume := holdNextSettingsReply(t, sc)
	finished := make(chan string, 1)
	for _, item := range old {
		s.HandleSetting(item.Key, "default", func(v string) error {
			if v == "invalid" {
				return fmt.Errorf("拒绝无效值")
			}
			if item.Key == "other" {
				finished <- v
			}
			return nil
		})
	}
	if err := s.Start(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case <-taken:
	case <-ctx.Done():
		t.Fatal("未收到注册后的设置拉取")
	}
	for key, value := range map[string]string{"changed": "new", "same": "default"} {
		if err := pushConfigure(t, sc, s.WsURL(), "svc-s", protocol.ConfigurePayload{Key: key, Value: value}); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.ApplySetting("rejected", "invalid"); err == nil {
		t.Fatal("应拒绝无效值")
	}
	set(protocol.SettingView{Key: "refreshed", Value: "new", Overridden: true}, protocol.SettingView{Key: "reset"})
	s.RefreshSettings(ctx)
	resume()
	select {
	case v := <-finished:
		if v != "old" {
			t.Fatalf("未发生变化的其他键应正常接收旧快照，得到 %q", v)
		}
	case <-ctx.Done():
		t.Fatal("旧快照未能逐键处理")
	}
	for key, want := range map[string]string{
		"changed": "new", "same": "default", "refreshed": "new", "reset": "default", "rejected": "old",
	} {
		if got := s.SettingValue(key); got != want {
			t.Errorf("%s 拉取后得到 %q，期望 %q", key, got, want)
		}
	}
	if _, rev := s.SettingSnapshot("same"); rev != 0 {
		t.Errorf("下发相同值不应增加生效版本，得到 %d", rev)
	}
}

func TestSettingPullDropsReplyAfterControlDisconnect(t *testing.T) {
	sc := startStubCenter(t)
	set := func(value string) {
		sc.SetSettings(protocol.SettingsResult{Services: []protocol.ServiceSettings{{
			Service: "svc-s", Settings: []protocol.SettingView{{Key: "mode", Value: value, Overridden: true}},
		}}})
	}
	set("ready")
	lb := &logBuffer{}
	s := service.New(service.Config{
		Name: "svc-s", Listen: "127.0.0.1:0", Center: sc.URL(), KeyFile: "-", SecretFile: "-",
		Logger: log.New(lb, "", 0),
	})
	record, values := newRecorder()
	s.HandleSetting("mode", "initial", record)
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	if err := s.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Shutdown)
	waitLogHas(t, lb, "mode=ready")

	// list_settings 走另一条连接，注册连接断开时仍有可能收到它的应答。
	set("stale")
	taken, resume := holdNextSettingsReply(t, sc)
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.RefreshSettings(ctx)
	}()
	select {
	case <-taken:
	case <-ctx.Done():
		t.Fatal("手动拉取未到达中心")
	}
	set("fresh")
	sc.DropConnections()
	waitLogHas(t, lb, "与设置中心连接断开")
	resume()
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal("旧拉取未返回")
	}
	waitLogHas(t, lb, "mode=fresh")
	if got := values(); len(got) != 2 || got[0] != "ready" || got[1] != "fresh" {
		t.Fatalf("重新注册前后收到额外配置: %v", got)
	}
}

// logBuffer 是并发安全的日志缓冲（读循环与测试并发写）。
type logBuffer struct {
	mu sync.Mutex
	b  strings.Builder
}

func (l *logBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *logBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// TestSettingsEventIgnored 验证：settings 事件是**已知协议事件**——骨架静默忽略，
// 不记“未知事件”（该分支只留给真正未知的事件类型），且不影响后续名册更新。
func TestSettingsEventIgnored(t *testing.T) {
	sc := startStubCenter(t)
	lb := &logBuffer{}
	s := service.New(service.Config{
		Name:              "svc-e",
		Listen:            "127.0.0.1:0",
		Center:            sc.URL(),
		HeartbeatInterval: 100 * time.Millisecond,
		Logger:            log.New(lb, "", 0),
	})
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := s.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Shutdown)

	sc.Broadcast("settings", protocol.SettingsEventPayload{
		Cause: "set_setting", Service: "svc-e",
		Results: []protocol.SettingResult{{Key: "k", Value: "v", OK: true}},
	})
	// 真正的未知事件仍应记日志（对照组），确保静默只针对 settings。
	sc.Broadcast("mystery_event", map[string]any{"x": 1})
	// 事件之后名册照常工作（版本要比已应用的高：骨架按版本单调应用名册，
	// 同版本却少了 svc-e 的快照会被当成旧数据丢弃）。
	sc.Broadcast("roster", protocol.RosterPayload{
		Services: []protocol.ServiceCard{
			{Name: "settings-center", Addr: sc.URL()},
			{Name: "svc-x", Addr: "ws://127.0.0.1:1/spv2"},
		},
		Revision: 3,
	})

	// 等**这条 roster 事件**真的到了再断言：len(Roster())==2 在启动回执之后就已经成立
	// （回执里是 settings-center + svc-e），它证明不了下面三条事件已被处理。事件在
	// 同一条连接的读循环里按序处理，svc-x 到了就说明前面的 settings / mystery_event
	// 都已处理完。
	waitRosterHas(t, s, "svc-x")
	if len(s.Roster()) != 2 {
		t.Fatalf("settings 事件后名册应照常更新: %+v", s.Roster())
	}
	if strings.Contains(lb.String(), "未知事件: settings") {
		t.Fatalf("settings 是已知事件，不应记为未知: %s", lb.String())
	}
	if !strings.Contains(lb.String(), "未知事件: mystery_event") {
		t.Fatalf("真正未知的事件仍应记日志: %s", lb.String())
	}
}
