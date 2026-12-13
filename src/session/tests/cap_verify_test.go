package tests

// 账本裁定能力令牌（cap_verify，第四步 D 收口）的真 WS + 真令牌测试。
//
// 为什么要在 WS 上测：cap_verify 的调用方是执行类服务（shell / files / approval …），
// 它们把帧头的 work 与 cap 原样交回账本；「调用方是名册里的已认证服务」「令牌与账本
// 逐字节相同」「签发者等于该 work 的入口」三条都在骨架的 Caller 之后判定，包内构造
// caller 的捷径测不到。
//
// 证的是：
//   - 令牌与账本落账的那枚逐字节相同、签发者是该 work 的入口 → ok=true，caps 带回；
//   - 令牌不是账本里那枚 / 签发者不是入口 / 缺令牌 / work 不存在 → ok=false（不是错误）；
//   - 调用方不是服务身份 → permission_denied，零副作用；
//   - 全程只读：repeated 调用不改任何行。

import (
	"strings"
	"testing"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/spv2"
)

// capVerify 以 reasoner 身份（名册里的已认证服务）调一次 cap_verify：
// 帧头 work = work、cap = token，body 为空。
func capVerify(t *testing.T, caller *stubCaller, targetURL, work, token string) protocol.CapVerifyResult {
	t.Helper()
	rp, err := caller.send(t, targetURL, work, spv2.ServiceRef("reasoner"), token, "cap_verify", map[string]any{})
	if err != nil {
		t.Fatalf("cap_verify 调用失败: %v（回执 %+v）", err, rp)
	}
	var res protocol.CapVerifyResult
	if err := protocol.DecodeRaw(rp.Data, &res); err != nil {
		t.Fatalf("cap_verify 回执无法解码: %v", err)
	}
	return res
}

func TestCapVerifyDecidesByLedger(t *testing.T) {
	sc := startStubCenter(t)
	srv := startSession(t, sc.URL(), 12)
	caller := startStubCaller(t, sc.URL()) // 身份 reasoner

	// 入口 frontend 的令牌（含 shell / files.write）→ 随 work_open 落账。
	const work = "w-cap-verify"
	token := testCapToken(t, "frontend", protocol.RoleOwner,
		[]string{protocol.CapShell, protocol.CapFilesWrite})
	rp := caller.callAsWithCap(t, srv.WsURL(), work, spv2.ServiceRef("frontend"), token,
		"work_open", protocol.WorkOpenPayload{
			Work: work, ConversationID: "frontend:private:owner", TaskName: "账本裁定", Boss: "frontend",
		})
	if !rp.OK {
		t.Fatalf("预备 work_open 失败: %s", rp.Error)
	}

	// 账本里那枚令牌 + 签发者是该 work 的入口 → ok=true，caps 原样带回。
	got := capVerify(t, caller, srv.WsURL(), work, token)
	if !got.OK {
		t.Fatalf("账本确认过的令牌应回 ok=true: %+v", got)
	}
	if len(got.Caps) != 2 || !strings.Contains(strings.Join(got.Caps, ","), protocol.CapShell) {
		t.Fatalf("ok=true 时应带回令牌声明里的能力: %+v", got.Caps)
	}

	// 另一枚由同一入口签发的令牌（不是账本里那枚）：逐字节不同 → ok=false。
	other := testCapToken(t, "frontend", protocol.RoleOwner, []string{protocol.CapShell})
	if res := capVerify(t, caller, srv.WsURL(), work, other); res.OK {
		t.Fatalf("不是账本落账的那枚令牌必须 ok=false: %+v", res)
	}

	// 缺令牌 → ok=false（不是错误：工具据此拒绝）。
	if res := capVerify(t, caller, srv.WsURL(), work, ""); res.OK {
		t.Fatalf("不带令牌必须 ok=false: %+v", res)
	}

	// work 不存在 → ok=false（不把「查不到」当成「有能力」）。
	if res := capVerify(t, caller, srv.WsURL(), "w-ghost", token); res.OK {
		t.Fatalf("不存在的 work 必须 ok=false: %+v", res)
	}

	// 零副作用：裁定是只读的，反复调用不改任何行。
	before := countTable(t, srv, "messages")
	for i := 0; i < 3; i++ {
		capVerify(t, caller, srv.WsURL(), work, token)
	}
	if after := countTable(t, srv, "messages"); after != before {
		t.Fatalf("cap_verify 不得写消息: %d → %d", before, after)
	}
}

// TestCapVerifyRequiresIssuerIsEntry 账本里落的是「入口 A 签发、但 work 的入口写成 B」的令牌：
// 逐字节相同也不放行——签发者必须是**该 work 的入口**，不是随便哪个名册服务。
func TestCapVerifyRequiresIssuerIsEntry(t *testing.T) {
	sc := startStubCenter(t)
	srv := startSession(t, sc.URL(), 12)
	caller := startStubCaller(t, sc.URL())

	const work = "w-cap-entry"
	// 令牌由 qq 签发，但 work 的入口登记成 frontend（reasoner 替入口登记的极端形状）。
	token := testCapToken(t, "qq", protocol.RoleOwner, []string{protocol.CapShell})
	// qq 的公钥必须先进名册（否则骨架在守卫处就会以「签发者不在名册」拒绝，测不到本分支）。
	enrollIdentity("qq")
	rp := caller.callAsWithCap(t, srv.WsURL(), work, spv2.ServiceRef("frontend"), token,
		"work_open", protocol.WorkOpenPayload{
			Work: work, ConversationID: "frontend:private:owner", TaskName: "签发者不是入口", Boss: "frontend",
		})
	if !rp.OK {
		t.Fatalf("预备 work_open 失败: %s", rp.Error)
	}
	if got := capVerify(t, caller, srv.WsURL(), work, token); got.OK {
		t.Fatalf("签发者不是该 work 的入口时必须 ok=false: %+v", got)
	}
}

// TestCapVerifyRejectsNonServiceCaller 账本裁定只对服务身份开放：人类 / 匿名形态的调用方
// 一律 permission_denied（先于任何读库），回执里不出现任何账本状态。
func TestCapVerifyRejectsNonServiceCaller(t *testing.T) {
	sc := startStubCenter(t)
	srv := startSession(t, sc.URL(), 12)
	caller := startStubCaller(t, sc.URL())

	const work = "w-cap-kind"
	token := testCapToken(t, "frontend", protocol.RoleOwner, []string{protocol.CapShell})
	rp := caller.callAsWithCap(t, srv.WsURL(), work, spv2.ServiceRef("frontend"), token,
		"work_open", protocol.WorkOpenPayload{
			Work: work, ConversationID: "frontend:private:owner", TaskName: "非服务调用方", Boss: "frontend",
		})
	if !rp.OK {
		t.Fatalf("预备 work_open 失败: %s", rp.Error)
	}

	// from.kind = human：strict 下连接身份仍是 reasoner（from.id 未改），但内部面只对服务开放。
	rp, err := caller.send(t, srv.WsURL(), work, spv2.Ref{Kind: "human", ID: "reasoner"}, token,
		"cap_verify", map[string]any{})
	if err == nil || !spv2.IsCode(err, spv2.CodePermissionDenied) {
		t.Fatalf("非服务身份的 cap_verify 应 permission_denied，实际 err=%v rp=%+v", err, rp)
	}
	if strings.Contains(rp.Error, token) {
		t.Fatalf("拒绝文案不得回显令牌内容: %s", rp.Error)
	}
}
