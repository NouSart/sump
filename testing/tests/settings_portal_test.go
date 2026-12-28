package tests

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestSettingsPortalE2E 实际穿过门户的 HTTP、SPv2 译码和 SSE。网页应能用同一个
// 注册标识和版本把受理、执行结果与重新拉取的快照对应起来。
func TestSettingsPortalE2E(t *testing.T) {
	h := newAuthHarness(t)
	h.Enroll("settings-center", "timer", "frontend")
	h.Bootstrap(t)
	scPort := freePort(t)
	centerURL := spv2URL(scPort)
	startProc(t, h.CenterBinary(t), append(h.CenterArgs(t), "-addr", fmt.Sprintf("127.0.0.1:%d", scPort), "-settings", filepath.Join(t.TempDir(), "settings.json"))...)
	waitWSReady(t, centerURL, 60*time.Second)
	h.AttachCenter(t, centerURL)
	timerPort := freePort(t)
	startProc(t, buildService(t, "github.com/NouSart/sump/timer"), append(h.Args("timer"), "-addr", fmt.Sprintf("127.0.0.1:%d", timerPort), "-center", centerURL, "-max-pending", "64")...)
	h.WaitRosterHas(t, "timer", 60*time.Second)
	port := freePort(t)
	startFrontendProc(t, h, centerURL, port)
	h.WaitRosterHas(t, "frontend", 60*time.Second)
	base := fmt.Sprintf("http://127.0.0.1:%d", port)
	cookie := portalLogin(t, port, ownerTokenPath(t, h))
	events := openSSE(t, base+"/api/events", cookie)
	type receipt struct {
		Key, Registration, State string
		Revision                 uint64
		OK                       bool
		Value, Actual            string
		Reported                 bool
	}
	type serviceView struct {
		Service  string
		Settings []receipt
	}
	read := func(path, body string) receipt {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
		defer cancel()
		method := http.MethodPost
		if body == "" {
			method = http.MethodGet
		}
		req, err := http.NewRequestWithContext(ctx, method, base+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Cookie", cookie)
		req.Header.Set("Content-Type", "application/json")
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		if res.StatusCode != http.StatusOK {
			t.Fatalf("%s 响应 %d", path, res.StatusCode)
		}
		var wire struct {
			Services []serviceView
			Settings struct{ Services []serviceView }
		}
		if err := json.NewDecoder(res.Body).Decode(&wire); err != nil {
			t.Fatal(err)
		}
		for _, s := range append(wire.Services, wire.Settings.Services...) {
			if s.Service == "timer" {
				for _, r := range s.Settings {
					if r.Key == "max_pending" {
						return r
					}
				}
			}
		}
		t.Fatalf("%s 缺少目标设置", path)
		return receipt{}
	}
	var previous receipt
	for _, step := range []struct{ path, body, state, target, actual string }{
		{"/api/settings/set", `{"service":"timer","key":"max_pending","value":"7"}`, "applied", "7", "7"},
		{"/api/settings/set", `{"service":"timer","key":"max_pending","value":"0"}`, "rejected", "0", "7"},
		{"/api/settings/reset", `{"service":"timer","key":"max_pending"}`, "applied", "64", "64"},
	} {
		pending := read(step.path, step.body)
		if pending.State != "pending" || pending.Value != step.target || pending.Registration == "" || pending.Revision <= previous.Revision ||
			previous.Registration != "" && previous.Registration != pending.Registration {
			t.Fatalf("受理状态错误 %+v", pending)
		}
		waitSSE(t, events, 15*time.Second, "该版本的执行回执", func(ev sseEvent) bool {
			if ev.name != "settings" {
				return false
			}
			var event struct {
				Service string
				Results []receipt
			}
			if err := json.Unmarshal([]byte(ev.data), &event); err != nil {
				t.Fatal(err)
			}
			if event.Service != "timer" {
				return false
			}
			for _, row := range event.Results {
				if row.Key == pending.Key && row.Registration == pending.Registration && row.Revision == pending.Revision {
					if row.State != step.state || row.OK != (step.state == "applied") {
						t.Fatalf("回执不符 %+v", row)
					}
					return true
				}
			}
			return false
		})
		row := read("/api/overview", "")
		if row.Revision != pending.Revision || row.Registration != pending.Registration || row.State != step.state ||
			!row.Reported || row.Value != step.target || row.Actual != step.actual {
			t.Fatalf("读回状态不符 %+v", row)
		}
		previous = pending
	}
}
