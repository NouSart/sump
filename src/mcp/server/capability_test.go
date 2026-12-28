package server

// 执行类入口的能力检查（第四步 D，mcp 侧）：各个导入方法要求 `shell` 能力。
//
// 导入方法会调用远端 MCP 工具（有真实的外部副作用），因此与 shell / batch 同口径收口：
//   - 调用方自己签发的 shell 令牌 → 调用成功、远端工具真的被调用一次；
//   - 不带令牌 → permission_denied，远端工具零调用（副作用计数断言）；
//   - guest 令牌（caps 为空）→ permission_denied；
//   - 令牌签发者是无关服务 → permission_denied。
//
// report_result / cancel_import 与导出 / 绑定管理不要求能力，仍按既有身份规则。
// 「work 的入口」在这类执行服务上的形态就是调用方自己：入口服务替自己的主体调用 mcp 时，
// 令牌的 iss 就是它的连接身份（mcp 没有 work 账本，解析不出别的入口服务）。

import (
	"context"
	"encoding/json"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/spv2"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// startCapGateway 起一个只导出不导入的 mcp 网关：远端工具每被调用一次 calls +1，
// 名册里带上 "files" 身份（给"无关签发者"用例签令牌用）。
func startCapGateway(t *testing.T) (*Server, *atomic.Int32) {
	t.Helper()
	var calls atomic.Int32
	remote := importFixture(t, lookupTool(), func(_ context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		calls.Add(1)
		var arg struct {
			Key string `json:"key"`
		}
		_ = json.Unmarshal(req.Params.Arguments, &arg)
		return &mcp.CallToolResult{StructuredContent: map[string]any{"value": "cap:" + arg.Key}}, nil
	})
	policy, err := json.Marshal(exportPolicy{
		Exports: []string{},
		Remotes: []RemoteConfig{{ID: "demo", URL: remote.URL}},
		Imports: []ImportConfig{lookupImport()},
	})
	if err != nil {
		t.Fatal(err)
	}
	s := startGateway(t, Config{CallTimeout: 5 * time.Second}, []protocol.ServiceCard{{Name: "files", Addr: testIdentityPlaceholderAddr}}, string(policy))
	return s, &calls
}

// importFrame 构造一帧 remote_lookup 调用（from 固定为 probe，令牌由用例给）。
func importFrame(t *testing.T, token string) spv2.Frame {
	t.Helper()
	f, err := spv2.NewCall(spv2.NewID(), spv2.ServiceRef("probe"), spv2.ServiceRef("mcp"),
		"remote_lookup", map[string]any{"key": "x"})
	if err != nil {
		t.Fatal(err)
	}
	f.Cap = token
	return f
}

// callImportFrame 发一帧并通过 /spv2 拿回执（错误原样返回给用例断言）。
func callImportFrame(t *testing.T, c *spv2.Client, f spv2.Frame) (map[string]any, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	resp, err := c.Call(ctx, f)
	if err != nil {
		return nil, err
	}
	var out map[string]any
	if err := protocol.DecodeRaw(resp.Body, &out); err != nil {
		t.Fatalf("导入回执解析失败: %v", err)
	}
	return out, nil
}

// assertImportDenied 断言一次被拒的导入零副作用：错误是 permission_denied 且点名 shell 能力、
// 远端工具一次都没被调用。
func assertImportDenied(t *testing.T, calls *atomic.Int32, err error) {
	t.Helper()
	if !spv2.IsCode(err, spv2.CodePermissionDenied) {
		t.Fatalf("应回 permission_denied，实际 %v", err)
	}
	if !strings.Contains(err.Error(), protocol.CapShell) {
		t.Fatalf("错误信息应点名缺少的能力 %q: %v", protocol.CapShell, err)
	}
	time.Sleep(100 * time.Millisecond) // 给"偷偷调用了远端"留出暴露窗口
	if n := calls.Load(); n != 0 {
		t.Fatalf("被拒的导入竟然调用了远端工具 %d 次", n)
	}
}

// TestImportAcceptsShellTokenFromCaller：调用方自己签发的 shell 令牌 → 调用成功、远端真的被调用。
func TestImportAcceptsShellTokenFromCaller(t *testing.T) {
	s, calls := startCapGateway(t)
	c := dialIdentity(t, s.WsURL(), "probe")

	out, err := callImportFrame(t, c, importFrame(t, testIdentityShellToken(t, "probe")))
	if err != nil {
		t.Fatalf("带自己签发的 shell 令牌应被受理: %v", err)
	}
	if out["phase"] != "completed" {
		t.Fatalf("导入应完成: %#v", out)
	}
	if n := calls.Load(); n != 1 {
		t.Fatalf("受理后远端工具应被调用 1 次，实际 %d", n)
	}
}

// TestImportWithoutShellTokenDenied：不带令牌 → permission_denied 且零副作用。
func TestImportWithoutShellTokenDenied(t *testing.T) {
	s, calls := startCapGateway(t)
	c := dialIdentity(t, s.WsURL(), "probe")

	_, err := callImportFrame(t, c, importFrame(t, ""))
	assertImportDenied(t, calls, err)
}

// TestImportGuestTokenDenied：guest 令牌（caps 为空）→ permission_denied 且零副作用。
func TestImportGuestTokenDenied(t *testing.T) {
	s, calls := startCapGateway(t)
	c := dialIdentity(t, s.WsURL(), "probe")

	guest, err := protocol.SignCapability(testIdentitySeed("probe"), protocol.CapabilityClaims{
		V: 1, Iss: "probe", Sub: "guest:42", Role: protocol.RoleGuest,
		Caps: []string{}, Exp: time.Now().Add(time.Hour).Unix(), Jti: spv2.NewID(),
	})
	if err != nil {
		t.Fatal(err)
	}
	_, runErr := callImportFrame(t, c, importFrame(t, guest))
	assertImportDenied(t, calls, runErr)
}

// TestImportTokenFromUnrelatedIssuerDenied：签发者不是调用方自己 → 令牌对本次调用无效，
// 按"没有能力"拒绝，零副作用。
func TestImportTokenFromUnrelatedIssuerDenied(t *testing.T) {
	s, calls := startCapGateway(t)
	c := dialIdentity(t, s.WsURL(), "probe")

	// 名册里有 files 的公钥：令牌能验签通过，但它不是本次调用方，也没有 work 入口的授权。
	token := testIdentityShellToken(t, "files")
	_, err := callImportFrame(t, c, importFrame(t, token))
	assertImportDenied(t, calls, err)
	if !strings.Contains(err.Error(), "没有可用的能力令牌") {
		t.Fatalf("无关签发者应落到「没有可用的能力令牌」，实际: %v", err)
	}
}
