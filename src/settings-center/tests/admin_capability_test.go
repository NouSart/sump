package tests

// 控制面收口（第四步 C）：set_setting / reset_setting 只接受持 admin 能力的调用方。
//
// 验收口径：
//   - 带 admin 令牌 → 受理并下发（configure 真的到达目标服务）；
//   - 不带令牌 / guest 令牌 / 不含 admin 的 owner 令牌 / 篡改的令牌 / 签发者不在名册
//     → permission_denied，设置不变、不发 settings 事件、不下发（处理器未执行）；
//   - 读接口（list_settings）保持现状：不需要令牌。

import (
	"strings"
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

// TestSetSettingRejectsNonPortalAdminToken：非门户服务自签的 admin 令牌不构成管理能力
// （第四步 E3 红队验收发现的漏洞：以前只验签 + 查 caps，不核对签发者）。
//
// 拒绝发生在任何设置改动之前：值不变、没有 configure 下发、没有 settings 事件。
// 正向对照：同一连接改用门户（夹具里登记为门户的设置中心）签发的 admin 令牌 → 成功。
func TestSetSettingRejectsNonPortalAdminToken(t *testing.T) {
	h := startCenter(t, "svc-np", "svc-np-attacker")
	url := centerURL(h)
	stub := startStubService(t, "svc-np")
	_, events := registerService(t, url, "svc-np", stub.URL(), []protocol.Setting{{Key: "demo.setting", Default: "each"}})
	stub.waitGot(t, 1, 5*time.Second)
	events.wait(t, 1, 5*time.Second)
	basePushes := stubConfigureCount(stub)
	baseEvents := events.eventCount()

	// 攻击者：名册里合法、但名片不声明 portal 的普通服务。
	atkID := h.identity("svc-np-attacker")
	atk := dialSigned(t, url, "svc-np-attacker", atkID.seed)
	if _, err := registerIdentity(t, atk, protocol.RegisterPayload{
		Name: "svc-np-attacker", Addr: "ws://127.0.0.1:2/spv2",
		EnrollToken: h.token(t, "svc-np-attacker"), Pubkey: atkID.pub,
	}); err != nil {
		t.Fatalf("非门户服务应能正常注册（它是合法服务）: %v", err)
	}
	if card, ok := cardByName(pullRoster(t, url), "svc-np-attacker"); !ok || len(card.Capabilities) != 0 {
		t.Fatalf("攻击者的名片不应带 portal 标签: %+v", card)
	}

	selfSigned, err := protocol.SignCapability(atkID.seed, protocol.CapabilityClaims{
		V: 1, Iss: "svc-np-attacker", Sub: "owner:self", Role: protocol.RoleOwner,
		Caps: []string{protocol.CapAdmin}, Exp: time.Now().Add(10 * time.Minute).Unix(),
		Jti: spv2.NewID(),
	})
	if err != nil {
		t.Fatalf("签发攻击者令牌失败: %v", err)
	}
	readValue := func() string {
		t.Helper()
		var out protocol.SettingsResult
		if err := callAsFrom(t, atk, "svc-np-attacker", "list_settings",
			protocol.SettingsListPayload{Service: "svc-np"}, &out); err != nil {
			t.Fatalf("读设置失败: %v", err)
		}
		return findSetting(t, out, "svc-np", "demo.setting").Value
	}
	assertNoChange := func(what string) {
		t.Helper()
		if v := readValue(); v != "each" {
			t.Fatalf("%s 被拒后设置不应改变，实际 %q", what, v)
		}
		if got := stubConfigureCount(stub); got != basePushes {
			t.Fatalf("%s 被拒后不应下发 configure，实际多出 %d 条", what, got-basePushes)
		}
		if got := events.eventCount(); got != baseEvents {
			t.Fatalf("%s 被拒后不应广播 settings 事件，实际 %d → %d 条", what, baseEvents, got)
		}
	}

	deny := func(what, method string, input any) {
		t.Helper()
		err := callAsFromCap(t, atk, "svc-np-attacker", selfSigned, method, input, nil)
		expectCode(t, err, spv2.CodePermissionDenied, what)
		if !strings.Contains(err.Error(), "门户") {
			t.Fatalf("%s：拒绝信息应指明签发者不是门户，实际: %v", what, err)
		}
		if strings.Contains(err.Error(), selfSigned) {
			t.Fatalf("%s：拒绝信息不得回显令牌内容", what)
		}
		assertNoChange(what)
	}
	deny("非门户自签 admin 令牌的 set_setting", "set_setting",
		protocol.SetSettingPayload{Service: "svc-np", Key: "demo.setting", Value: "hacked"})
	deny("非门户自签 admin 令牌的 reset_setting", "reset_setting",
		protocol.ResetSettingPayload{Service: "svc-np", Key: "demo.setting"})

	// 正向对照：门户签发的 admin 令牌被受理并真的下发。
	if err := callAsFromCap(t, atk, "svc-np-attacker", h.adminToken(t), "set_setting",
		protocol.SetSettingPayload{Service: "svc-np", Key: "demo.setting", Value: "hacked"}, nil); err != nil {
		t.Fatalf("门户签发的 admin 令牌应被受理: %v", err)
	}
	if v := readValue(); v != "hacked" {
		t.Fatalf("门户令牌应改掉设置，实际 %q", v)
	}
	got := stub.waitGot(t, basePushes+1, 5*time.Second)
	if last := got[len(got)-1]; last.Key != "demo.setting" || last.Value != "hacked" || !last.Overridden {
		t.Fatalf("门户令牌的 configure 下发内容不符: %+v", last)
	}
	if evs := events.wait(t, baseEvents+1, 5*time.Second); evs[len(evs)-1].Cause != "set_setting" {
		t.Fatalf("门户令牌应广播 set_setting 事件: %+v", evs[len(evs)-1])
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
