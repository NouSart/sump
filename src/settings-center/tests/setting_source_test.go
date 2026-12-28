package tests

import (
	"io"
	"log"
	"path/filepath"
	"testing"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/service"
	"github.com/NouSart/sump/spv2"
)

// 同一测试进程内创建两个独立的 service 实例，复用服务名、注册令牌和密钥文件。
func TestAnnounceAfterServiceRestart(t *testing.T) {
	const name = "svc-instance"
	h := startCenter(t, name, "svc-watcher")
	url := centerURL(h)
	_, events := registerService(t, url, "svc-watcher", "ws://127.0.0.1:1/spv2", nil)
	file := filepath.Join(t.TempDir(), "svc-instance.key")
	start := func(value string) *service.Service {
		t.Helper()
		s := service.New(service.Config{
			Name: name, Listen: "127.0.0.1:0", Center: url, SecretFile: "-", KeyFile: file,
			Logger: log.New(io.Discard, "", 0), EnrollFile: h.res.TokenPaths[name],
		})
		s.HandleReadOnly("runtime", value)
		if err := s.Start(t.Context()); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(s.Shutdown)
		return s
	}
	actual := func() string {
		t.Helper()
		ss, msg := callSettings(t, url, "list_settings", protocol.SettingsListPayload{Service: name})
		if msg != "" {
			t.Fatal(msg)
		}
		return findSetting(t, ss, name, "runtime").Actual
	}
	count := 0
	announce := func(s *service.Service) {
		t.Helper()
		count++
		s.AnnounceSetting("runtime")
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			events.mu.Lock()
			n := 0
			for _, e := range events.events {
				if e.Cause == "report_setting" && e.Service == name && len(e.Results) == 1 && e.Results[0].Key == "runtime" {
					n++
				}
			}
			events.mu.Unlock()
			if n >= count {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatal("missing report event")
	}
	a := start("instance-a")
	announce(a)
	announce(a)
	if got := actual(); got != "instance-a" {
		t.Fatalf("first instance actual=%q", got)
	}
	a.Shutdown()
	b := start("instance-b")
	res, msg := callSettings(t, url, "list_settings", protocol.SettingsListPayload{Service: name})
	if msg != "" {
		t.Fatal(msg)
	}
	if v := findSetting(t, res, name, "runtime"); v.Value != "instance-b" || v.Reported || v.Actual != "" {
		t.Errorf("新实例未自报时仍显示原实例的实际值 %+v", v)
	}
	announce(b)
	first := actual()
	announce(b)
	second := actual()
	if first != "instance-b" || second != "instance-b" {
		t.Fatalf("after replacement: first report actual=%q, second report actual=%q", first, second)
	}
}

func TestRetiredRegistrationCannotReportSetting(t *testing.T) {
	const name = "svc-owner"
	url := centerURL(startCenter(t, name))
	decl := []protocol.Setting{{Key: "runtime", ReadOnly: true}}
	reg := func() *spv2.Client {
		c, _ := registerService(t, url, name, "ws://127.0.0.1:1/spv2", decl)
		return c
	}
	report := func(c *spv2.Client, seq int64, v string) (string, error) {
		t.Helper()
		var ss protocol.SettingsResult
		err := callCenter(t, c, "report_setting", protocol.ReportSettingPayload{Service: name, Key: "runtime", Value: v, Seq: seq}, &ss)
		if err != nil {
			return "", err
		}
		return findSetting(t, ss, name, "runtime").Actual, nil
	}
	a := reg()
	if v, e := report(a, 8, "a"); e != nil || v != "a" {
		t.Fatal(v, e)
	}
	b := reg()
	if _, e := report(a, 9, "late"); !spv2.IsCode(e, spv2.CodePermissionDenied) {
		t.Fatalf("retired report: %v", e)
	}
	if v, e := report(b, 1, "b"); e != nil || v != "b" {
		t.Fatal(v, e)
	}
	if v, e := report(b, 3, "b3"); e != nil || v != "b3" {
		t.Fatal(v, e)
	}
	if v, e := report(b, 2, "b2"); e != nil || v != "b3" {
		t.Fatal(v, e)
	}
}

// 代报可以跨短连接。服务切换时不能用上一次的代报序号否定新实例的首次自报。
func TestReportSourcesAcrossRegistration(t *testing.T) {
	const name = "svc-source"
	url := centerURL(startCenter(t, name, "svc-observer"))
	const addr = "ws://127.0.0.1:1/spv2"
	decl := []protocol.Setting{{Key: "mode", ReadOnly: true}, {Key: "other", ReadOnly: true}}
	a, _ := registerService(t, url, name, addr, decl)
	obs, _ := registerService(t, url, "svc-observer", addr, nil)
	report := func(c *spv2.Client, key string, seq int64, value, want string) {
		t.Helper()
		p := protocol.ReportSettingPayload{Service: name, Key: key, Value: value, Seq: seq}
		var out protocol.SettingsResult
		if err := callCenter(t, c, "report_setting", p, &out); err != nil {
			t.Fatal(err)
		}
		if got := findSetting(t, out, name, key).Actual; got != want {
			t.Fatalf("%s seq=%d: got %q, want %q", key, seq, got, want)
		}
	}
	report(obs, "mode", 8, "proxy", "proxy")
	b, _ := registerService(t, url, name, addr, decl)
	report(obs, "mode", 1, "stale", "proxy")
	report(obs, "mode", 9, "proxy-next", "proxy-next")
	report(b, "mode", 1, "b", "b")
	report(b, "mode", 3, "b3", "b3")
	report(obs, "mode", 2, "proxy-late", "b3")
	report(obs, "other", 1, "other", "other")
	report(b, "mode", 2, "b2", "b3")
	report(b, "other", 7, "b-seven", "b-seven")
	report(obs, "other", 3, "outdated", "b-seven")
	report(obs, "other", 8, "observer-eight", "observer-eight")
	report(b, "other", 6, "b-six", "observer-eight")
	report(b, "other", 9, "b-nine", "b-nine")
	// A 从未上报过该项，不能靠比较“上一个报告者”识别已经退役的 A。
	p := protocol.ReportSettingPayload{Service: name, Key: "other", Value: "stale", Seq: 10}
	if err := callCenter(t, a, "report_setting", p, nil); !spv2.IsCode(err, spv2.CodePermissionDenied) {
		t.Fatalf("retired reporter: %v", err)
	}
}

func TestReportFromIndependentConnection(t *testing.T) {
	const name = "svc-pooled"
	url := centerURL(startCenter(t, name))
	registerService(t, url, name, "ws://127.0.0.1:1/spv2", []protocol.Setting{{Key: "mode", ReadOnly: true}})
	for _, seq := range []int64{4, 2} {
		c := dialCenter(t, url)
		v := "first"
		if seq == 2 {
			v = "late"
		}
		p := protocol.ReportSettingPayload{Service: name, Key: "mode", Value: v, Seq: seq}
		f, err := spv2.NewCall(spv2.NewID(), spv2.ServiceRef(name), spv2.ServiceRef("settings-center"), "report_setting", p)
		if err != nil {
			t.Fatal(err)
		}
		var out protocol.SettingsResult
		if err := c.CallDecode(t.Context(), f, &out); err != nil {
			t.Fatal(err)
		}
		if value := findSetting(t, out, name, "mode").Actual; value != "first" {
			t.Fatalf("seq=%d: actual=%s", seq, value)
		}
	}
}
