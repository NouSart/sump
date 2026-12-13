package tests

// 能力令牌（第四步 D）：qq 按发言者签发 owner / guest 令牌，并随每一帧出站携带。
//
// 验签用 qq 自己的公钥（protocol.ParseCapability），与各服务协议入口同一套实现：
// 测试断言的是「线上真的带了一条能验过的令牌、字段是这个人」，而不是 qq 内部的自述。

import (
	"crypto/ed25519"
	"encoding/base64"
	"testing"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/qq/server"
)

// parseCapWith 用被测 qq 的公钥验签帧头 cap，返回载荷（验签失败直接 Fatal）。
func parseCapWith(t *testing.T, qq *server.Server, token string) protocol.CapabilityClaims {
	t.Helper()
	if token == "" {
		t.Fatal("帧头没有能力令牌：qq 发往其它服务的每一帧都应带 cap")
	}
	pubText := qq.PublicKey()
	pub, err := base64.RawURLEncoding.DecodeString(pubText)
	if err != nil || len(pub) != ed25519.PublicKeySize {
		t.Fatalf("qq 的公钥不可用: %q (%v)", pubText, err)
	}
	claims, err := protocol.ParseCapability(pub, token)
	if err != nil {
		t.Fatalf("能力令牌验签失败: %v", err)
	}
	return claims
}

// assertTokenExp 断言 exp 落在「消息处理期间 + 有效期」的窗口里（±1 秒容忍边界）。
func assertTokenExp(t *testing.T, exp, start, end int64, ttl time.Duration) {
	t.Helper()
	ttlSec := int64(ttl / time.Second)
	lo, hi := start+ttlSec-1, end+ttlSec+1
	if exp < lo || exp > hi {
		t.Fatalf("exp=%d 不在预期窗口 [%d, %d]（有效期 %s）", exp, lo, hi, ttl)
	}
}

// TestPrivateMessageCarriesOwnerToken 主人私聊：message 与附件保存都带 owner 令牌，
// 字段 = qq 签发、主人 QQ 号、六项能力、12 小时。
func TestPrivateMessageCarriesOwnerToken(t *testing.T) {
	sc := startStubCenter(t)
	nc := startStubNapCat(t)
	al := startStubReasoner(t, sc)
	im := startStubImages(t, sc)
	qq := startQQ(t, sc, nc, "2271917353")
	nc.waitConn(t, 5*time.Second)

	start := time.Now().Unix()
	nc.sendEvent(t, privateImageEvent(2271917353, "看看这图", "http://stub/cap-owner.png"))
	im.waitSave(t, 5*time.Second)
	req := al.waitRequest(t, 5*time.Second)
	end := time.Now().Unix()

	claims := parseCapWith(t, qq, req.Cap)
	if claims.V != 1 || claims.Iss != "qq" {
		t.Fatalf("令牌应由 qq 签发（v=1）: %+v", claims)
	}
	if claims.Sub != "2271917353" || claims.Role != protocol.RoleOwner {
		t.Fatalf("主人令牌的主体/角色不符: %+v", claims)
	}
	for _, want := range []string{
		protocol.CapShell, protocol.CapFilesWrite, protocol.CapAdmin,
		protocol.CapApprove, protocol.CapSessionRead, protocol.CapSessionWrite,
	} {
		if !claims.Has(want) {
			t.Fatalf("主人令牌缺少能力 %q: %v", want, claims.Caps)
		}
	}
	if claims.Jti == "" {
		t.Fatal("令牌缺少 jti")
	}
	assertTokenExp(t, claims.Exp, start, end, 12*time.Hour)

	// 附件保存是替同一位主人做的：images.save 帧带的是同一枚令牌。
	if got := im.capAt(t, 0); got != req.Cap {
		t.Fatalf("images.save 应带同一条主人令牌: got=%q want=%q", got, req.Cap)
	}
}

// TestGroupMessageCarriesGuestToken 非主人群友：只签 guest（caps 为空，1 小时），
// 并且过得了协议侧的角色检查（GuestLegal）。
func TestGroupMessageCarriesGuestToken(t *testing.T) {
	sc := startStubCenter(t)
	nc := startStubNapCat(t)
	al := startStubReasoner(t, sc)
	_ = startStubSession(t, sc)
	qq := startQQ(t, sc, nc, "2271917353")
	nc.waitConn(t, 5*time.Second)

	start := time.Now().Unix()
	nc.sendEvent(t, groupTextEvent(t, 67890, 12345, "今天几点开会", true))
	req := al.waitRequest(t, 5*time.Second)
	end := time.Now().Unix()

	claims := parseCapWith(t, qq, req.Cap)
	if claims.Iss != "qq" || claims.Sub != "12345" || claims.Role != protocol.RoleGuest {
		t.Fatalf("群友令牌的主体/角色不符: %+v", claims)
	}
	if len(claims.Caps) != 0 {
		t.Fatalf("群友令牌不得携带任何能力: %v", claims.Caps)
	}
	if err := claims.GuestLegal(); err != nil {
		t.Fatalf("guest 令牌应通过协议侧检查: %v", err)
	}
	for _, forbidden := range protocol.GuestForbiddenCaps {
		if claims.Has(forbidden) {
			t.Fatalf("群友令牌不得包含 %q", forbidden)
		}
	}
	assertTokenExp(t, claims.Exp, start, end, time.Hour)
}

// TestGroupOwnerMessageCarriesOwnerToken 主人本人在群里说话：仍然是 owner 令牌
// （「是不是主人」按主人 QQ 号判定，与私聊/群聊无关）。
func TestGroupOwnerMessageCarriesOwnerToken(t *testing.T) {
	sc := startStubCenter(t)
	nc := startStubNapCat(t)
	al := startStubReasoner(t, sc)
	_ = startStubSession(t, sc)
	qq := startQQ(t, sc, nc, "2271917353")
	nc.waitConn(t, 5*time.Second)

	nc.sendEvent(t, groupTextEvent(t, 67890, 2271917353, "按这个来", false))
	req := al.waitRequest(t, 5*time.Second)

	claims := parseCapWith(t, qq, req.Cap)
	if claims.Sub != "2271917353" || claims.Role != protocol.RoleOwner {
		t.Fatalf("群里的主人应拿 owner 令牌: %+v", claims)
	}
}

// TestSameSpeakerReusesToken 同一发言者在有效期内复用同一枚令牌（不每条消息新签）；
// 不同发言者 / 不同角色不共用。
func TestSameSpeakerReusesToken(t *testing.T) {
	sc := startStubCenter(t)
	nc := startStubNapCat(t)
	al := startStubReasoner(t, sc)
	_ = startStubSession(t, sc)
	qq := startQQ(t, sc, nc, "2271917353")
	nc.waitConn(t, 5*time.Second)

	// 主人两条私聊：同一枚 owner 令牌。
	nc.sendEvent(t, privateTextEvent(2271917353, "第一条"))
	nc.sendEvent(t, privateTextEvent(2271917353, "第二条"))
	ownerReqs := al.waitCount(t, 2, 5*time.Second)
	if ownerReqs[0].Cap == "" || ownerReqs[0].Cap != ownerReqs[1].Cap {
		t.Fatalf("同一主人的两条消息应复用同一枚令牌: %q / %q", ownerReqs[0].Cap, ownerReqs[1].Cap)
	}

	// 同一群友两条群消息：同一枚 guest 令牌。
	nc.sendEvent(t, groupTextEvent(t, 67890, 12345, "群友第一条", false))
	nc.sendEvent(t, groupTextEvent(t, 67890, 12345, "群友第二条", false))
	guestReqs := al.waitCount(t, 4, 5*time.Second)
	guestCap := guestReqs[2].Cap
	if guestCap == "" || guestCap != guestReqs[3].Cap {
		t.Fatalf("同一群友的两条消息应复用同一枚令牌: %q / %q", guestCap, guestReqs[3].Cap)
	}
	if guestCap == ownerReqs[0].Cap {
		t.Fatal("主人与群友不能共用令牌")
	}

	// 另一个群友：另一枚 guest 令牌。
	nc.sendEvent(t, groupTextEvent(t, 67890, 54321, "另一个群友", false))
	more := al.waitCount(t, 5, 5*time.Second)
	if more[4].Cap == guestCap || more[4].Cap == "" {
		t.Fatalf("不同群友应各自签发令牌: %q（群友 12345 的是 %q）", more[4].Cap, guestCap)
	}
	if claims := parseCapWith(t, qq, more[4].Cap); claims.Sub != "54321" || claims.Role != protocol.RoleGuest {
		t.Fatalf("第二个群友的令牌主体不符: %+v", claims)
	}
}

// TestSessionCallsCarrySpeakerToken 「只记录」路径发给 session 的 work_open / store 都带
// 发言者的 guest 令牌；qq 自己发起的起名调用（conversation_open）不带令牌。
func TestSessionCallsCarrySpeakerToken(t *testing.T) {
	sc := startStubCenter(t)
	nc := startStubNapCat(t)
	al := startStubReasoner(t, sc)
	sm := startStubSession(t, sc)
	qq := startQQ(t, sc, nc, "2271917353")
	nc.waitConn(t, 5*time.Second)

	if rp := pushConfigure(t, sc, qq.WsURL(), protocol.ConfigurePayload{Key: "group.mode", Value: "observe"}); !rp.OK {
		t.Fatalf("group.mode 应可热改: %+v", rp)
	}
	nc.sendEvent(t, groupTextEvent(t, 67890, 12345, "随便聊聊", false))

	opened := sm.waitWorkOpen(t, 5*time.Second)
	claims := parseCapWith(t, qq, opened.Cap)
	if claims.Sub != "12345" || claims.Role != protocol.RoleGuest {
		t.Fatalf("work_open 应带发言者的 guest 令牌: %+v", claims)
	}
	saved := sm.waitStore(t, 5*time.Second)
	if saved.Cap != opened.Cap {
		t.Fatalf("store 应带同一枚令牌: work_open=%q store=%q", opened.Cap, saved.Cap)
	}

	// 起名是 qq 自己发起的（不代表任何发言者）：不带令牌，按连接身份访问。
	if got := sm.firstOpenCap(t, 5*time.Second); got != "" {
		t.Fatalf("conversation_open 不应带能力令牌，实际 %q", got)
	}
	time.Sleep(300 * time.Millisecond)
	if al.count() != 0 {
		t.Fatalf("观察档不应触发推理（收到 %d 条 message）", al.count())
	}
}
