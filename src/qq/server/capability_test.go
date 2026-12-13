package server

// 能力令牌签发器的同包单测（第四步 D）：字段口径、有效期、复用与有界缓存，
// 以及「签发不可用时不带令牌而不是签一条假令牌」。
// 验签用 qq 自己的公钥（protocol.ParseCapability），与对端入口同一套实现。

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"sort"
	"testing"
	"time"

	"github.com/NouSart/sump/protocol"
)

// newTestTokenSigner 建一个指向临时密钥文件的签发器：种子写进文件，公钥由种子推出
// （与骨架登记给名册的那把一致）。
func newTestTokenSigner(t *testing.T, now func() time.Time) (*tokenSigner, []byte) {
	t.Helper()
	seed := make([]byte, ed25519.SeedSize)
	if _, err := rand.Read(seed); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "qq.key")
	if err := os.WriteFile(path, []byte(base64.RawURLEncoding.EncodeToString(seed)), 0o600); err != nil {
		t.Fatal(err)
	}
	s := newTokenSigner("qq",
		func() string { return path },
		func() string { return publicKeyText(seed) },
		log.New(io.Discard, "", 0), now)
	return s, seed
}

// parseWithSeed 用种子对应的公钥验签并返回载荷（验签失败直接 Fatal）。
func parseWithSeed(t *testing.T, seed []byte, token string) protocol.CapabilityClaims {
	t.Helper()
	pub := ed25519.NewKeyFromSeed(seed).Public().(ed25519.PublicKey)
	claims, err := protocol.ParseCapability(pub, token)
	if err != nil {
		t.Fatalf("令牌验签失败: %v", err)
	}
	return claims
}

// TestTokenSignerOwnerClaims：主人令牌 = owner + 主人 QQ 号 + 六项能力 + 12 小时。
func TestTokenSignerOwnerClaims(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	s, seed := newTestTokenSigner(t, func() time.Time { return now })

	token := s.tokenFor("2271917353", true)
	if token == "" {
		t.Fatal("主人令牌应签发成功")
	}
	claims := parseWithSeed(t, seed, token)
	if claims.V != 1 || claims.Iss != "qq" || claims.Sub != "2271917353" || claims.Role != protocol.RoleOwner {
		t.Fatalf("载荷不符: %+v", claims)
	}
	if want := now.Add(ownerTokenTTL).Unix(); claims.Exp != want {
		t.Fatalf("有效期应为 12 小时（exp=%d），实际 %d", want, claims.Exp)
	}
	if claims.Jti == "" {
		t.Fatal("jti 不能为空")
	}
	got := append([]string(nil), claims.Caps...)
	sort.Strings(got)
	want := ownerCapabilityNames()
	sort.Strings(want)
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("主人令牌的能力不符: 得到 %v，期望 %v", got, want)
	}
	if err := claims.GuestLegal(); err != nil {
		t.Fatalf("owner 令牌应通过角色检查: %v", err)
	}
}

// TestTokenSignerGuestClaims：群友令牌 = guest + 群友 QQ 号 + 空能力 + 1 小时。
func TestTokenSignerGuestClaims(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	s, seed := newTestTokenSigner(t, func() time.Time { return now })

	token := s.tokenFor("12345", false)
	if token == "" {
		t.Fatal("群友令牌应签发成功")
	}
	claims := parseWithSeed(t, seed, token)
	if claims.Iss != "qq" || claims.Sub != "12345" || claims.Role != protocol.RoleGuest {
		t.Fatalf("载荷不符: %+v", claims)
	}
	if len(claims.Caps) != 0 {
		t.Fatalf("guest 令牌不得携带任何能力: %v", claims.Caps)
	}
	if want := now.Add(guestTokenTTL).Unix(); claims.Exp != want {
		t.Fatalf("有效期应为 1 小时（exp=%d），实际 %d", want, claims.Exp)
	}
	if err := claims.GuestLegal(); err != nil {
		t.Fatalf("guest 令牌应通过角色检查: %v", err)
	}
	for _, forbidden := range protocol.GuestForbiddenCaps {
		if claims.Has(forbidden) {
			t.Fatalf("guest 令牌不得包含 %q", forbidden)
		}
	}
}

// TestTokenSignerReusesWithinValidity：同一发言者在有效期内复用同一枚令牌；
// 身份不同（角色或 QQ 号）不共用；剩不到复用余量就重签。
func TestTokenSignerReusesWithinValidity(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	s, _ := newTestTokenSigner(t, func() time.Time { return now })

	first := s.tokenFor("12345", false)
	if second := s.tokenFor("12345", false); second != first {
		t.Fatal("同一群友在有效期内应复用同一枚令牌")
	}
	if other := s.tokenFor("99999", false); other == first {
		t.Fatal("不同群友不应共用令牌")
	}
	if owner := s.tokenFor("12345", true); owner == first {
		t.Fatal("同一 QQ 号的 owner / guest 令牌不能是同一枚")
	}

	// 还剩 100 秒：仍在复用余量（> 1 分钟）之内，继续复用。
	now = time.Unix(1_800_000_000+int64(guestTokenTTL/time.Second)-100, 0)
	if reused := s.tokenFor("12345", false); reused != first {
		t.Fatal("剩余寿命够时不应重签")
	}
	// 只剩 60 秒：不满足复用余量，重签一枚。
	now = time.Unix(1_800_000_000+int64(guestTokenTTL/time.Second)-60, 0)
	renewed := s.tokenFor("12345", false)
	if renewed == first {
		t.Fatal("剩余寿命不足复用余量时应重签")
	}
	if renewed == "" {
		t.Fatal("重签应成功")
	}
}

// TestTokenSignerCacheBounded：缓存有界（群里说话的人不可控），超上限也不无限增长。
func TestTokenSignerCacheBounded(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	s, _ := newTestTokenSigner(t, func() time.Time { return now })

	for i := 0; i < tokenCacheMax+50; i++ {
		if tok := s.tokenFor(fmt.Sprintf("guest-%d", i), false); tok == "" {
			t.Fatalf("第 %d 个群友令牌签发失败", i)
		}
	}
	if got := len(s.cache); got > tokenCacheMax {
		t.Fatalf("缓存应有界（<= %d），实际 %d", tokenCacheMax, got)
	}
}

// TestTokenSignerUnavailable：拿不到能自证的种子时返回空串（帧不带 cap），不 panic、不签假令牌。
func TestTokenSignerUnavailable(t *testing.T) {
	seed := make([]byte, ed25519.SeedSize)
	if _, err := rand.Read(seed); err != nil {
		t.Fatal(err)
	}
	now := func() time.Time { return time.Unix(1_800_000_000, 0) }
	logger := log.New(io.Discard, "", 0)

	for _, tc := range []struct {
		name    string
		keyPath string
	}{
		{"只放内存", "-"},
		{"文件不存在", filepath.Join(t.TempDir(), "nope.key")},
	} {
		s := newTokenSigner("qq", func() string { return tc.keyPath },
			func() string { return publicKeyText(seed) }, logger, now)
		if tok := s.tokenFor("12345", true); tok != "" {
			t.Fatalf("%s：应拒绝签发，实际签出 %q", tc.name, tok)
		}
	}

	// 文件里是一把钥匙、骨架登记的是另一把：拒绝签发（宁可不带令牌，也不签名册不认的令牌）。
	path := filepath.Join(t.TempDir(), "qq.key")
	if err := os.WriteFile(path, []byte(base64.RawURLEncoding.EncodeToString(seed)), 0o600); err != nil {
		t.Fatal(err)
	}
	other := make([]byte, ed25519.SeedSize)
	other[0] = 1
	mismatch := newTokenSigner("qq", func() string { return path },
		func() string { return publicKeyText(other) }, logger, now)
	if tok := mismatch.tokenFor("12345", true); tok != "" {
		t.Fatalf("公钥对不上时应拒绝签发，实际签出 %q", tok)
	}

	// 空主体也不签：没有 sub 的令牌说不清「谁在说话」。
	s, _ := newTestTokenSigner(t, now)
	if tok := s.tokenFor("  ", true); tok != "" {
		t.Fatalf("空主体不应签发令牌: %q", tok)
	}
}
