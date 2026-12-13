package tests

// 门户标签准入（第四步 E1 加固）：名片声明 protocol.CapPortal 必须来自引导清单里
// 登记为门户的名字。
//
// 口径：
//   - 清单里是门户 → 允许声明标签，名册条目带着标签（能力令牌的签发者口径据此判定）；
//   - 清单里不是门户 → permission_denied，名册与 revision 不变、零副作用；
//   - 清单里是门户、名片没声明 → 允许（门户可以以后放弃标签）；
//   - off 模式：注册令牌照旧不校验（本地调试口径不变），但标签与清单不一致仍然拒绝。

import (
	"io"
	"log"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/settings-center/bootstrap"
	"github.com/NouSart/sump/settings-center/server"
	"github.com/NouSart/sump/spv2"
)

// startCenterWithPortals 生成一份带门户标记的引导材料，并以 strict 起设置中心。
func startCenterWithPortals(t *testing.T, portals []string, services ...string) (*server.Server, bootstrap.Result) {
	t.Helper()
	dir := t.TempDir()
	res, err := bootstrap.Ensure(bootstrap.Options{
		DataDir: dir, Services: services, Portals: portals, PortalSet: true,
	})
	if err != nil {
		t.Fatalf("生成引导材料失败: %v", err)
	}
	s, err := server.Start(server.Config{
		Addr:           "127.0.0.1:0",
		SettingsPath:   filepath.Join(dir, "settings.json"),
		AuthMode:       server.AuthModeStrict,
		EnrollmentPath: res.ManifestPath,
		KeyFile:        filepath.Join(dir, "keys", "settings-center.key"),
	}, log.New(io.Discard, "", 0))
	if err != nil {
		t.Fatalf("启动 strict 设置中心失败: %v", err)
	}
	t.Cleanup(func() { _ = s.Shutdown() })
	return s, res
}

// TestPortalTagRequiresBootstrapPortal：只有清单里登记为门户的名字可以声明 portal 标签；
// 非门户声明被拒且名册不变；门户不声明标签不被强制。
func TestPortalTagRequiresBootstrapPortal(t *testing.T) {
	s, res := startCenterWithPortals(t, []string{"svc-portal"}, "svc-portal", "svc-plain")
	url := centerURL(s)
	portalSeed, portalPub := newCenterIdentity(t)
	portal := dialSigned(t, url, "svc-portal", portalSeed)
	plainSeed, plainPub := newCenterIdentity(t)
	plain := dialSigned(t, url, "svc-plain", plainSeed)

	// 1. 非门户名字声明 portal → permission_denied，错误点名「未被登记为门户」，名册不变。
	before := pullRoster(t, url)
	_, err := registerIdentity(t, plain, protocol.RegisterPayload{
		Name: "svc-plain", Addr: "ws://127.0.0.1:11/spv2",
		EnrollToken: tokenOf(t, res, "svc-plain"), Pubkey: plainPub,
		Capabilities: []string{protocol.CapPortal},
	})
	expectCode(t, err, spv2.CodePermissionDenied, "非门户声明 portal 标签")
	if !strings.Contains(err.Error(), "未被登记为门户") {
		t.Fatalf("拒绝文案应指明该名字未被登记为门户，实际: %v", err)
	}
	if after := pullRoster(t, url); !reflect.DeepEqual(before, after) {
		t.Fatalf("被拒的注册不得改变名册:\nbefore: %+v\nafter:  %+v", before, after)
	}

	// 2. 同一名字不声明标签 → 正常注册（普通服务照常工作）。
	if _, err := registerIdentity(t, plain, protocol.RegisterPayload{
		Name: "svc-plain", Addr: "ws://127.0.0.1:12/spv2",
		EnrollToken: tokenOf(t, res, "svc-plain"), Pubkey: plainPub,
	}); err != nil {
		t.Fatalf("非门户名字不声明标签应能注册: %v", err)
	}
	if card, ok := cardByName(pullRoster(t, url), "svc-plain"); !ok || len(card.Capabilities) != 0 {
		t.Fatalf("非门户的名片不该带能力标签: %+v", card)
	}

	// 3. 门户名字声明标签 → 成功，且名册条目带着标签（跨会话 / 直调口径据此认签发者）。
	roster, err := registerIdentity(t, portal, protocol.RegisterPayload{
		Name: "svc-portal", Addr: "ws://127.0.0.1:13/spv2",
		EnrollToken: tokenOf(t, res, "svc-portal"), Pubkey: portalPub,
		Capabilities: []string{protocol.CapPortal},
	})
	if err != nil {
		t.Fatalf("门户名字声明 portal 标签应能注册: %v", err)
	}
	card, ok := cardByName(roster, "svc-portal")
	if !ok || len(card.Capabilities) != 1 || card.Capabilities[0] != protocol.CapPortal {
		t.Fatalf("名册里门户的标签应保留: %+v", card)
	}

	// 4. 门户不声明标签 → 允许（以后放弃标签），名册里的标签随之消失。
	// 换一条新连接：成功注册会消费掉这条连接的 hello.auth（同名重注册要重新握手）。
	portalAgain := dialSigned(t, url, "svc-portal", portalSeed)
	roster, err = registerIdentity(t, portalAgain, protocol.RegisterPayload{
		Name: "svc-portal", Addr: "ws://127.0.0.1:14/spv2",
		EnrollToken: tokenOf(t, res, "svc-portal"), Pubkey: portalPub,
	})
	if err != nil {
		t.Fatalf("门户放弃标签后仍应能注册: %v", err)
	}
	if card, ok := cardByName(roster, "svc-portal"); !ok || len(card.Capabilities) != 0 {
		t.Fatalf("放弃标签后名片不该再带 portal: %+v", card)
	}
}

// TestPortalTagRejectedInOffMode：off 模式不校验注册令牌（旧行为不变），
// 但声明 portal 标签仍要过清单准入；清单读不到时一律拒绝声明。
func TestPortalTagRejectedInOffMode(t *testing.T) {
	dir := t.TempDir()
	res, err := bootstrap.Ensure(bootstrap.Options{
		DataDir: dir, Services: []string{"svc-portal", "svc-plain"},
		Portals: []string{"svc-portal"}, PortalSet: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	s, err := server.Start(server.Config{
		Addr: "127.0.0.1:0", AuthMode: server.AuthModeOff,
		EnrollmentPath: res.ManifestPath,
	}, log.New(io.Discard, "", 0))
	if err != nil {
		t.Fatalf("启动 off 设置中心失败: %v", err)
	}
	t.Cleanup(func() { _ = s.Shutdown() })
	url := centerURL(s)

	// 非门户声明标签：即便 off 模式不校验令牌，标签与清单不一致仍拒绝。
	plain := dialCenter(t, url)
	before := pullRoster(t, url)
	_, err = registerIdentity(t, plain, protocol.RegisterPayload{
		Name: "svc-plain", Addr: "ws://127.0.0.1:21/spv2",
		EnrollToken: "bogus-token", Pubkey: testPubkey(t),
		Capabilities: []string{protocol.CapPortal},
	})
	expectCode(t, err, spv2.CodePermissionDenied, "off 模式下非门户声明标签")
	if !strings.Contains(err.Error(), "未被登记为门户") {
		t.Fatalf("拒绝文案应指明该名字未被登记为门户，实际: %v", err)
	}
	if after := pullRoster(t, url); !reflect.DeepEqual(before, after) {
		t.Fatalf("被拒的注册不得改变名册:\nbefore: %+v\nafter:  %+v", before, after)
	}

	// 同一名字不声明标签：off 模式照旧接受（不校验令牌），本地调试路径不变。
	if _, err := registerIdentity(t, plain, protocol.RegisterPayload{
		Name: "svc-plain", Addr: "ws://127.0.0.1:22/spv2", EnrollToken: "bogus-token",
	}); err != nil {
		t.Fatalf("off 模式不声明标签的注册应保持旧行为: %v", err)
	}

	// 门户声明标签：清单登记过，允许。
	if _, err := registerIdentity(t, dialCenter(t, url), protocol.RegisterPayload{
		Name: "svc-portal", Addr: "ws://127.0.0.1:23/spv2",
		Capabilities: []string{protocol.CapPortal},
	}); err != nil {
		t.Fatalf("off 模式下清单登记的门户应能声明标签: %v", err)
	}
}

// TestPortalTagWithoutManifestOff：off 模式找不到引导清单时，没有可对照的门户登记，
// 声明 portal 标签一律拒绝（fail closed）；不声明标签的注册照常。
func TestPortalTagWithoutManifestOff(t *testing.T) {
	s, err := server.Start(server.Config{
		Addr: "127.0.0.1:0", AuthMode: server.AuthModeOff,
		EnrollmentPath: filepath.Join(t.TempDir(), "bootstrap", "enrollment.json"),
	}, log.New(io.Discard, "", 0))
	if err != nil {
		t.Fatalf("启动 off 设置中心失败: %v", err)
	}
	t.Cleanup(func() { _ = s.Shutdown() })
	url := centerURL(s)

	if _, err := registerIdentity(t, dialCenter(t, url), protocol.RegisterPayload{
		Name: "svc-plain", Addr: "ws://127.0.0.1:31/spv2", EnrollToken: "bogus-token",
		Capabilities: []string{protocol.CapPortal},
	}); !spv2.IsCode(err, spv2.CodePermissionDenied) {
		t.Fatalf("没有清单时声明 portal 应被拒（fail closed），实际: %v", err)
	}
	if _, err := registerIdentity(t, dialCenter(t, url), protocol.RegisterPayload{
		Name: "svc-plain", Addr: "ws://127.0.0.1:32/spv2", EnrollToken: "bogus-token",
	}); err != nil {
		t.Fatalf("off 模式不声明标签的注册应保持旧行为: %v", err)
	}
}
