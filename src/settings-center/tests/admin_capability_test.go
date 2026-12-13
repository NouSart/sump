package tests

// 控制面收口（第四步 C）：set_setting / reset_setting 只接受持 admin 能力的调用方。
//
// 验收口径：
//   - 带 admin 令牌 → 受理并下发（configure 真的到达目标服务）；
//   - 不带令牌 / guest 令牌 / 不含 admin 的 owner 令牌 / 篡改的令牌 / 签发者不在名册
//     → permission_denied，设置不变、不发 settings 事件、不下发（处理器未执行）；
//   - 读接口（list_settings）保持现状：不需要令牌。

import (
	"testing"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/spv2"
)

// eventCount 返回记录器收到的事件条数（无锁快照）。
func (ev *eventRecorder) eventCount() int {
	ev.mu.Lock()
	defer ev.mu.Unlock()
	return len(ev.events)
}

// TestSetSettingRequiresAdminCapability：改设置必须持 admin 能力；读接口保持现状。
func TestSetSettingRequiresAdminCapability(t *testing.T) {
	h := startCenter(t, "svc-cap")
	url := centerURL(h)
	stub := startStubService(t, "svc-cap")
	_, events := registerService(t, url, "svc-cap", stub.URL(), []protocol.Setting{{Key: "demo.setting", Default: "each"}})

	// 注册即全量下发（预设 each）：先等这次下发与事件落地，后面才能用"条数不变"证明没下发。
	stub.waitGot(t, 1, 5*time.Second)
	events.wait(t, 1, 5*time.Second)
	basePushes := stubConfigureCount(stub)
	baseEvents := events.eventCount()

	setPayload := protocol.SetSettingPayload{Service: "svc-cap", Key: "demo.setting", Value: "batch"}

	// 读接口保持现状：不带令牌也能读。
	readConn := dialCenter(t, url)
	var before protocol.SettingsResult
	if err := callCenter(t, readConn, "list_settings", protocol.SettingsListPayload{Service: "svc-cap"}, &before); err != nil {
		t.Fatalf("读接口（list_settings）不应要求管理令牌: %v", err)
	}
	if v := findSetting(t, before, "svc-cap", "demo.setting"); v.Value != "each" || v.Overridden {
		t.Fatalf("初始状态不符: %+v", v)
	}

	deny := func(what, token string) {
		t.Helper()
		c := dialCenter(t, url)
		var out protocol.SettingsResult
		err := callCenterCap(t, c, token, "set_setting", setPayload, &out)
		expectCode(t, err, spv2.CodePermissionDenied, what+" 的 set_setting")

		// 零副作用：设置没变、没有新的 settings 事件、没有下发。
		var after protocol.SettingsResult
		if err := callCenter(t, dialCenter(t, url), "list_settings",
			protocol.SettingsListPayload{Service: "svc-cap"}, &after); err != nil {
			t.Fatalf("%s 后读设置失败: %v", what, err)
		}
		if v := findSetting(t, after, "svc-cap", "demo.setting"); v.Value != "each" || v.Overridden {
			t.Fatalf("%s 被拒后设置不应改变: %+v", what, v)
		}
		if got := stubConfigureCount(stub); got != basePushes {
			t.Fatalf("%s 被拒后不应下发 configure，实际多出 %d 条", what, got-basePushes)
		}
		if got := events.eventCount(); got != baseEvents {
			t.Fatalf("%s 被拒后不应广播 settings 事件，实际 %d → %d 条", what, baseEvents, got)
		}
	}

	adminToken := h.adminToken(t)
	deny("不带令牌", "")
	deny("guest 令牌", h.capToken(t, protocol.CapabilityClaims{Role: protocol.RoleGuest, Caps: []string{"chat"}}))
	deny("不含 admin 的 owner 令牌", h.capToken(t, protocol.CapabilityClaims{Caps: []string{protocol.CapSessionRead}}))
	deny("篡改的令牌", tamperSignature(t, adminToken))
	deny("签发者不在名册的令牌", h.capToken(t, protocol.CapabilityClaims{Iss: "ghost", Caps: []string{protocol.CapAdmin}}))

	// 带 admin 令牌：受理并真的下发到目标服务。
	if err := callCenterCap(t, dialCenter(t, url), adminToken, "set_setting", setPayload, nil); err != nil {
		t.Fatalf("带 admin 令牌的 set_setting 应成功: %v", err)
	}
	got := stub.waitGot(t, basePushes+1, 5*time.Second)
	if last := got[len(got)-1]; last.Key != "demo.setting" || last.Value != "batch" || !last.Overridden {
		t.Fatalf("admin 调用的下发内容不符: %+v", last)
	}
	if evs := events.wait(t, baseEvents+1, 5*time.Second); evs[len(evs)-1].Cause != "set_setting" {
		t.Fatalf("admin 调用应广播 set_setting 事件: %+v", evs[len(evs)-1])
	}
	var afterAdmin protocol.SettingsResult
	if err := callCenter(t, dialCenter(t, url), "list_settings",
		protocol.SettingsListPayload{Service: "svc-cap"}, &afterAdmin); err != nil {
		t.Fatalf("读设置失败: %v", err)
	}
	if v := findSetting(t, afterAdmin, "svc-cap", "demo.setting"); v.Value != "batch" || !v.Overridden {
		t.Fatalf("admin 调用后设置应已覆盖: %+v", v)
	}
}

// TestResetSettingRequiresAdminCapability：reset_setting 与 set_setting 同一口径。
func TestResetSettingRequiresAdminCapability(t *testing.T) {
	h := startCenter(t, "svc-cap-reset")
	url := centerURL(h)
	stub := startStubService(t, "svc-cap-reset")
	_, events := registerService(t, url, "svc-cap-reset", stub.URL(), []protocol.Setting{{Key: "demo.setting", Default: "each"}})
	stub.waitGot(t, 1, 5*time.Second)
	events.wait(t, 1, 5*time.Second)

	// 先用 admin 令牌写一个覆盖值。
	adminToken := h.adminToken(t)
	if err := callCenterCap(t, dialCenter(t, url), adminToken, "set_setting",
		protocol.SetSettingPayload{Service: "svc-cap-reset", Key: "demo.setting", Value: "batch"}, nil); err != nil {
		t.Fatalf("带 admin 令牌的 set_setting 应成功: %v", err)
	}
	stub.waitGot(t, 2, 5*time.Second)
	pushes := stubConfigureCount(stub)
	eventN := events.eventCount()

	// 不带令牌 / 不带 admin：拒绝，覆盖值仍在、没有新的下发与事件。
	for _, tc := range []struct{ what, token string }{
		{"不带令牌", ""},
		{"不含 admin 的 owner 令牌", h.capToken(t, protocol.CapabilityClaims{Caps: []string{"chat"}})},
	} {
		var out protocol.SettingsResult
		err := callCenterCap(t, dialCenter(t, url), tc.token, "reset_setting",
			protocol.ResetSettingPayload{Service: "svc-cap-reset", Key: "demo.setting"}, &out)
		expectCode(t, err, spv2.CodePermissionDenied, tc.what+" 的 reset_setting")
		if got := stubConfigureCount(stub); got != pushes {
			t.Fatalf("%s 被拒后不应下发 configure，实际多出 %d 条", tc.what, got-pushes)
		}
		if got := events.eventCount(); got != eventN {
			t.Fatalf("%s 被拒后不应广播 settings 事件，实际 %d → %d 条", tc.what, eventN, got)
		}
	}
	var still protocol.SettingsResult
	if err := callCenter(t, dialCenter(t, url), "list_settings",
		protocol.SettingsListPayload{Service: "svc-cap-reset"}, &still); err != nil {
		t.Fatalf("读设置失败: %v", err)
	}
	if v := findSetting(t, still, "svc-cap-reset", "demo.setting"); v.Value != "batch" || !v.Overridden {
		t.Fatalf("被拒的 reset 不应改变覆盖值: %+v", v)
	}

	// 带 admin 令牌：受理并下发回落值。
	if err := callCenterCap(t, dialCenter(t, url), adminToken, "reset_setting",
		protocol.ResetSettingPayload{Service: "svc-cap-reset", Key: "demo.setting"}, nil); err != nil {
		t.Fatalf("带 admin 令牌的 reset_setting 应成功: %v", err)
	}
	got := stub.waitGot(t, pushes+1, 5*time.Second)
	if last := got[len(got)-1]; last.Value != "each" || last.Overridden {
		t.Fatalf("reset 的下发内容不符: %+v", last)
	}
	var afterReset protocol.SettingsResult
	if err := callCenter(t, dialCenter(t, url), "list_settings",
		protocol.SettingsListPayload{Service: "svc-cap-reset"}, &afterReset); err != nil {
		t.Fatalf("读设置失败: %v", err)
	}
	if v := findSetting(t, afterReset, "svc-cap-reset", "demo.setting"); v.Value != "each" || v.Overridden {
		t.Fatalf("reset 后应回落预设: %+v", v)
	}
}
