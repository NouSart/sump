package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/spv2"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const gatewayToken = "gateway-test-secret-01234567890123456789"

// nativePeer 是一个最小的原生 /spv2 对端桩：卡片按 methods 声明方法，
// 每次 call 交给 fn；fn 的返回值即 reply body，error 变成 error reply。
// 设置中心、后端服务、补报接收方都用它扮演。
type nativePeer struct {
	http *httptest.Server
}

func newNativePeer(t *testing.T, name string, methods []string, fn func(call *spv2.Call) (any, error)) *nativePeer {
	t.Helper()
	card := spv2.Card{
		Protocol: spv2.ProtocolVersion, Name: name, Actor: spv2.ServiceRef(name), Version: "stub/1",
		Limits: spv2.Limits{MaxBody: 1 << 20},
	}
	for _, method := range methods {
		card.Methods = append(card.Methods, spv2.Method{Name: method, Shape: spv2.ShapeCall})
	}
	// 每个对端同时扮演账本：带 work + report_to 的派发会让 mcp 来问 cap_verify
	// （第四步 D 收口：能力由账本裁定，工具有 work 时不再自己猜签发者）。
	card.Methods = append(card.Methods, spv2.Method{Name: "cap_verify", Shape: spv2.ShapeCall})
	srv, err := spv2.NewServer(card)
	if err != nil {
		t.Fatal(err)
	}
	for _, method := range methods {
		srv.Handle(method, func(_ context.Context, call *spv2.Call) error {
			out, e := fn(call)
			if e != nil {
				return call.ReplyError(spv2.CodeInternal, e.Error(), false, nil)
			}
			return call.Reply(out)
		})
	}
	srv.Handle("cap_verify", func(_ context.Context, call *spv2.Call) error {
		// 替身不读会话库：带了令牌就回「账本确认、具备 shell」
		// （这些用例验的是补报路由 / 幂等，不是能力口径）。
		if call.Frame.Cap == "" {
			return call.Reply(protocol.CapVerifyResult{OK: false})
		}
		return call.Reply(protocol.CapVerifyResult{OK: true, Caps: []string{protocol.CapShell}})
	})
	p := &nativePeer{}
	p.http = httptest.NewServer(srv.Handler())
	t.Cleanup(p.http.Close)
	return p
}

// URL 返回桩自己的原生服务地址（以 /spv2 结尾）；卡片地址必须用它。
func (p *nativePeer) URL() string {
	return "ws" + strings.TrimPrefix(p.http.URL, "http") + "/spv2"
}

// registerLog 收集 mcp 向设置中心注册的名片载荷（methods 契约断言用）。
type registerLog struct {
	mu       sync.Mutex
	payloads []protocol.RegisterPayload
}

func (l *registerLog) add(p protocol.RegisterPayload) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.payloads = append(l.payloads, p)
}

func (l *registerLog) last() (protocol.RegisterPayload, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.payloads) == 0 {
		return protocol.RegisterPayload{}, false
	}
	return l.payloads[len(l.payloads)-1], true
}

func startGateway(t *testing.T, cfg Config, cards []protocol.ServiceCard, exports string) *Server {
	t.Helper()
	s, _ := startGatewayCaptured(t, cfg, cards, exports)
	return s
}

// startGatewayCaptured 与 startGateway 相同，但把注册名片载荷留一份给断言用。
func startGatewayCaptured(t *testing.T, cfg Config, cards []protocol.ServiceCard, exports string) (*Server, *registerLog) {
	t.Helper()
	regs := &registerLog{}
	center := newNativePeer(t, "settings-center", []string{"register", "report"}, func(call *spv2.Call) (any, error) {
		if call.Frame.Method == "register" {
			var reg protocol.RegisterPayload
			if err := call.Frame.DecodeBody(&reg); err != nil {
				return nil, err
			}
			regs.add(reg)
			// strict：名册要带上各测试身份的公钥，入站 hello 才验得过。
			return testRoster(cards), nil
		}
		return map[string]any{"ok": true}, nil
	})
	dir := t.TempDir()
	cfg.Listen = "127.0.0.1:0"
	cfg.Center = center.URL()
	cfg.HTTP.Listen = "127.0.0.1:0"
	cfg.SecretFile = filepath.Join(dir, "secret.json")
	cfg.ConfigPath = filepath.Join(dir, "mcp.json")
	cfg.Logger = log.New(io.Discard, "", 0)
	// 显式 strict（默认也是它）；密钥只放内存，测试不往仓库目录写文件。
	if cfg.AuthMode == "" {
		cfg.AuthMode = "strict"
	}
	if cfg.KeyFile == "" {
		cfg.KeyFile = "-"
	}
	if err := os.WriteFile(cfg.ConfigPath, []byte(exports), 0600); err != nil {
		t.Fatal(err)
	}
	secret, _ := json.Marshal(map[string]any{"version": 1, "secrets": map[string]string{"http.token": gatewayToken}})
	if err := os.WriteFile(cfg.SecretFile, secret, 0600); err != nil {
		t.Fatal(err)
	}
	s, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	return s, regs
}

func gatewayClient(t *testing.T, s *Server, token string) *mcp.ClientSession {
	t.Helper()
	c := mcp.NewClient(&mcp.Implementation{Name: "gateway-test", Version: "1"}, nil)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	cs, err := c.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: s.HTTPURL(), HTTPClient: &http.Client{Transport: httpAuthTransport{token}}, DisableStandaloneSSE: true, MaxRetries: -1}, &mcp.ClientSessionOptions{ProtocolVersion: protocolVersion})
	if err != nil {
		t.Fatal(err)
	}
	if cs.InitializeResult().ProtocolVersion != protocolVersion {
		t.Fatal("unexpected protocol fallback")
	}
	t.Cleanup(func() { _ = cs.Close() })
	return cs
}

func gatewayCall(t *testing.T, c *mcp.ClientSession, name string, args any) *mcp.CallToolResult {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	r, err := c.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestGatewayToolContractAndRevocation(t *testing.T) {
	var calls atomic.Int32
	peer := newNativePeer(t, "files", []string{"read"}, func(call *spv2.Call) (any, error) {
		calls.Add(1)
		// 原生帧里来源即结果归属（boss）：mcp 作为入口自己发起这一跳。
		if call.Frame.From.ID != "mcp" || call.Frame.Work == "" {
			t.Errorf("bad routing: %+v", call.Frame)
		}
		return protocol.FileReadResult{ID: "sample", Filename: "sample.txt", Text: strings.Repeat("你好\n<", 10000)}, nil
	})
	s := startGateway(t, Config{}, []protocol.ServiceCard{{Name: "files", Addr: peer.URL(), Methods: []spv2.Method{{Name: "read", Tool: true}}}, {Name: "shell", Addr: peer.URL(), Methods: []spv2.Method{{Name: "run", LongRunning: true, Tool: false}}}}, `{"exports":["files__read"]}`)
	c := gatewayClient(t, s, gatewayToken)
	list, err := c.ListTools(t.Context(), nil)
	if err != nil || len(list.Tools) != 1 || list.Tools[0].Name != "files__read" {
		t.Fatalf("tool:false bypass: %+v %v", list, err)
	}
	if r, err := c.CallTool(t.Context(), &mcp.CallToolParams{Name: "shell__run", Arguments: map[string]any{"command": "Get-Date"}}); err == nil && !r.IsError {
		t.Fatal("unexported tool callable")
	}
	r := gatewayCall(t, c, "files__read", map[string]any{"id": "sample"})
	if r.IsError {
		t.Fatalf("read failed: %+v", r)
	}
	encoded, _ := json.Marshal(r)
	if len(encoded) > s.cfg.MaxOutputBytes || !strings.Contains(string(encoded), `"truncated":true`) {
		t.Fatal("output not correctly bounded and marked")
	}
	if err := os.WriteFile(s.cfg.ConfigPath, []byte(`{"exports":[]}`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := s.ReloadPolicy(); err != nil {
		t.Fatal(err)
	}
	list, err = c.ListTools(t.Context(), nil)
	if err != nil || len(list.Tools) != 0 {
		t.Fatalf("revocation not listed: %+v %v", list, err)
	}
	if r := gatewayCall(t, c, "files__read", map[string]any{"id": "sample"}); !r.IsError {
		t.Fatal("revoked tool callable")
	}
	if calls.Load() != 1 {
		t.Fatalf("unexpected dispatches: %d", calls.Load())
	}
}

func TestGatewayFileReadContinuation(t *testing.T) {
	received := make(chan protocol.FileReadPayload, 1)
	peer := newNativePeer(t, "files", []string{"read"}, func(call *spv2.Call) (any, error) {
		var in protocol.FileReadPayload
		if err := call.Frame.DecodeBody(&in); err != nil {
			return nil, err
		}
		received <- in
		return protocol.FileReadResult{
			ID: in.ID, Filename: "f.txt", Text: "second block", Truncated: true,
			Total: 30, Next: 22, Warnings: []string{"sheet 2 failed"},
		}, nil
	})
	s := startGateway(t, Config{}, []protocol.ServiceCard{{Name: "files", Addr: peer.URL(), Methods: []spv2.Method{{Name: "read", Tool: true}}}}, `{"exports":["files__read"]}`)
	c := gatewayClient(t, s, gatewayToken)
	r := gatewayCall(t, c, "files__read", map[string]any{"id": "f", "offset": 10, "limit": 12})
	if r.IsError {
		t.Fatalf("read failed: %+v", r)
	}
	select {
	case in := <-received:
		if in.ID != "f" || in.Offset != 10 || in.Limit != 12 {
			t.Fatalf("续读参数没有到 files: %#v", in)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("files 未收到调用")
	}
	encoded, _ := json.Marshal(r.StructuredContent)
	for _, want := range []string{`"next":22`, `"total":30`, `"warnings":["sheet 2 failed"]`, `"truncated":true`, `"text":"second block"`} {
		if !strings.Contains(string(encoded), want) {
			t.Fatalf("结果缺少 %s: %s", want, encoded)
		}
	}
}

func TestGatewayCallLimitAndRecovery(t *testing.T) {
	entered := make(chan struct{}, 2)
	release := make(chan struct{})
	peer := newNativePeer(t, "files", []string{"read"}, func(*spv2.Call) (any, error) {
		entered <- struct{}{}
		<-release
		return protocol.FileReadResult{ID: "x", Text: "ok"}, nil
	})
	s := startGateway(t, Config{MaxCalls: 1, MaxCallsPerPrincipal: 1}, []protocol.ServiceCard{{Name: "files", Addr: peer.URL(), Methods: []spv2.Method{{Name: "read", Tool: true}}}}, `{"exports":["files__read"]}`)
	c := gatewayClient(t, s, gatewayToken)
	var once sync.Once
	defer once.Do(func() { close(release) })
	done := make(chan error, 1)
	go func() {
		_, err := c.CallTool(t.Context(), &mcp.CallToolParams{Name: "files__read", Arguments: map[string]any{"id": "x"}})
		done <- err
	}()
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("call not dispatched")
	}
	r := gatewayCall(t, c, "files__read", map[string]any{"id": "x"})
	if !r.IsError {
		t.Fatal("concurrency limit bypassed")
	}
	once.Do(func() { close(release) })
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if r := gatewayCall(t, c, "files__read", map[string]any{"id": "x"}); r.IsError {
		t.Fatal("slot not released")
	}
}

func TestGatewayTimeoutNeverReplays(t *testing.T) {
	var calls atomic.Int32
	release := make(chan struct{})
	peer := newNativePeer(t, "files", []string{"read"}, func(*spv2.Call) (any, error) {
		calls.Add(1)
		<-release
		return protocol.FileReadResult{ID: "x", Text: "finished after caller timeout"}, nil
	})
	s := startGateway(t, Config{CallTimeout: 50 * time.Millisecond}, []protocol.ServiceCard{{Name: "files", Addr: peer.URL(), Methods: []spv2.Method{{Name: "read", Tool: true}}}}, `{"exports":["files__read"]}`)
	c := gatewayClient(t, s, gatewayToken)
	defer close(release)
	r := gatewayCall(t, c, "files__read", map[string]any{"id": "x"})
	raw, _ := json.Marshal(r.StructuredContent)
	if !r.IsError || !strings.Contains(string(raw), `"phase":"timed_out"`) || !strings.Contains(string(raw), `outcome unknown`) {
		t.Fatalf("timeout claimed outcome: %s", raw)
	}
	if calls.Load() != 1 {
		t.Fatalf("ambiguous execution replayed: %d", calls.Load())
	}
}

func TestGatewaySecretRotationAndErrorRedaction(t *testing.T) {
	peer := newNativePeer(t, "files", []string{"read"}, func(*spv2.Call) (any, error) {
		return nil, errors.New("backend error " + gatewayToken)
	})
	s := startGateway(t, Config{}, []protocol.ServiceCard{{Name: "files", Addr: peer.URL(), Methods: []spv2.Method{{Name: "read", Tool: true}}}}, `{"exports":["files__read"]}`)
	c := gatewayClient(t, s, gatewayToken)
	r := gatewayCall(t, c, "files__read", map[string]any{"id": "x"})
	raw, _ := json.Marshal(r)
	if !r.IsError || strings.Contains(string(raw), gatewayToken) || !strings.Contains(string(raw), "backend error") {
		t.Fatalf("wrong error redaction: %s", raw)
	}
	if err := s.svc.ApplySetting("http.token", "replacement-token-01234567890123456789"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	if _, err := c.ListTools(ctx, nil); err == nil {
		t.Fatal("old token survived rotation")
	}
	if _, err := s.verifyToken(ctx, gatewayToken, nil); err == nil {
		t.Fatal("old token accepted")
	}
}

func TestPolicyAtomicReloadAndDefaults(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mcp.json")
	s, err := New(Config{ConfigPath: path, SecretFile: "-"})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if s.policy.Load().allows("shell__run") {
		t.Fatal("dangerous tool enabled by default")
	}
	if err = os.WriteFile(path, []byte(`{"exports":["files__read"]}`), 0600); err != nil {
		t.Fatal(err)
	}
	if err = s.ReloadPolicy(); err != nil {
		t.Fatal(err)
	}
	for _, invalid := range []string{`{"exports":["unknown"]}`, `{"Exports":[]}`, `{"exports":[],"exports":["shell__run"]}`, `{"exports":null}`} {
		if err = os.WriteFile(path, []byte(invalid), 0600); err != nil {
			t.Fatal(err)
		}
		if s.ReloadPolicy() == nil {
			t.Fatalf("accepted ambiguous config: %s", invalid)
		}
		if !s.policy.Load().allows("files__read") {
			t.Fatal("invalid reload changed current policy")
		}
	}
	if err = os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err = s.ReloadPolicy(); err != nil || s.policy.Load().allows("files__read") {
		t.Fatal("missing config did not revoke exports")
	}
}

func TestFailedSecretPersistenceDoesNotAuthorizeToken(t *testing.T) {
	s := startGateway(t, Config{}, nil, `{"exports":[]}`)
	if err := os.Remove(s.cfg.SecretFile); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(s.cfg.SecretFile, 0700); err != nil {
		t.Fatal(err)
	}
	// The secret destination is deliberately a directory: atomic rename must
	// fail, without depending on OS-specific permission or administrator rules.
	// strict：configure 的调用方是设置中心，连接用它的登记身份签名；第四步 C 起改设置
	// 还要持 admin 能力——替身名册里中心名片是占位地址，服务反查不到中心身份，所以带令牌。
	c, err := spv2.Dial(t.Context(), s.WsURL(), spv2.WithHelloAuthSigner(testIdentitySigner("settings-center")))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	const replacement = "replacement-secret-01234567890123456789"
	call, err := spv2.NewCall("work-configure", spv2.ServiceRef("settings-center"), spv2.ServiceRef("mcp"), "configure",
		protocol.ConfigurePayload{Key: "http.token", Value: replacement})
	if err != nil {
		t.Fatal(err)
	}
	call.Cap = testIdentityAdminToken(t, "settings-center")
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	_, err = c.Call(ctx, call)
	// 断言不能只看「有错误」：被鉴权拒掉也会返回错误，那样这条用例就测不到落盘失败了。
	// 这里要求错误来自秘密落盘（configure 已经过鉴权、走到了持久化那一步）。
	if err == nil || !strings.Contains(err.Error(), "秘密落盘失败") {
		t.Fatalf("configure 应因秘密落盘失败被拒（不是鉴权拒绝）: %v", err)
	}
	if _, err = s.verifyToken(ctx, replacement, nil); err == nil {
		t.Fatal("rejected credential was authorized")
	}
	// 落盘失败 = 这次轮换没发生：旧凭据必须仍然可用（否则入口会全体 401）。
	if _, err = s.verifyToken(ctx, gatewayToken, nil); err != nil {
		t.Fatalf("failed rotation must leave the previous credential usable: %v", err)
	}
}

func TestGatewayRevocationBeforeDispatch(t *testing.T) {
	var dispatched atomic.Int32
	peer := newNativePeer(t, "files", []string{"read"}, func(*spv2.Call) (any, error) {
		dispatched.Add(1)
		return protocol.FileReadResult{ID: "x", Text: "ok"}, nil
	})
	s := startGateway(t, Config{}, []protocol.ServiceCard{{Name: "files", Addr: peer.URL(), Methods: []spv2.Method{{Name: "read", Tool: true}}}}, `{"exports":["files__read"]}`)
	identity, err := s.verifyToken(t.Context(), gatewayToken, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.svc.ApplySetting("http.token", "replacement-secret-01234567890123456789"); err != nil {
		t.Fatal(err)
	}
	req := &mcp.CallToolRequest{Params: &mcp.CallToolParamsRaw{Name: "files__read", Arguments: json.RawMessage(`{"id":"x"}`)}, Extra: &mcp.RequestExtra{TokenInfo: identity}}
	result := s.callTool(t.Context(), req, s.bindings["files__read"])
	if !result.IsError || dispatched.Load() != 0 {
		t.Fatal("preauthenticated revoked credential dispatched")
	}
}

func TestPolicyImportsRequireRestartWithoutPartialApply(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mcp.json")
	old := exportPolicy{Exports: []string{"files__read"}, Remotes: []RemoteConfig{{ID: "demo", URL: "http://127.0.0.1:1/mcp"}}, Imports: []ImportConfig{lookupImport()}}
	write := func(p exportPolicy) {
		t.Helper()
		raw, _ := json.Marshal(p)
		if err := os.WriteFile(path, raw, 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(old)
	s, err := New(Config{ConfigPath: path, SecretFile: "-"})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	changed := old
	changed.Exports = []string{}
	changed.Imports = []ImportConfig{lookupImport()}
	changed.Imports[0].Action = "replacement_lookup"
	write(changed)
	if err = s.ReloadPolicy(); err == nil {
		t.Fatal("runtime import replacement accepted")
	}
	if !s.policy.Load().allows("files__read") || s.imports.NativeMethods()[0].Name != "remote_lookup" {
		t.Fatal("mixed config partially applied")
	}
	fresh, err := New(Config{ConfigPath: path, SecretFile: "-"})
	if err != nil {
		t.Fatal(err)
	}
	defer fresh.Close()
	if fresh.policy.Load().allows("files__read") || fresh.imports.NativeMethods()[0].Name != "replacement_lookup" {
		t.Fatal("restart did not load new declarations")
	}
}
