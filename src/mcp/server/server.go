// Package server translates explicit capabilities between MCP and SUMP.
// The settings center discovers one service; external servers stay behind it.
package server

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"os"
	"reflect"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/service"
	"github.com/NouSart/sump/spv2"
	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type credential struct {
	value string
	hash  [32]byte
	owner string
}

type Server struct {
	cfg             Config
	svc             *service.Service
	http            *HTTPServer
	imports         *Imports
	bindings        map[string]Binding
	policy          atomic.Pointer[exportPolicy]
	startup         *exportPolicy
	token           atomic.Pointer[credential]
	mu              sync.Mutex
	started, closed bool
	cancel          context.CancelFunc
	calls           int
	principalCalls  map[string]int
	lifetime        context.Context
	asyncImports    *asyncImports
	importExecs     *importExecLedger
	jobs            *Jobs
	controls        int
}

func New(cfg Config) (*Server, error) {
	if err := cfg.defaults(); err != nil {
		return nil, err
	}
	s := &Server{cfg: cfg, bindings: BuiltinBindings(), principalCalls: make(map[string]int), asyncImports: newAsyncImports(), importExecs: newImportExecLedger()}
	s.jobs = NewJobs(JobsConfig{MaxJobs: cfg.MaxJobs, MaxBytes: cfg.MaxOutputBytes / 4, MaxEarlyReports: 8, TTL: cfg.JobTTL, Timeout: cfg.AsyncTimeout})
	p, err := readPolicy(cfg.ConfigPath, s.bindings)
	if err != nil {
		return nil, err
	}
	s.startup = p
	s.policy.Store(p)
	s.imports, err = NewImports(p.Remotes, p.Imports, cfg.CallTimeout, cfg.MaxOutputBytes, func(key string) (string, uint64) { return s.svc.SettingSnapshot(key) })
	if err != nil {
		return nil, err
	}
	s.svc = service.New(service.Config{Name: "mcp", Title: "MCP 协议翻译", Listen: cfg.Listen, Center: cfg.Center, Logger: cfg.Logger, SecretFile: cfg.SecretFile, MaxMessageBytes: cfg.MaxMessageBytes,
		ActionTimeout: cfg.CallTimeout,
		EnrollFile:    cfg.EnrollFile,
		KeyFile:       cfg.KeyFile,
		AuthMode:      cfg.AuthMode,
		Description:   "Translate explicitly enabled capabilities between SUMP and MCP.",
		// 名片声明不手写：由 NativeMethods 声明、registerNativeMethods 注册的 method
		// 就是名册的声明面（见 imports.go 的 NativeMethods）。
		// 幂等重放由骨架统一做（异步 import 在名片上声明了 idempotent:true）；
		// 保留时长与名片声明同值。
		IdempotencyTTL: importIdempotencyTTL,
	})
	s.svc.HandleSecretWithCommit("http.token", validateToken, s.commitToken)
	for _, r := range p.Remotes {
		s.svc.HandleSecret(r.SecretKey(), ValidateRemoteToken)
	}
	for _, item := range [][2]string{{"name", "mcp"}, {"addr", cfg.Listen}, {"center", cfg.Center}, {"http.addr", cfg.HTTP.Listen}, {"config.path", cfg.ConfigPath}} {
		s.svc.HandleReadOnly(item[0], item[1])
	}
	s.registerNativeMethods()
	// owner 侧控制面（R-029）：owner_status 按导入受理句柄回报执行维；
	// cancel 只撤本地等待，pause / resume 回 not_supported（见 owner_control.go）。
	s.svc.SetOwnerControl(s)
	s.http, err = NewHTTPServer(cfg.HTTP, s.configureMCP, s.verifyToken)
	if err != nil {
		s.imports.Close()
		return nil, err
	}
	return s, nil
}

func (s *Server) Start(ctx context.Context) error {
	s.mu.Lock()
	if s.started || s.closed {
		s.mu.Unlock()
		return errors.New("MCP service already started or closed")
	}
	s.started = true
	ctx, s.cancel = context.WithCancel(ctx)
	s.lifetime = ctx
	s.mu.Unlock()
	if err := s.svc.Start(ctx); err != nil {
		s.Close()
		return err
	}
	host, _, _ := net.SplitHostPort(s.cfg.HTTP.Listen)
	ip := net.ParseIP(host)
	if host != "localhost" && (ip == nil || !ip.IsLoopback()) && s.token.Load() == nil {
		s.Close()
		return errors.New("remote MCP listener requires a provisioned http.token secret")
	}
	if err := s.http.Start(ctx); err != nil {
		s.svc.Report("internal", "MCP HTTP listener failed to start")
		s.Close()
		return err
	}
	for _, remote := range s.startup.Remotes {
		if strings.TrimRight(remote.URL, "/") == strings.TrimRight(s.HTTPURL(), "/") {
			s.Close()
			return errors.New("MCP cannot import its own endpoint")
		}
	}
	go s.maintain(ctx)
	return nil
}

func (s *Server) Close() {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	cancel := s.cancel
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	s.jobs.Close()
	s.imports.Close()
	_ = s.http.Close()
	drainCtx, drainCancel := context.WithTimeout(context.Background(), s.cfg.DeliveryTimeout+time.Second)
	if err := s.asyncImports.Close(drainCtx); err != nil {
		s.cfg.Logger.Printf("MCP async shutdown: %v", err)
	}
	drainCancel()
	s.svc.Shutdown()
}

func (s *Server) WsURL() string   { return s.svc.WsURL() }
func (s *Server) HTTPURL() string { return s.http.URL() }

// ReloadPolicy atomically replaces export permissions. Imports and destinations
// are startup declarations; changing them requires restart, never partial apply.
// Removing the file revokes exports but does not unregister running imports.
func (s *Server) ReloadPolicy() error {
	p, err := readPolicy(s.cfg.ConfigPath, s.bindings)
	if err != nil {
		return err
	}
	if _, err := os.Stat(s.cfg.ConfigPath); errors.Is(err, os.ErrNotExist) {
		p.Remotes, p.Imports = s.startup.Remotes, s.startup.Imports
	}
	if !reflect.DeepEqual(p.Remotes, s.startup.Remotes) || !reflect.DeepEqual(p.Imports, s.startup.Imports) {
		return errors.New("MCP imports or remotes changed; restart required")
	}
	s.mu.Lock()
	s.policy.Store(p)
	s.mu.Unlock()
	return nil
}

func (s *Server) maintain(ctx context.Context) {
	t := time.NewTicker(s.cfg.ReloadInterval)
	defer t.Stop()
	lastError := ""
	for {
		select {
		case <-ctx.Done():
			s.Close()
			return
		case err := <-s.http.Errors():
			s.svc.Report("internal", err.Error())
		case <-t.C:
			s.jobs.Sweep()
			message := ""
			if err := s.ReloadPolicy(); err != nil {
				message = err.Error()
			}
			if message != "" && message != lastError {
				s.svc.Report("internal", message)
			}
			lastError = message
		}
	}
}

func validateToken(value string) error {
	if value != "" && (len(value) < 32 || len(value) > 4096 || strings.ContainsAny(value, " \t\r\n")) {
		return errors.New("http.token must be 32–4096 bytes without whitespace")
	}
	return nil
}

// 秘密保存成功后才切换身份；失败轮换不会丢失既有任务的归属。
// 成功改回曾经用过的值仍生成新身份，不能恢复旧任务的访问权。
func (s *Server) commitToken(value string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	old := s.token.Load()
	if old != nil && old.value == value {
		return
	}
	if value == "" {
		s.token.Store(nil)
	} else {
		s.token.Store(&credential{value: value, hash: sha256.Sum256([]byte(value)), owner: "http:" + protocol.NewID()})
	}
}

func (s *Server) verifyToken(_ context.Context, value string, _ *http.Request) (*auth.TokenInfo, error) {
	c := s.token.Load()
	hash := sha256.Sum256([]byte(value))
	// 发布期间仍核对骨架的已提交值，防止旧身份通过后续派发检查。
	if c == nil || subtle.ConstantTimeCompare(hash[:], c.hash[:]) != 1 || s.svc.SettingValue("http.token") != c.value {
		return nil, auth.ErrInvalidToken
	}
	return &auth.TokenInfo{UserID: c.owner}, nil
}

// available 判断一条导出绑定当前是否可见 / 可调用：显式导出允许、名册目标声明了该动作且是
// 工具、异步属性与绑定一致。
//
// 声明来源只认目标卡上的 method（名册以 methods 为准）：找不到该动作就是不可用，
// 没有第二条声明面可回退。
func (s *Server) available(b Binding) bool {
	if !s.policy.Load().allows(b.Name) {
		return false
	}
	for _, card := range s.svc.Roster() {
		if card.Name != b.Service {
			continue
		}
		for _, m := range card.Methods {
			if m.Name == b.Action {
				return m.Tool && m.LongRunning == b.Async
			}
		}
	}
	return false
}

func (s *Server) configureMCP(ms *mcp.Server) {
	s.configureJobResources(ms)
	for _, b := range s.bindings {
		ms.AddTool(b.Tool, func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return s.callTool(ctx, req, b), nil
		})
	}
	ms.AddReceivingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			if method == "tools/list" {
				out := &mcp.ListToolsResult{Cacheable: mcp.Cacheable{CacheScope: "private", TTLMs: 0}, Tools: []*mcp.Tool{}}
				for _, b := range s.bindings {
					if s.available(b) {
						out.Tools = append(out.Tools, b.Tool)
					}
				}
				sort.Slice(out.Tools, func(i, j int) bool { return out.Tools[i].Name < out.Tools[j].Name })
				return out, nil
			}
			return next(ctx, method, req)
		}
	})
}

// Admission is the local commitment to dispatch. Revocation before admission
// wins; admitted work can still reach the backend after a subsequent revocation.
func (s *Server) acquire(principal string, b *Binding) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return errors.New("MCP service closed")
	}
	if b != nil {
		c := s.token.Load()
		if c == nil || c.owner != principal || s.svc.SettingValue("http.token") != c.value {
			return errors.New("credential revoked")
		}
		if !s.available(*b) {
			return errors.New("tool is not enabled or its SUMP contract is unavailable")
		}
	}
	if s.calls >= s.cfg.MaxCalls || s.principalCalls[principal] >= s.cfg.MaxCallsPerPrincipal {
		return errors.New("MCP call concurrency limit reached")
	}
	s.calls++
	s.principalCalls[principal]++
	return nil
}
func (s *Server) release(principal string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls--
	s.principalCalls[principal]--
	if s.principalCalls[principal] == 0 {
		delete(s.principalCalls, principal)
	}
}

// importCall 只接收原始 MessagePack body 与路由字段；入站 import 只走
// /spv2 原生 method，不构造 v1 跳转载荷，也不合成信封。
// 没有账本帧头的调用走零值路由：补报回原调用方 from、不发受理补报、载荷不带账本标识，
// 与改动前完全一致（原生入口见 native.go 的 importRouteOf）。
func (s *Server) importCall(ctx context.Context, action string, body []byte, caller, trace string) (any, error) {
	return s.importCallRouted(ctx, action, body, &importRoute{caller: caller, reportTo: spv2.ServiceRef(caller), trace: trace})
}

// importCallRouted 与 importCall 相同，但带上受理帧头决定的补报路由（call_id / report_to）。
// SUMP From 是可信内网里的路由身份，不是凭据；外部 HTTP 调用方不能选择它，也不能从这里调用导入。
func (s *Server) importCallRouted(ctx context.Context, action string, body []byte, route *importRoute) (any, error) {
	if s.imports.IsAsync(action) {
		return s.asyncImport(ctx, action, body, route)
	}
	principal := "sump:" + route.caller
	if err := s.acquire(principal, nil); err != nil {
		return nil, err
	}
	defer s.release(principal)
	return s.imports.HandleBody(ctx, action, body)
}

func (s *Server) callTool(ctx context.Context, req *mcp.CallToolRequest, b Binding) *mcp.CallToolResult {
	if req.Extra == nil || req.Extra.TokenInfo == nil {
		return s.failure("rejected", "authenticated principal required")
	}
	input, err := b.DecodeInput(req.Params.Arguments)
	if err != nil {
		return s.failure("rejected", err.Error())
	}
	principal := req.Extra.TokenInfo.UserID
	if b.Name == "timer__cancel" {
		return s.cancelTimer(ctx, principal, b, input.(string))
	}
	if err = s.acquire(principal, &b); err != nil {
		return s.failure("rejected", err.Error())
	}
	if b.Async {
		return s.callAsyncTool(ctx, principal, b, input)
	}
	defer s.release(principal)
	callCtx, cancel := context.WithTimeout(ctx, s.cfg.CallTimeout)
	defer cancel()
	raw, err := s.svc.Call(callCtx, b.Service, b.Action, input, protocol.NewID())
	if err != nil {
		phase := "failed"
		if errors.Is(callCtx.Err(), context.DeadlineExceeded) {
			phase = "timed_out"
		}
		return s.failure(phase, "backend outcome unknown; no automatic retry: "+err.Error())
	}
	result, err := b.DecodeOutput(raw, s.cfg.MaxOutputBytes/8, input)
	if err != nil {
		s.svc.Report("internal", "MCP adapter received an incompatible SUMP result")
		return s.failure("failed", err.Error())
	}
	return s.result(result, false)
}

func (s *Server) result(value map[string]any, failed bool) *mcp.CallToolResult {
	raw, err := json.Marshal(value)
	if err != nil {
		return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: "result encoding failed"}}}
	}
	res := &mcp.CallToolResult{IsError: failed, StructuredContent: value, Content: []mcp.Content{&mcp.TextContent{Text: string(raw)}}}
	wire, err := json.Marshal(res)
	if err != nil || len(wire) > s.cfg.MaxOutputBytes {
		return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: "result exceeds MCP output limit"}}}
	}
	return res
}
func (s *Server) failure(phase, reason string) *mcp.CallToolResult {
	if c := s.token.Load(); c != nil {
		reason = strings.ReplaceAll(reason, c.value, "[redacted]")
	}
	for _, r := range s.startup.Remotes {
		if token := s.svc.SettingValue(r.SecretKey()); token != "" {
			reason = strings.ReplaceAll(reason, token, "[redacted]")
		}
	}
	return s.result(map[string]any{"phase": phase, "reason": utf8Prefix(reason, 2048)}, true)
}
