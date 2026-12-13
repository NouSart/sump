package protocol

// 能力令牌（第四步 D）：签发 / 解析往返、篡改与换公钥必失败、Has、GuestLegal，
// 以及「签名针对原始载荷字节、不做重序列化」的证明。
//
// 最后一条是最容易做假的一条：本包自己签、自己验永远对称，哪怕验签前先
// json.Marshal 一遍载荷也会全绿。所以这里手工构造两条**键序不同、内容相同**的载荷，
// 并断言「把解析结果重新序列化后再验签会失败」——只有真的验原始字节才过得了。

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

// newCapabilityIdentity 生成一对测试用的 Ed25519 密钥（种子 + 32 字节公钥）。
func newCapabilityIdentity(t *testing.T) ([]byte, []byte) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("生成测试密钥失败: %v", err)
	}
	return priv.Seed(), pub
}

// sampleClaims 是往返测试用的典型载荷（owner + 两项能力）。
func sampleClaims() CapabilityClaims {
	return CapabilityClaims{
		V:    1,
		Iss:  "frontend",
		Sub:  "owner:local",
		Role: RoleOwner,
		Caps: []string{CapShell, CapFilesWrite},
		Exp:  1800000000,
		Jti:  "jti-1",
	}
}

// TestCapabilityRoundTrip：签发 → 解析，载荷逐字段一致；线上形状是
// base64url(payload) + "." + base64url(sig)，两侧都无填充。
func TestCapabilityRoundTrip(t *testing.T) {
	seed, pub := newCapabilityIdentity(t)
	want := sampleClaims()

	token, err := SignCapability(seed, want)
	if err != nil {
		t.Fatalf("签发失败: %v", err)
	}
	if strings.Count(token, ".") != 1 {
		t.Fatalf("令牌应恰好有一个分隔符 '.': %q", token)
	}
	payloadText, sigText, _ := strings.Cut(token, ".")
	for _, part := range []string{payloadText, sigText} {
		if part == "" {
			t.Fatalf("令牌两段都不能为空: %q", token)
		}
		if strings.Contains(part, "=") {
			t.Fatalf("令牌两段都必须是**无填充** base64url: %q", token)
		}
	}
	payload, err := base64.RawURLEncoding.DecodeString(payloadText)
	if err != nil {
		t.Fatalf("载荷不是无填充 base64url: %v", err)
	}
	rawSig, err := base64.RawURLEncoding.DecodeString(sigText)
	if err != nil {
		t.Fatalf("签名不是无填充 base64url: %v", err)
	}
	if len(rawSig) != ed25519.SignatureSize {
		t.Fatalf("签名应为 %d 字节，实际 %d", ed25519.SignatureSize, len(rawSig))
	}
	// 载荷是 UTF-8 JSON，键名与 json 标签一致。
	if !strings.Contains(string(payload), `"iss":"frontend"`) {
		t.Fatalf("载荷里应出现 iss 键与值: %s", payload)
	}
	wantPayload, err := json.Marshal(want)
	if err != nil {
		t.Fatal(err)
	}
	if string(payload) != string(wantPayload) {
		t.Fatalf("签发的载荷应与 SignCapability 的编码口径一致:\n got: %s\nwant: %s", payload, wantPayload)
	}

	got, err := ParseCapability(pub, token)
	if err != nil {
		t.Fatalf("解析失败: %v", err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("解析结果不一致:\n got = %+v\nwant = %+v", got, want)
	}
}

// TestCapabilityTamperRejected：篡改载荷 / 篡改签名 / 换公钥 / 形状非法，一律失败。
func TestCapabilityTamperRejected(t *testing.T) {
	seed, pub := newCapabilityIdentity(t)
	otherSeed, otherPub := newCapabilityIdentity(t)
	token, err := SignCapability(seed, sampleClaims())
	if err != nil {
		t.Fatal(err)
	}
	payloadText, sigText, _ := strings.Cut(token, ".")
	payload, err := base64.RawURLEncoding.DecodeString(payloadText)
	if err != nil {
		t.Fatal(err)
	}
	rawSig, err := base64.RawURLEncoding.DecodeString(sigText)
	if err != nil {
		t.Fatal(err)
	}
	enc := base64.RawURLEncoding.EncodeToString

	// 改载荷里的一个字节并保留原签名：签名对不上（哪怕 JSON 仍能解析）。
	tamperedPayload := append([]byte(nil), payload...)
	tamperedPayload[len(tamperedPayload)-3] ^= 0x01
	// 改签名里的一个字节：验签不过。
	tamperedSig := append([]byte(nil), rawSig...)
	tamperedSig[0] ^= 0x01

	t.Run("篡改载荷", func(t *testing.T) {
		if _, err := ParseCapability(pub, enc(tamperedPayload)+"."+sigText); err == nil {
			t.Fatal("篡改载荷后必须解析失败")
		} else if !strings.Contains(err.Error(), "验签失败") {
			t.Fatalf("错误信息应指明是验签这一步: %v", err)
		}
	})
	t.Run("篡改签名", func(t *testing.T) {
		if _, err := ParseCapability(pub, payloadText+"."+enc(tamperedSig)); err == nil {
			t.Fatal("篡改签名后必须解析失败")
		}
	})
	t.Run("换公钥", func(t *testing.T) {
		if _, err := ParseCapability(otherPub, token); err == nil {
			t.Fatal("换成别人的公钥后必须解析失败")
		} else if !strings.Contains(err.Error(), "验签失败") {
			t.Fatalf("错误信息应指明是验签这一步: %v", err)
		}
	})
	t.Run("别人的私钥签发", func(t *testing.T) {
		forged, err := SignCapability(otherSeed, sampleClaims())
		if err != nil {
			t.Fatal(err)
		}
		if _, err := ParseCapability(pub, forged); err == nil {
			t.Fatal("别人私钥签的令牌用本公钥必须验不过")
		}
	})

	// 形状与编码非法：每一条都必须在对应步骤报错，不能返回零值载荷 + nil。
	for _, tc := range []struct {
		name  string
		token string
		want  string // 错误信息里应出现的关键字（指明是哪一步）
	}{
		{"空令牌", "", "格式非法"},
		{"没有分隔符", payloadText + sigText, "格式非法"},
		{"多个分隔符", token + ".extra", "格式非法"},
		{"载荷不是 base64url", "!!!." + sigText, "载荷不是无填充 base64url"},
		{"载荷带填充", payloadText + "=." + sigText, "载荷不是无填充 base64url"},
		{"签名为空", payloadText + ".", "签名应为"},
		{"签名不是 base64url", payloadText + ".!!!", "签名不是无填充 base64url"},
		{"签名截断", payloadText + "." + enc(rawSig[:len(rawSig)-2]), "签名应为"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ParseCapability(pub, tc.token)
			if err == nil {
				t.Fatalf("%s 应解析失败", tc.name)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("%s 的错误信息应指明步骤（含 %q），实际: %v", tc.name, tc.want, err)
			}
		})
	}
	// 公钥长度不对也算失败（不做「先补齐再验」的宽容）。
	if _, err := ParseCapability(pub[:len(pub)-1], token); err == nil {
		t.Fatal("公钥长度不对时必须解析失败")
	}
	// 验签通过但载荷不是合法 JSON：错误必须落在 JSON 这一步。
	notJSON := []byte("not-json")
	sig := ed25519.Sign(ed25519.NewKeyFromSeed(seed), notJSON)
	if _, err := ParseCapability(pub, enc(notJSON)+"."+enc(sig)); err == nil {
		t.Fatal("载荷不是 JSON 时必须解析失败")
	} else if !strings.Contains(err.Error(), "不是合法 JSON") {
		t.Fatalf("错误信息应指明是 JSON 解析这一步: %v", err)
	}
}

// TestCapabilityHas：能力查询只看 caps 集合。
func TestCapabilityHas(t *testing.T) {
	c := CapabilityClaims{Caps: []string{CapShell, CapSessionRead}}
	if !c.Has(CapShell) || !c.Has(CapSessionRead) {
		t.Fatalf("Has 应认出已授予的能力: %+v", c.Caps)
	}
	if c.Has(CapApprove) || c.Has("shell ") || c.Has("") {
		t.Fatal("Has 不得认出没授予的能力（大小写 / 空格 / 空串都不是等价名）")
	}
	if (CapabilityClaims{}).Has(CapShell) {
		t.Fatal("空 caps 不应认出任何能力")
	}
}

// TestCapabilityGuestLegal：guest 不得持有高危能力；owner 不受此限；未知角色一律拒。
func TestCapabilityGuestLegal(t *testing.T) {
	// 规则 1：owner 可以持有任何能力（包括 GuestForbiddenCaps 里的）。
	owner := CapabilityClaims{Role: RoleOwner, Caps: append([]string(nil), GuestForbiddenCaps...)}
	if err := owner.GuestLegal(); err != nil {
		t.Fatalf("owner 令牌不应被 guest 规则拒绝: %v", err)
	}

	// 规则 2：guest 不含禁止能力 → 合法。
	guestOK := CapabilityClaims{Role: RoleGuest, Caps: []string{"chat"}}
	if err := guestOK.GuestLegal(); err != nil {
		t.Fatalf("不含禁止能力的 guest 令牌应合法: %v", err)
	}
	guestEmpty := CapabilityClaims{Role: RoleGuest}
	if err := guestEmpty.GuestLegal(); err != nil {
		t.Fatalf("没有能力的 guest 令牌应合法: %v", err)
	}

	// 规则 2 的反面：guest 带上任一禁止能力 → 拒绝（逐个覆盖，表里全都要管）。
	for _, forbidden := range GuestForbiddenCaps {
		c := CapabilityClaims{Role: RoleGuest, Caps: []string{"chat", forbidden}}
		err := c.GuestLegal()
		if err == nil {
			t.Fatalf("guest 令牌带 %q 必须被拒", forbidden)
		}
		if !strings.Contains(err.Error(), forbidden) {
			t.Fatalf("错误信息应点出被禁止的能力 %q，实际: %v", forbidden, err)
		}
	}

	// 未知角色：不能靠默认放行（role 只有 owner / guest 两个取值）。
	if err := (CapabilityClaims{Role: "root"}).GuestLegal(); err == nil {
		t.Fatal("未知 role 必须被拒")
	}
	if err := (CapabilityClaims{Role: ""}).GuestLegal(); err == nil {
		t.Fatal("空 role 必须被拒")
	}
}

// TestCapabilityVerifiesRawPayloadBytes：签名针对原始载荷字节，不做重序列化。
//
// 两条载荷内容完全相同、键序相反，各自用自己的原始字节签名：
// 两条都必须验得过；而「把解析结果用结构体重新序列化后再验签」必须验不过
// （结构体编码的键序只有一种）。若实现改成先重序列化再验签，本用例第二条立刻变红。
func TestCapabilityVerifiesRawPayloadBytes(t *testing.T) {
	seed, pub := newCapabilityIdentity(t)
	key := ed25519.NewKeyFromSeed(seed)
	enc := base64.RawURLEncoding.EncodeToString
	sign := func(payload []byte) string {
		return enc(payload) + "." + enc(ed25519.Sign(key, payload))
	}

	// 同一份内容，两种键序（JSON 对象键序不承载语义）。
	payloadA := []byte(`{"v":1,"iss":"frontend","sub":"owner:local","role":"owner","caps":["admin"],"exp":1800000000,"jti":"j-order"}`)
	payloadB := []byte(`{"jti":"j-order","exp":1800000000,"caps":["admin"],"role":"owner","sub":"owner:local","iss":"frontend","v":1}`)

	claimsA, err := ParseCapability(pub, sign(payloadA))
	if err != nil {
		t.Fatalf("键序 A 的令牌应验得过: %v", err)
	}
	claimsB, err := ParseCapability(pub, sign(payloadB))
	if err != nil {
		t.Fatalf("键序 B 的令牌应验得过（签名针对原始字节）: %v", err)
	}
	if !reflect.DeepEqual(claimsA, claimsB) {
		t.Fatalf("两种键序解析出的载荷应相同:\n A = %+v\n B = %+v", claimsA, claimsB)
	}

	// 证明「重序列化」这条路是错的：结构体编码只有一种键序，
	// 对原始字节 B 的签名在重序列化后的字节上验不过。
	remarshaled, err := json.Marshal(claimsB)
	if err != nil {
		t.Fatal(err)
	}
	if string(remarshaled) == string(payloadB) {
		t.Fatalf("前提不成立：重新序列化应与原始字节不同，实际都是 %s", payloadB)
	}
	rawSig, err := base64.RawURLEncoding.DecodeString(strings.Split(sign(payloadB), ".")[1])
	if err != nil {
		t.Fatal(err)
	}
	if ed25519.Verify(pub, remarshaled, rawSig) {
		t.Fatal("对原始字节的签名不应在重序列化后的字节上验过（否则本用例证明不了「不做重序列化」）")
	}
	// 交叉篡改：A 的签名配 B 的载荷必须失败（不是「只要 JSON 语义相同就放行」）。
	sigA := strings.Split(sign(payloadA), ".")[1]
	if _, err := ParseCapability(pub, enc(payloadB)+"."+sigA); err == nil {
		t.Fatal("B 的载荷配 A 的签名必须验不过")
	}
}

// TestSignCapabilityRejectsBadSeed：种子长度非法时不返回「半条」令牌，而是报错。
func TestSignCapabilityRejectsBadSeed(t *testing.T) {
	seed, _ := newCapabilityIdentity(t)
	for _, bad := range [][]byte{nil, seed[:len(seed)-1], append(seed, 0)} {
		if tok, err := SignCapability(bad, sampleClaims()); err == nil {
			t.Fatalf("种子长度 %d 应报错，实际返回了令牌 %q", len(bad), tok)
		}
	}
}
