package tests

// 身份红队（第四步 E3 缺陷的回归）：设置中心控制面的管理令牌必须核对接发者。
//
// 缺陷：set_setting / reset_setting 曾经只验签 + 查 caps 里有没有 admin，不核对 iss
// 是不是门户。任何已完成注册的非门户服务（哪怕引导清单里 portal=false、名片不带
// portal 标签）都能用自己的密钥签一枚 admin 令牌，改 / 清任意服务的设置。
//
// 本用例（真进程、真签名、真令牌）钉住两面：
//   - 攻击面：非门户服务自签的 admin 令牌 → permission_denied（点名「不是门户」），
//     设置值不变、错误信息不回显令牌；
//   - 正向对照：引导清单里登记为门户的设置中心签发的 admin 令牌 → 被受理，设置真的改掉。
//
// 起栈：引导清单把 settings-center 标成门户（`-portal settings-center`），e2e-victim 与
// e2e-attacker 都是非门户。攻击者密钥由测试现生成，不经过任何门户身份。

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/spv2"
)

func TestIdentityRedTeamAdminTokenIssuerBinding(t *testing.T) {
	bin := buildService(t, "github.com/NouSart/sump/settings-center")
	dataDir := filepath.Join(t.TempDir(), "data")
	out, err := exec.Command(bin, "-bootstrap", "-data", dataDir,
		"-services", "settings-center,e2e-victim,e2e-attacker",
		"-portal", "settings-center").CombinedOutput()
	if err != nil {
		t.Fatalf("生成引导材料失败: %v\n%s", err, out)
	}
	readToken := func(name string) string {
		raw, err := os.ReadFile(filepath.Join(dataDir, "bootstrap", name+".token"))
		if err != nil {
			t.Fatalf("读 %q 的注册令牌失败: %v", name, err)
		}
		return strings.TrimSpace(string(raw))
	}

	port := freePort(t)
	centerURL := spv2URL(port)
	startProc(t, bin,
		"-addr", fmt.Sprintf("127.0.0.1:%d", port),
		"-auth-mode", "strict",
		"-key", filepath.Join(dataDir, "keys", "settings-center.key"),
		"-data", dataDir,
		"-settings", "",
	)
	waitWSReady(t, centerURL, 60*time.Second)

	// 受害者：一个合法的服务名，声明了一项设置（地址不可达也没关系：这里只验控制面读写）。
	victimKey := idrtNewKey(t)
	victim := idrtDialAs(t, "e2e-victim", victimKey.seed, centerURL)
	if _, err := idrtRegisterOn(t, victim, "e2e-victim", protocol.RegisterPayload{
		Name: "e2e-victim", Addr: "ws://127.0.0.1:1/spv2", Description: "设置项的所有者",
		EnrollToken: readToken("e2e-victim"), Pubkey: victimKey.pub,
		Settings: []protocol.Setting{{Key: "demo.setting", Default: "each"}},
	}); err != nil {
		t.Fatalf("受害者注册应被受理: %v", err)
	}

	// 攻击者：名册里合法、但**不是门户**（引导清单 portal=false，名片也不声明 portal）。
	attackerKey := idrtNewKey(t)
	attacker := idrtDialAs(t, "e2e-attacker", attackerKey.seed, centerURL)
	if _, err := idrtRegisterOn(t, attacker, "e2e-attacker", protocol.RegisterPayload{
		Name: "e2e-attacker", Addr: "ws://127.0.0.1:2/spv2", Description: "普通服务",
		EnrollToken: readToken("e2e-attacker"), Pubkey: attackerKey.pub,
	}); err != nil {
		t.Fatalf("攻击者注册应被受理（它是合法服务）: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// 名册核对：攻击者没有 portal 标签，设置中心按引导清单声明了 portal。
	// 正向对照靠的是「门户签发」，不是「名字叫 settings-center」。
	attackerCard, ok := idrtRosterCard(t, attacker, "e2e-attacker", "e2e-attacker", ctx)
	if !ok {
		t.Fatal("名册里没有攻击者")
	}
	if idrtHasTag(attackerCard, protocol.CapPortal) {
		t.Fatalf("攻击者的名片不应带 portal 标签: %+v", attackerCard)
	}
	centerCard, ok := idrtRosterCard(t, attacker, "e2e-attacker", "settings-center", ctx)
	if !ok || !idrtHasTag(centerCard, protocol.CapPortal) {
		t.Fatalf("正向对照要求设置中心的名片声明 portal（引导清单 -portal settings-center）: %+v", centerCard)
	}

	before := idrtSettingValue(t, attacker, "e2e-attacker", "e2e-victim", "demo.setting")
	if before != "each" {
		t.Fatalf("初始设置值应为 each，实际 %q", before)
	}
	selfSigned := idrtSignToken(t, attackerKey.seed, idrtClaims("e2e-attacker", "owner:self", protocol.RoleOwner,
		[]string{protocol.CapAdmin}, time.Now().Add(10*time.Minute)))

	// 攻击面 1：set_setting 被拒，设置不变、错误信息不回显令牌。
	rp := callJumpFromCap(t, attacker, "e2e-attacker", "settings-center", "set_setting",
		protocol.SetSettingPayload{Service: "e2e-victim", Key: "demo.setting", Value: "hacked"}, ctx, selfSigned)
	idrtExpectCallDenied(t, rp, "非门户服务自签 admin 令牌的 set_setting", "门户")
	if strings.Contains(rp.Error, selfSigned) {
		t.Fatal("拒绝信息不得回显令牌内容")
	}
	if after := idrtSettingValue(t, attacker, "e2e-attacker", "e2e-victim", "demo.setting"); after != before {
		t.Fatalf("被拒的 set_setting 改动了设置: %q → %q", before, after)
	}

	// 攻击面 2：reset_setting 同一口径。
	rp = callJumpFromCap(t, attacker, "e2e-attacker", "settings-center", "reset_setting",
		protocol.ResetSettingPayload{Service: "e2e-victim", Key: "demo.setting"}, ctx, selfSigned)
	idrtExpectCallDenied(t, rp, "非门户服务自签 admin 令牌的 reset_setting", "门户")
	if after := idrtSettingValue(t, attacker, "e2e-attacker", "e2e-victim", "demo.setting"); after != before {
		t.Fatalf("被拒的 reset_setting 改动了设置: %q → %q", before, after)
	}

	// 正向对照：门户（设置中心，引导清单 portal=true）签发的 admin 令牌被受理。
	centerSeed := idrtReadCenterSeed(t, dataDir)
	portalToken := idrtSignToken(t, centerSeed, idrtClaims("settings-center", "owner:self", protocol.RoleOwner,
		[]string{protocol.CapAdmin}, time.Now().Add(10*time.Minute)))
	rp = callJumpFromCap(t, attacker, "e2e-attacker", "settings-center", "set_setting",
		protocol.SetSettingPayload{Service: "e2e-victim", Key: "demo.setting", Value: "hacked"}, ctx, portalToken)
	if !rp.OK {
		t.Fatalf("门户签发的 admin 令牌应被受理: %s", rp.Error)
	}
	if got := idrtSettingValue(t, attacker, "e2e-attacker", "e2e-victim", "demo.setting"); got != "hacked" {
		t.Fatalf("门户令牌应改掉设置，实际 %q", got)
	}

	// 再拒一次非门户 reset：值保持 hacked（证明拒绝的是签发者，不是「没覆盖值可清」）。
	rp = callJumpFromCap(t, attacker, "e2e-attacker", "settings-center", "reset_setting",
		protocol.ResetSettingPayload{Service: "e2e-victim", Key: "demo.setting"}, ctx, selfSigned)
	idrtExpectCallDenied(t, rp, "非门户自签 admin 令牌的 reset_setting（有覆盖值时）", "门户")
	if got := idrtSettingValue(t, attacker, "e2e-attacker", "e2e-victim", "demo.setting"); got != "hacked" {
		t.Fatalf("被拒的 reset_setting 清掉了覆盖值: %q", got)
	}

	// 正向对照收尾：门户令牌 reset 成功，回落预设。
	rp = callJumpFromCap(t, attacker, "e2e-attacker", "settings-center", "reset_setting",
		protocol.ResetSettingPayload{Service: "e2e-victim", Key: "demo.setting"}, ctx, portalToken)
	if !rp.OK {
		t.Fatalf("门户签发的 reset_setting 应被受理: %s", rp.Error)
	}
	if got := idrtSettingValue(t, attacker, "e2e-attacker", "e2e-victim", "demo.setting"); got != "each" {
		t.Fatalf("门户 reset 后应回落预设 each，实际 %q", got)
	}
}

// idrtRosterCard 以 from 身份读一次名册并取某服务的名片（strict 下 from 必须等于连接身份）。
func idrtRosterCard(t *testing.T, c *spv2.Client, from, name string, ctx context.Context) (protocol.ServiceCard, bool) {
	t.Helper()
	rp := callJumpFromCap(t, c, from, "settings-center", "roster", nil, ctx, "")
	if !rp.OK {
		t.Fatalf("读取名册失败: %s", rp.Error)
	}
	var roster protocol.RosterPayload
	if err := protocol.DecodeRaw(rp.Data, &roster); err != nil {
		t.Fatalf("名册回执无法解码: %v", err)
	}
	return idrtFindCard(roster, name)
}

// idrtHasTag 判断名片是否声明了某个能力标签。
func idrtHasTag(card protocol.ServiceCard, want string) bool {
	for _, tag := range card.Capabilities {
		if tag == want {
			return true
		}
	}
	return false
}

// idrtReadCenterSeed 读设置中心自己的 Ed25519 私钥种子（引导 / 启动生成的密钥文件）。
func idrtReadCenterSeed(t *testing.T, dataDir string) []byte {
	t.Helper()
	path := filepath.Join(dataDir, "keys", "settings-center.key")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读设置中心密钥文件 %s 失败: %v", path, err)
	}
	seed, err := base64.RawURLEncoding.DecodeString(strings.TrimSpace(string(raw)))
	if err != nil || len(seed) != ed25519.SeedSize {
		t.Fatalf("设置中心密钥文件 %s 不是 %d 字节种子的无填充 base64url: %v", path, ed25519.SeedSize, err)
	}
	return seed
}
