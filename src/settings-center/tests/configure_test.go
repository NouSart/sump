package tests

// configure 下发测试：注册即全量下发、变更单键下发、结果以 settings 事件广播
// （受理回执不等待送达）；覆盖不可达服务（未送达）与服务拒绝两类失败。

import (
	"context"
	"log"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/spv2"
)

// stubService 是接收 configure 的最小服务替身：一个 SPv2 服务端。
type stubService struct {
	ln  net.Listener
	srv *http.Server

	reject atomic.Bool // 为真时对 configure 回错误（模拟服务拒绝）

	mu  sync.Mutex
	got []protocol.ConfigurePayload

	beforeNextReply func(*spv2.Call)
}

func startStubService(t *testing.T, name string, opts ...spv2.ServerOption) *stubService {
	t.Helper()
	srv, err := spv2.NewServer(spv2.Card{
		Protocol: spv2.ProtocolVersion, Name: name, Actor: spv2.ServiceRef(name),
		Version: "stub/1", Methods: []spv2.Method{{Name: "configure", Shape: spv2.ShapeCall}},
		Limits: spv2.Limits{MaxBody: 1 << 20},
	}, opts...)
	if err != nil {
		t.Fatal(err)
	}
	st := &stubService{}
	srv.Handle("configure", func(_ context.Context, call *spv2.Call) error {
		var p protocol.ConfigurePayload
		if err := call.Frame.DecodeBody(&p); err != nil {
			return call.ReplyError(spv2.CodeInvalidArgument, err.Error(), false, nil)
		}
		st.mu.Lock()
		st.got = append(st.got, p)
		before := st.beforeNextReply
		st.beforeNextReply = nil
		st.mu.Unlock()
		if before != nil {
			before(call)
			if call.Replied() {
				return nil
			}
		}
		if st.reject.Load() {
			return call.ReplyError(spv2.CodeInvalidArgument, "configure: 未声明的设置项 \"tool.notify_mode\"", false, nil)
		}
		return call.Reply(map[string]any{"ok": true})
	})
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	st.ln = ln
	mux := http.NewServeMux()
	mux.Handle("/spv2", srv.Handler())
	st.srv = &http.Server{Handler: mux}
	go func() { _ = st.srv.Serve(ln) }()
	t.Cleanup(func() { _ = st.srv.Close() })
	return st
}

func (s *stubService) URL() string { return "ws://" + s.ln.Addr().String() + "/spv2" }

// waitGot 等待至少 n 条 configure（超时失败）。
func (s *stubService) waitGot(t *testing.T, n int, timeout time.Duration) []protocol.ConfigurePayload {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		s.mu.Lock()
		got := append([]protocol.ConfigurePayload(nil), s.got...)
		s.mu.Unlock()
		if len(got) >= n {
			return got
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("等待 configure 超时（期望 %d 条）", n)
	return nil
}

// eventRecorder 收集中心广播的 settings 事件（挂在注册连接上）。
type eventRecorder struct {
	mu     sync.Mutex
	events []protocol.SettingsEventPayload
}

func (ev *eventRecorder) onEvent(f spv2.Frame) {
	if f.Type != spv2.TypeEvent || f.Method != protocol.TypeSettings {
		return
	}
	var p protocol.SettingsEventPayload
	if err := f.DecodeBody(&p); err != nil {
		return
	}
	ev.mu.Lock()
	ev.events = append(ev.events, p)
	ev.mu.Unlock()
}

func (ev *eventRecorder) wait(t *testing.T, n int, timeout time.Duration) []protocol.SettingsEventPayload {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		ev.mu.Lock()
		got := append([]protocol.SettingsEventPayload(nil), ev.events...)
		ev.mu.Unlock()
		if len(got) >= n {
			return got
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("等待 settings 事件超时（期望 %d 条）", n)
	return nil
}

// registerService 注册一个服务并收集中心广播的 settings 事件。
func registerService(t *testing.T, url, name, addr string, settings []protocol.Setting) (*spv2.Client, *eventRecorder) {
	t.Helper()
	events := &eventRecorder{}
	c := dialCenter(t, url, spv2.WithOnEvent(events.onEvent))
	registerNative(t, c, name, addr, "事件观察测试服务", settings)
	return c, events
}

// TestConfigurePush 验证：注册即全量下发（预设值）；set_setting / reset_setting 单键下发；
// 每一步的送达结果都以 settings 事件广播（cause 区分）。
func TestConfigurePush(t *testing.T) {
	s := startCenter(t, "svc-c")
	url := centerURL(s)

	stub := startStubService(t, "svc-c")
	_, events := registerService(t, url, "svc-c", stub.URL(), []protocol.Setting{{Key: "tool.notify_mode", Default: "each"}})

	// 注册即下发：预设值（未覆盖）。
	got := stub.waitGot(t, 1, 5*time.Second)
	if got[0].Key != "tool.notify_mode" || got[0].Value != "each" || got[0].Overridden {
		t.Fatalf("注册下发（预设）内容不符: %+v", got[0])
	}
	ev := events.wait(t, 1, 5*time.Second)
	if ev[0].Cause != "register" || ev[0].Service != "svc-c" || len(ev[0].Results) != 1 || !ev[0].Results[0].OK || ev[0].Results[0].Value != "each" {
		t.Fatalf("注册事件不符: %+v", ev[0])
	}

	// set_setting → configure（覆盖值 batch）+ 事件（cause=set_setting）
	if _, msg := callSettings(t, url, "set_setting", protocol.SetSettingPayload{Service: "svc-c", Key: "tool.notify_mode", Value: "batch"}); msg != "" {
		t.Fatalf("set_setting 失败: %s", msg)
	}
	got = stub.waitGot(t, 2, 5*time.Second)
	if got[1].Key != "tool.notify_mode" || got[1].Value != "batch" || !got[1].Overridden || got[1].Default != "each" {
		t.Fatalf("configure（覆盖）内容不符: %+v", got[1])
	}
	ev = events.wait(t, 2, 5*time.Second)
	if ev[1].Cause != "set_setting" || len(ev[1].Results) != 1 || !ev[1].Results[0].OK || ev[1].Results[0].Value != "batch" {
		t.Fatalf("设置变更事件不符: %+v", ev[1])
	}

	// reset_setting → configure（回落预设 each）
	if _, msg := callSettings(t, url, "reset_setting", protocol.ResetSettingPayload{Service: "svc-c", Key: "tool.notify_mode"}); msg != "" {
		t.Fatalf("reset_setting 失败: %s", msg)
	}
	got = stub.waitGot(t, 3, 5*time.Second)
	if got[2].Value != "each" || got[2].Overridden {
		t.Fatalf("configure（重置）内容不符: %+v", got[2])
	}
	ev = events.wait(t, 3, 5*time.Second)
	if ev[2].Cause != "reset_setting" || !ev[2].Results[0].OK || ev[2].Results[0].Value != "each" {
		t.Fatalf("重置事件不符: %+v", ev[2])
	}
}

func TestConfigureRechecksAfterHello(t *testing.T) {
	const name = "svc-hello-order"
	url := centerURL(startCenter(t, name))
	first, release := make(chan struct{}), make(chan struct{})
	resume := sync.OnceFunc(func() { close(release) })
	defer resume()
	var seen atomic.Bool
	stub := startStubService(t, name, spv2.WithHelloAuth(func(req spv2.HelloRequest) (string, bool) {
		if !seen.Swap(true) {
			close(first)
			<-release
		}
		return req.Actor.ID, true
	}))
	_, events := registerService(t, url, name, stub.URL(), []protocol.Setting{{Key: "mode", Default: "old"}})
	select {
	case <-first:
	case <-time.After(3 * time.Second):
		t.Fatal("未收到第一次握手")
	}
	if _, msg := callSettings(t, url, "set_setting", protocol.SetSettingPayload{Service: name, Key: "mode", Value: "new"}); msg != "" {
		t.Fatal(msg)
	}
	waitEventCause(t, events, "set_setting", 3*time.Second)
	resume()
	waitEventCause(t, events, "register", 3*time.Second)
	if got := configureForKey(stub, "mode"); len(got) != 1 || got[0].Value != "new" {
		t.Fatalf("握手期间被替代的配置不应再发出: %+v", got)
	}
}

func TestConfigureKeepsInFlightReport(t *testing.T) {
	const name = "svc-report-order"
	url := centerURL(startCenter(t, name))
	stub := startStubService(t, name)
	first, release := make(chan struct{}), make(chan struct{})
	resume := sync.OnceFunc(func() { close(release) })
	defer resume()
	stub.mu.Lock()
	stub.beforeNextReply = func(*spv2.Call) {
		close(first)
		<-release
	}
	stub.mu.Unlock()
	_, events := registerService(t, url, name, stub.URL(), []protocol.Setting{{Key: "mode", Default: "desired"}})
	select {
	case <-first:
	case <-time.After(3 * time.Second):
		t.Fatal("未收到首次下发")
	}
	if _, msg := callSettings(t, url, "report_setting", protocol.ReportSettingPayload{Service: name, Key: "mode", Value: "normalized", Seq: 2}); msg != "" {
		t.Fatal(msg)
	}
	resume()
	waitEventCause(t, events, "register", 3*time.Second)
	ss, msg := callSettings(t, url, "list_settings", protocol.SettingsListPayload{Service: name})
	if msg != "" {
		t.Fatal(msg)
	}
	if v := findSetting(t, ss, name, "mode"); v.Value != "desired" || v.Actual != "normalized" {
		t.Fatalf("配置成功回执不应覆盖发送期间的服务自报: %+v", v)
	}
}

func TestSecretRejectionKeepsValuePrivate(t *testing.T) {
	const name = "svc-secret-error"
	const sample = "test-value-should-stay-local"
	var logs syncBuffer
	url := centerURL(startCenterLog(t, log.New(&logs, "", 0), name))
	stub := startStubService(t, name)
	stub.mu.Lock()
	stub.beforeNextReply = func(call *spv2.Call) {
		// 模拟服务把错误输入写进自己的诊断消息。
		_ = call.ReplyError(spv2.CodeInvalidArgument, "无法读取 "+sample, false, nil)
	}
	stub.mu.Unlock()
	_, events := registerService(t, url, name, stub.URL(), []protocol.Setting{{Key: "credential", Secret: true}})
	if _, msg := callSettings(t, url, "set_setting", protocol.SetSettingPayload{Service: name, Key: "credential", Value: sample}); msg != "" {
		t.Fatal("提交秘密项失败")
	}
	ev := waitEventCause(t, events, "set_setting", 3*time.Second)
	for _, e := range ev {
		if e.Cause != "set_setting" {
			continue
		}
		if len(e.Results) != 1 || e.Results[0].OK || e.Results[0].Error == "" {
			t.Fatal("应保留秘密项下发失败的结果")
		}
		if e.Results[0].Value != "" || strings.Contains(e.Results[0].Error, sample) {
			t.Error("秘密项进入了设置事件")
		}
	}
	if strings.Contains(logs.String(), sample) {
		t.Error("秘密项进入了设置中心日志")
	}
}

func TestShutdownCancelsPendingConfigure(t *testing.T) {
	const name = "svc-shutdown"
	center := startCenter(t, name)
	stub := startStubService(t, name)
	connected := make(chan (<-chan struct{}), 1)
	release := make(chan struct{})
	defer close(release)
	stub.mu.Lock()
	stub.beforeNextReply = func(call *spv2.Call) {
		connected <- call.EventSender().ConnectionDone()
		<-release
	}
	stub.mu.Unlock()
	registerService(t, centerURL(center), name, stub.URL(), []protocol.Setting{{Key: "first"}, {Key: "next"}})
	var disconnected <-chan struct{}
	select {
	case disconnected = <-connected:
	case <-time.After(3 * time.Second):
		t.Fatal("未收到下发")
	}
	if err := center.Shutdown(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-disconnected:
	case <-time.After(time.Second):
		t.Fatal("设置中心关停后对端仍在等待配置连接断开")
	}
	if got := configureForKey(stub, "next"); len(got) != 0 {
		t.Fatal("关停后不应继续下发")
	}
}

// 先让服务收到注册默认值，等新值已确认，再让旧调用断线或交回迟到的成功回执。
func TestConfigureKeepsNewerPush(t *testing.T) {
	for _, scenario := range []string{"retry", "late_reply"} {
		t.Run(scenario, func(t *testing.T) {
			const name = "svc-order"
			url := centerURL(startCenter(t, name))
			stub := startStubService(t, name)
			first, release := make(chan struct{}), make(chan struct{})
			resume := sync.OnceFunc(func() { close(release) })
			defer resume()
			stub.mu.Lock()
			stub.beforeNextReply = func(call *spv2.Call) {
				close(first)
				<-release
				if scenario == "retry" {
					_ = call.Close()
				}
			}
			stub.mu.Unlock()
			_, events := registerService(t, url, name, stub.URL(), []protocol.Setting{
				{Key: "mode", Default: "old"}, {Key: "other", Default: "keep"},
			})
			select {
			case <-first:
			case <-time.After(3 * time.Second):
				t.Fatal("未收到注册下发")
			}
			if _, msg := callSettings(t, url, "set_setting", protocol.SetSettingPayload{Service: name, Key: "mode", Value: "new"}); msg != "" {
				t.Fatal(msg)
			}
			ev := events.wait(t, 1, 3*time.Second)[0]
			if ev.Cause != "set_setting" || len(ev.Results) != 1 || !ev.Results[0].OK || ev.Results[0].Value != "new" {
				t.Fatalf("新值尚未确认: %+v", ev)
			}
			if got := configureForKey(stub, "mode"); len(got) != 2 || got[0].Value != "old" || got[1].Value != "new" {
				t.Fatalf("旧回执释放前的推送顺序异常: %+v", got)
			}
			resume()
			history := waitEventCause(t, events, "register", 5*time.Second)
			for _, event := range history {
				if event.Cause == "register" && (len(event.Results) != 1 || event.Results[0].Key != "other" || !event.Results[0].OK) {
					t.Errorf("旧批次的面板事件应只包含仍有效的键: %+v", event.Results)
				}
			}
			if got := configureForKey(stub, "mode"); len(got) != 2 {
				t.Errorf("新值确认后仍下发旧值: %+v", got)
			}
			if got := configureForKey(stub, "other"); len(got) != 1 || got[0].Value != "keep" {
				t.Errorf("其他键应继续下发一次: %+v", got)
			}
			res, msg := callSettings(t, url, "list_settings", protocol.SettingsListPayload{Service: name})
			if msg != "" {
				t.Fatal(msg)
			}
			if v := findSetting(t, res, name, "mode"); v.Value != "new" || !v.Reported || v.Actual != "new" {
				t.Errorf("旧回执不应回退已确认的设置，目标值 %q，实际值 %q", v.Value, v.Actual)
			}
		})
	}
}

// TestRegisterPushAll 验证：重注册（服务重启）时中心全量下发**生效值**（覆盖 ?? 预设）。
func TestRegisterPushAll(t *testing.T) {
	s := startCenter(t, "svc-p")
	url := centerURL(s)

	stub := startStubService(t, "svc-p")
	settings := []protocol.Setting{
		{Key: "tool.notify_mode", Default: "each"},
		{Key: "tool.timeout_ms", Default: "60000"},
	}
	c1, _ := registerService(t, url, "svc-p", stub.URL(), settings)
	got := stub.waitGot(t, 2, 5*time.Second)
	if got[0].Key != "tool.notify_mode" || got[0].Value != "each" || got[1].Key != "tool.timeout_ms" || got[1].Value != "60000" {
		t.Fatalf("首次注册应全量下发预设值: %+v", got)
	}

	// 写覆盖：mode=batch（触发单键下发）。
	if _, msg := callSettings(t, url, "set_setting", protocol.SetSettingPayload{Service: "svc-p", Key: "tool.notify_mode", Value: "batch"}); msg != "" {
		t.Fatalf("set_setting 失败: %s", msg)
	}
	stub.waitGot(t, 3, 5*time.Second)

	// 模拟重启：断开旧连接、重新注册（名片与声明都不变）→ 仍应全量下发生效值。
	_ = c1.Close()
	registerService(t, url, "svc-p", stub.URL(), settings)
	got = stub.waitGot(t, 5, 5*time.Second)
	if got[3].Key != "tool.notify_mode" || got[3].Value != "batch" || !got[3].Overridden {
		t.Fatalf("重注册应下发覆盖值: %+v", got[3])
	}
	if got[4].Key != "tool.timeout_ms" || got[4].Value != "60000" || got[4].Overridden {
		t.Fatalf("重注册应下发预设值: %+v", got[4])
	}
}

// TestSelfSettings 验证：设置中心自身也是服务——两项声明、非法值下发失败（事件 ok=false），
// 合法值本地生效（事件 ok=true，list_settings 显示覆盖）。
func TestSelfSettings(t *testing.T) {
	s := startCenter(t, "svc-obs")
	url := centerURL(s)

	// 未注册的连接收不到广播：用注册服务作为观察者。
	_, events := registerService(t, url, "svc-obs", "ws://127.0.0.1:1/spv2", nil)

	res, msg := callSettings(t, url, "list_settings", protocol.SettingsListPayload{Service: "settings-center"})
	if msg != "" {
		t.Fatalf("list_settings 失败: %s", msg)
	}
	if len(res.Services) != 1 || len(res.Services[0].Settings) != 4 {
		t.Fatalf("中心应声明四个设置项: %+v", res)
	}
	if res.Services[0].Settings[0].Key != "sweep_ms" || res.Services[0].Settings[0].Value != "5000" {
		t.Fatalf("sweep_ms 预设不符: %+v", res.Services[0].Settings[0])
	}
	if res.Services[0].Settings[1].Key != "heartbeat_fallback_ms" || res.Services[0].Settings[1].Value != "15000" {
		t.Fatalf("heartbeat_fallback_ms 预设不符: %+v", res.Services[0].Settings[1])
	}
	// 后两项是只读项：启动参数带起来的（换它要重启），进面板只为看得见
	for _, i := range []int{2, 3} {
		if it := res.Services[0].Settings[i]; !it.ReadOnly {
			t.Fatalf("第 %d 项应是只读项: %+v", i, it)
		}
	}
	if it := res.Services[0].Settings[2]; it.Key != "addr" || it.Value != "127.0.0.1:0" {
		t.Fatalf("addr 只读项应显示启动值: %+v", it)
	}
	if _, msg := callSettings(t, url, "set_setting", protocol.SetSettingPayload{Service: "settings-center", Key: "addr", Value: "0.0.0.0:1"}); msg == "" || !strings.Contains(msg, "只读") {
		t.Fatalf("改中心的只读项应被拒: %s", msg)
	}

	// 非法值：写入成功（受理回执），但本地应用失败 → 事件 ok=false。
	if _, msg := callSettings(t, url, "set_setting", protocol.SetSettingPayload{Service: "settings-center", Key: "sweep_ms", Value: "abc"}); msg != "" {
		t.Fatalf("set_setting 本身应成功（应用结果走事件）: %s", msg)
	}
	ev := events.wait(t, 1, 5*time.Second)
	if ev[0].Cause != "set_setting" || ev[0].Service != "settings-center" || len(ev[0].Results) != 1 || ev[0].Results[0].OK || !strings.Contains(ev[0].Results[0].Error, "≥100") {
		t.Fatalf("非法值应回 ok=false 并带原因: %+v", ev[0])
	}

	// 合法值：本地生效。
	if _, msg := callSettings(t, url, "set_setting", protocol.SetSettingPayload{Service: "settings-center", Key: "sweep_ms", Value: "250"}); msg != "" {
		t.Fatalf("set_setting 失败: %s", msg)
	}
	ev = events.wait(t, 2, 5*time.Second)
	if !ev[1].Results[0].OK || ev[1].Results[0].Value != "250" {
		t.Fatalf("合法值应回 ok=true: %+v", ev[1])
	}
	res, msg = callSettings(t, url, "list_settings", protocol.SettingsListPayload{Service: "settings-center"})
	if msg != "" || res.Services[0].Settings[0].Value != "250" || !res.Services[0].Settings[0].Overridden {
		t.Fatalf("中心设置视图应显示覆盖: %+v / %s", res, msg)
	}
}

// syncBuffer 是并发安全的日志缓冲（推送发生在后台 goroutine）。
type syncBuffer struct {
	mu sync.Mutex
	b  strings.Builder
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// TestConfigurePushRejected 验证：服务对 configure 回错误（明确拒绝）时，
// 中心把这次下发记为“未生效”（原因是服务的拒绝理由、不重试）；
// set_setting 本身仍成功（受理回执不等待送达结果）。
func TestConfigurePushRejected(t *testing.T) {
	var buf syncBuffer
	s := startCenterLog(t, log.New(&buf, "[center-test] ", 0), "svc-r")
	url := centerURL(s)

	stub := startStubService(t, "svc-r")
	registerService(t, url, "svc-r", stub.URL(), []protocol.Setting{{Key: "tool.notify_mode", Default: "each"}})
	stub.waitGot(t, 1, 5*time.Second) // 注册全量下发先成功（此时未拒绝）

	// 之后服务开始拒绝：中心接受写入（受理回执不等待送达），下发记为未生效。
	stub.reject.Store(true)
	if _, msg := callSettings(t, url, "set_setting", protocol.SetSettingPayload{Service: "svc-r", Key: "tool.notify_mode", Value: "batch"}); msg != "" {
		t.Fatalf("set_setting 应成功（受理回执不等待送达）: %s", msg)
	}
	stub.waitGot(t, 2, 5*time.Second)

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		logText := buf.String()
		if strings.Contains(logText, "推送未生效") && strings.Contains(logText, "未声明的设置项") {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("中心应记录下发未生效（含服务给出的原因）；实际日志: %s", buf.String())
}

// TestSetWhenOffline 验证“受理不等待送达”的边界：目标服务不可达时，
// set 受理回执**立即**返回（不等待下发重试）；下发经有界重试失败后，
// 以 settings 事件回传 ok=false（未送达 + 原因）。
func TestSetWhenOffline(t *testing.T) {
	s := startCenter(t, "svc-off")
	url := centerURL(s)

	// 名片地址指向死端口：中心一切下发都会失败（服务自身连接仍正常）。
	_, events := registerService(t, url, "svc-off", "ws://127.0.0.1:1/spv2", []protocol.Setting{{Key: "k", Default: "d"}})

	// 1) 注册下发经重试后失败 → 事件 ok=false（未送达）。
	ev := events.wait(t, 1, 15*time.Second)
	if ev[0].Cause != "register" || len(ev[0].Results) != 1 || ev[0].Results[0].OK || !strings.Contains(ev[0].Results[0].Error, "未送达") {
		t.Fatalf("不可达服务的注册下发应回 ok=false（未送达）: %+v", ev[0])
	}

	// 2) set：受理回执立即返回（远早于下发重试链），视图显示覆盖已落盘。
	start := time.Now()
	res, msg := callSettings(t, url, "set_setting", protocol.SetSettingPayload{Service: "svc-off", Key: "k", Value: "v"})
	elapsed := time.Since(start)
	if msg != "" {
		t.Fatalf("set_setting 应被受理（不等待送达）: %s", msg)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("受理回执不应等待下发重试，耗时 %v", elapsed)
	}
	if len(res.Services) != 1 || len(res.Services[0].Settings) != 1 || res.Services[0].Settings[0].Value != "v" || !res.Services[0].Settings[0].Overridden {
		t.Fatalf("受理后视图应显示覆盖值: %+v", res)
	}

	// 3) 下发失败 → 事件回传 ok=false（未送达 + 原因）。
	ev = events.wait(t, 2, 15*time.Second)
	if ev[1].Cause != "set_setting" || len(ev[1].Results) != 1 || ev[1].Results[0].OK || !strings.Contains(ev[1].Results[0].Error, "未送达") {
		t.Fatalf("不可达服务的 set 下发应回 ok=false（未送达）: %+v", ev[1])
	}
}
