package tests

// 设置中心的管理令牌（第四步 C 控制面收口）：set_setting / reset_setting 只接受持
// admin 能力的调用方，所以测试要能签一条这样的令牌。
//
// 谁签：设置中心自己——它自己的私钥种子就在夹具的临时目录里（data/keys/settings-center.key），
// 名册里它的名片带着对应公钥；夹具还把它登记为门户（引导清单 portal=true），所以
// set_setting / reset_setting 会认这条令牌（只认门户签发的 admin 令牌，见 capability.go）。
// 非门户服务自签的 admin 令牌应被拒，回归用例见 admin_capability_test.go。

import (
	"context"
	"encoding/base64"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/spv2"
)

// centerAdminIssuer 是夹具里设置中心自己的服务名（与 server.selfServiceName 同值）。
const centerAdminIssuer = "settings-center"

// centerSeed 读出设置中心自己的 Ed25519 私钥种子（32 字节）。
func (h *centerHarness) centerSeed(t *testing.T) []byte {
	t.Helper()
	if h.keyPath == "" || h.keyPath == "-" {
		t.Fatalf("夹具中心没有落盘的签名密钥文件（KeyFile=%q），无法签发管理令牌", h.keyPath)
	}
	raw, err := os.ReadFile(h.keyPath)
	if err != nil {
		t.Fatalf("读设置中心密钥文件 %s 失败: %v", h.keyPath, err)
	}
	seed, err := base64.RawURLEncoding.DecodeString(strings.TrimSpace(string(raw)))
	if err != nil || len(seed) != 32 {
		t.Fatalf("设置中心密钥文件 %s 不是 32 字节种子的无填充 base64url: %v", h.keyPath, err)
	}
	return seed
}

// capToken 用中心自己的密钥签发一条令牌；空字段补默认值（iss=settings-center、v=1、10 分钟）。
func (h *centerHarness) capToken(t *testing.T, claims protocol.CapabilityClaims) string {
	t.Helper()
	if claims.V == 0 {
		claims.V = 1
	}
	if claims.Iss == "" {
		claims.Iss = centerAdminIssuer
	}
	if claims.Role == "" {
		claims.Role = protocol.RoleOwner
	}
	if claims.Exp == 0 {
		claims.Exp = time.Now().Add(10 * time.Minute).Unix()
	}
	if claims.Jti == "" {
		claims.Jti = spv2.NewID()
	}
	token, err := protocol.SignCapability(h.centerSeed(t), claims)
	if err != nil {
		t.Fatalf("签发测试令牌失败: %v", err)
	}
	return token
}

// adminToken 是一条含 admin 能力的 owner 令牌（设置中心签发）。
func (h *centerHarness) adminToken(t *testing.T) string {
	t.Helper()
	return h.capToken(t, protocol.CapabilityClaims{Caps: []string{protocol.CapAdmin}})
}

// tamperSignature 改坏令牌签名里的一个字节（载荷不动）：验签必然失败。
func tamperSignature(t *testing.T, token string) string {
	t.Helper()
	payloadText, sigText, _ := strings.Cut(token, ".")
	raw, err := base64.RawURLEncoding.DecodeString(sigText)
	if err != nil {
		t.Fatalf("令牌签名不是无填充 base64url: %v", err)
	}
	raw[0] ^= 0x01
	return payloadText + "." + base64.RawURLEncoding.EncodeToString(raw)
}

// newCenterCall 构造一条调用中心的帧：strict 下 from.id 必须等于连接身份。
func newCenterCall(t *testing.T, c *spv2.Client, method string, input any) spv2.Frame {
	t.Helper()
	from := "test"
	if v, ok := connIDs.Load(c); ok {
		if name := v.(*connID).nameOf(); name != "" {
			from = name
		}
	}
	f, err := spv2.NewCall(spv2.NewID(), spv2.ServiceRef(from), spv2.ServiceRef(centerAdminIssuer), method, input)
	if err != nil {
		t.Fatal(err)
	}
	return f
}

// callCenterCap 以指定令牌调用中心的方法（token 为空 = 不带令牌）。
func callCenterCap(t *testing.T, c *spv2.Client, token, method string, input, out any) error {
	t.Helper()
	f := newCenterCall(t, c, method, input)
	f.Cap = token
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if out == nil {
		_, err := c.Call(ctx, f)
		return err
	}
	return c.CallDecode(ctx, f, out)
}

// callCenterAsAdmin 用中心自己的管理令牌调用一个方法（夹具连接才签得出来）。
func callCenterAsAdmin(t *testing.T, c *spv2.Client, method string, input, out any) error {
	t.Helper()
	v, ok := connIDs.Load(c)
	if !ok {
		t.Fatalf("callCenterAsAdmin 只能用于夹具连接（%s）：没有中心密钥就签不出管理令牌", method)
	}
	return callCenterCap(t, c, v.(*connID).h.adminToken(t), method, input, out)
}

// callAsFromCap 以指定 from.id 与令牌调用中心的方法（from.id 必须等于连接身份）。
func callAsFromCap(t *testing.T, c *spv2.Client, from, token, method string, in, out any) error {
	t.Helper()
	f, err := spv2.NewCall(spv2.NewID(), spv2.ServiceRef(from), spv2.ServiceRef(centerAdminIssuer), method, in)
	if err != nil {
		t.Fatal(err)
	}
	f.Cap = token
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if out == nil {
		_, err := c.Call(ctx, f)
		return err
	}
	return c.CallDecode(ctx, f, out)
}

// stubConfigureCount 返回替身服务到目前为止收到的 configure 条数。
func stubConfigureCount(st *stubService) int {
	st.mu.Lock()
	defer st.mu.Unlock()
	return len(st.got)
}
