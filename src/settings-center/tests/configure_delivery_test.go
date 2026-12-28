package tests

import (
	"log"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/spv2"
)

func TestConfigureLostReplySkipsOnlyAttemptedKey(t *testing.T) {
	const name = "svc-batch"
	url := centerURL(startCenter(t, name))
	stub := startStubService(t, name)
	stub.mu.Lock()
	stub.beforeNextReply = func(c *spv2.Call) { _ = c.Close() }
	stub.mu.Unlock()
	_, events := registerService(t, url, name, stub.URL(), []protocol.Setting{
		{Key: "first", Default: "one"}, {Key: "second", Default: "two"}, {Key: "last", Default: "three"},
	})
	event := waitEventCause(t, events, "register", 5*time.Second)[0]
	if len(event.Results) != 3 {
		t.Fatalf("批次结果不完整 %+v", event)
	}
	for i, key := range []string{"first", "second", "last"} {
		got := configureForKey(stub, key)
		if len(got) != 1 {
			t.Errorf("%s 收到 %d 次下发", key, len(got))
		}
		r := event.Results[i]
		if r.Key != key || r.OK != (i != 0) || i == 0 && !strings.Contains(r.Error, "未确认") {
			t.Errorf("第 %d 项结果不符 %+v", i, r)
		}
	}
}

func TestConfigureUncertainKeepsTarget(t *testing.T) {
	for _, tc := range []struct {
		mode       string
		wantActual string
		confirmed  bool
	}{
		{"disconnect", "", false},
		{"deadline", "", false},
		{"late-report", "normalized", true},
		{"refused", "old", true},
		{"internal", "", false},
		{"cancelled", "", false},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			const name = "svc-result"
			url := centerURL(startCenter(t, name))
			stub := startStubService(t, name)
			_, events := registerService(t, url, name, stub.URL(), []protocol.Setting{{Key: "mode", Default: "old"}})
			waitEventCause(t, events, "register", 3*time.Second)
			entered, release := make(chan struct{}), make(chan struct{})
			resume := sync.OnceFunc(func() { close(release) })
			defer resume()
			stub.mu.Lock()
			stub.beforeNextReply = func(c *spv2.Call) {
				switch tc.mode {
				case "disconnect":
					_ = c.Close()
				case "deadline":
					_ = c.ReplyError(spv2.CodeDeadlineExceeded, "timeout", true, nil)
				case "late-report":
					close(entered)
					<-release
					_ = c.Close()
				case "refused":
					_ = c.ReplyError(spv2.CodeInvalidArgument, "declined", false, nil)
				case "internal":
					_ = c.ReplyError(spv2.CodeInternal, "internal", true, nil)
				case "cancelled":
					_ = c.ReplyError(spv2.CodeCancelled, "cancelled", false, nil)
				}
			}
			stub.mu.Unlock()
			set := func() {
				t.Helper()
				if _, msg := callSettings(t, url, "set_setting", protocol.SetSettingPayload{Service: name, Key: "mode", Value: "desired"}); msg != "" {
					t.Fatal(msg)
				}
			}
			read := func() protocol.SettingView {
				t.Helper()
				ss, msg := callSettings(t, url, "list_settings", protocol.SettingsListPayload{Service: name})
				if msg != "" {
					t.Fatal(msg)
				}
				return findSetting(t, ss, name, "mode")
			}
			set()
			if tc.mode == "late-report" {
				select {
				case <-entered:
				case <-time.After(3 * time.Second):
					t.Fatal("未收到下发")
				}
				if _, msg := callSettings(t, url, "report_setting", protocol.ReportSettingPayload{Service: name, Key: "mode", Value: "normalized", Seq: 2}); msg != "" {
					t.Fatal(msg)
				}
				resume()
			}
			ev := waitEventCause(t, events, "set_setting", 4*time.Second)
			r := ev[len(ev)-1].Results
			wantUnknown := tc.mode != "refused"
			if len(r) != 1 || r[0].OK || r[0].Error == "" || strings.Contains(r[0].Error, "未确认") != wantUnknown {
				t.Errorf("错误回执分类不符 %+v", r)
			}
			if v := read(); v.Value != "desired" || v.Reported != tc.confirmed || v.Actual != tc.wantActual {
				t.Errorf("状态不符 %+v", v)
			}
			if got := configureForKey(stub, "mode"); len(got) != 2 {
				t.Errorf("首次对齐后应只送一次，累计 %d 次", len(got))
			}
			set()
			next := events.wait(t, len(ev)+1, 3*time.Second)
			if r := next[len(ev)].Results; len(r) != 1 || !r[0].OK {
				t.Fatalf("独立的同值设置未生效 %+v", r)
			}
			if v := read(); !v.Reported || v.Actual != "desired" || len(configureForKey(stub, "mode")) != 3 {
				t.Errorf("同值新操作应正常执行一次 %+v", v)
			}
		})
	}
}

func TestConfigureSecretLostReply(t *testing.T) {
	const name = "svc-secret-lost"
	const sample = "sample-private-value"
	var logs syncBuffer
	url := centerURL(startCenterLog(t, log.New(&logs, "", 0), name))
	stub := startStubService(t, name)
	stub.mu.Lock()
	stub.beforeNextReply = func(c *spv2.Call) { _ = c.Close() }
	stub.mu.Unlock()
	_, ev := registerService(t, url, name, stub.URL(), []protocol.Setting{{Key: "credential", Secret: true}})
	if _, msg := callSettings(t, url, "set_setting", protocol.SetSettingPayload{Service: name, Key: "credential", Value: sample}); msg != "" {
		t.Fatal("提交失败")
	}
	hist := waitEventCause(t, ev, "set_setting", 4*time.Second)
	r := hist[len(hist)-1].Results
	if len(r) != 1 || r[0].OK || r[0].Value != "" || !strings.Contains(r[0].Error, "未确认") || strings.Contains(r[0].Error, sample) || strings.Contains(logs.String(), sample) {
		t.Error("未确认的秘密项结果或脱敏不符")
	}
	if got := configureForKey(stub, "credential"); len(got) != 1 {
		t.Errorf("秘密项收到 %d 次下发", len(got))
	}
}
