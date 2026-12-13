package tests

// 严格鉴权模式的起栈助手（第四步 B 的测试迁移第一块）。
//
// 为什么需要它：strict 下「调用方身份」来自 hello 验签得到的连接身份（见
// src/service/auth.go 的 Caller），帧里的 from.id 必须等于它；设置中心的 strict 注册
// 要求出示该名字的注册令牌与验签公钥（见 src/settings-center/server/hello_auth.go）。
// 因此测试不能再「裸拨号 + 在帧里自称 from」，必须先登记名字、再用这个名字的私钥签名连接。
//
// 使用顺序是**强制**的（尤其第 1、2 步）：
//
//	h := newAuthHarness(t)
//	h.Enroll("settings-center", "session", "experience", "reasoner", "e2e-boss") // 1. 先登记全部名字
//	h.Bootstrap(t)                                                              // 2. 生成引导材料（只此一次）
//	startProc(t, scBin, append(h.CenterArgs(t), "-addr", addr, "-settings", "")...) // 3. 再起设置中心
//	waitWSReady(t, centerURL, 60*time.Second)
//	h.AttachCenter(t, centerURL)                                               // 4. 记下中心地址
//	startProc(t, sessBin, append(h.Args("session"), "-name", "session", ...)...) // 5. 起各服务
//	cl := h.DialAs(t, "e2e-boss", reasonerURL)                                 // 6. 以登记身份连接
//
// **必须在启动设置中心之前完成全部 Enroll**：中心启动时一次性读取引导清单
// （enrollment.json），之后不会再读；引导材料也只生成一次（Bootstrap 只执行一次）。
// Enroll 发生在 Bootstrap 之后会被助手直接判失败。
//
// 名字分三类，助手的处理各不相同：
//   - 真实服务（session / reasoner / …）：测试用 h.Args(name) 起进程，服务自己用同一个
//     密钥文件注册；h.DialAs 用**同一份密钥文件**签名，等于该服务的身份。
//   - 测试进程内的替身（假门户 / 假审批）：h.RegisterStub 用该名字签发连接、带注册令牌
//     与公钥注册进中心（它能被投递，地址是真实 httptest 地址）。
//   - 纯调用方身份（红队里的 alice / bob / 入侵者）：h.DialAs 发现名册里还没有这个名字时，
//     生成一把新密钥并以占位地址登记——只用于让 strict 的对端能验它的 hello，
//     不可投递；需要被投递请用 RegisterStub。
//
// 助手只做「登记身份 + 以身份连接」这两件事：不重试任何业务调用。身份握手因为名册广播
// 是异步的而可能晚到，所以 DialAs 会重试**握手**（换连接重来；握手错误在客户端是粘住的），
// 业务调用的 permission_denied 一律原样交给用例断言。

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/spv2"
)

// authCallerPlaceholderAddr 是「纯调用方身份」的占位地址：只用于让名字进名册（strict 下
// 每个连接身份都要在名册里有公钥），不提供可达的 /spv2。需要被投递结果的替身用 RegisterStub。
const authCallerPlaceholderAddr = "ws://127.0.0.1:1/spv2"

// authHarnessObserver 是助手自己的只读观察者名字：它只连设置中心读名册。
// 它不登记、不注册、不参与业务链路（设置中心没有持久名册，未登记名字的 hello 只拿到
// 待验证身份；读名册只要求非匿名，见 settings-center server/hello_auth.go）。
const authHarnessObserver = "e2e-harness-observer"

// authHarnessHandshakeWait 是 DialAs 等待对端名册出现该身份的上限（名册广播是异步的）。
const authHarnessHandshakeWait = 15 * time.Second

// authHarness 是一次严格模式起栈的全部引导材料、密钥与登记连接。
type authHarness struct {
	t       *testing.T
	dataDir string

	mu           sync.Mutex
	names        []string
	enrolled     map[string]bool
	bootstrapped bool
	centerBin    string

	centerURL string
	observer  *spv2.Client

	keys       map[string]string       // 名字 → 私钥种子文件（与服务共用同一份）
	seeds      map[string][]byte       // 名字 → 密钥种子（读文件后缓存）
	registered map[string]*spv2.Client // 已登记的名字 → 保持注册 / 心跳的连接

	hbDone chan struct{}
}

// newAuthHarness 在测试的临时目录下准备引导材料目录（data/bootstrap + data/keys）。
func newAuthHarness(t *testing.T) *authHarness {
	t.Helper()
	return &authHarness{
		t:          t,
		dataDir:    filepath.Join(t.TempDir(), "data"),
		enrolled:   map[string]bool{},
		keys:       map[string]string{},
		seeds:      map[string][]byte{},
		registered: map[string]*spv2.Client{},
	}
}

// Enroll 登记一个名字（累积、去重、保持首次出现顺序）。
// 必须在 Bootstrap 之前完成全部登记：引导清单只生成一次，中心启动后不再重读。
func (h *authHarness) Enroll(names ...string) {
	h.t.Helper()
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.bootstrapped {
		h.t.Fatalf("Enroll(%v) 发生在 Bootstrap 之后：引导清单只生成一次，必须在启动设置中心之前完成全部登记", names)
	}
	for _, raw := range names {
		name := strings.TrimSpace(raw)
		if name == "" {
			h.t.Fatalf("Enroll 不接受空名字")
		}
		if h.enrolled[name] {
			continue
		}
		h.enrolled[name] = true
		h.names = append(h.names, name)
	}
}

// Bootstrap 用设置中心二进制执行一次 -bootstrap -services <全部已登记的名字>（幂等 CLI，
// 但助手只允许执行一次：之后再 Enroll 的名字不会有令牌文件）。
func (h *authHarness) Bootstrap(t *testing.T) {
	t.Helper()
	h.mu.Lock()
	if h.bootstrapped {
		h.mu.Unlock()
		t.Fatalf("Bootstrap 已执行过（引导材料只生成一次；新增名字必须在此之前 Enroll）")
	}
	names := append([]string(nil), h.names...)
	h.mu.Unlock()

	bin := h.CenterBinary(t)
	args := []string{"-bootstrap", "-data", h.dataDir}
	if len(names) > 0 {
		// 测试身份演的就是入口（门户 / 网页终端 / qq）：DialAs / RegisterStub 注册的名片声明
		// portal 标签，而设置中心的注册准入要求该名字在引导清单里登记为门户——所以把全部
		// 已登记名字都标成门户。非门户自签被拒的口径由各模块测试钉住，e2e 不重复构造。
		args = append(args, "-services", strings.Join(names, ","), "-portal", strings.Join(names, ","))
	}
	out, err := exec.Command(bin, args...).CombinedOutput()
	if err != nil {
		t.Fatalf("生成引导材料失败: %v\n%s", err, out)
	}
	for _, name := range names {
		if _, err := os.Stat(h.tokenFile(name)); err != nil {
			t.Fatalf("引导后缺少 %q 的注册令牌文件: %v\n%s", name, err, out)
		}
	}
	h.mu.Lock()
	h.bootstrapped = true
	h.mu.Unlock()
}

// CenterBinary 返回设置中心二进制（Bootstrap 已经构建过就直接复用，不重复构建）。
func (h *authHarness) CenterBinary(t *testing.T) string {
	t.Helper()
	h.mu.Lock()
	bin := h.centerBin
	h.mu.Unlock()
	if bin != "" {
		return bin
	}
	bin = buildService(t, "github.com/NouSart/sump/settings-center")
	h.mu.Lock()
	h.centerBin = bin
	h.mu.Unlock()
	return bin
}

// Args 返回某个服务的启动参数：注册令牌 + 独立密钥文件 + 严格模式。
// 调用方把自己的其余参数（-name / -addr / -center …）拼在后面即可。
func (h *authHarness) Args(name string) []string {
	h.t.Helper()
	h.requireEnrolled(name)
	h.requireBootstrapped("Args(" + name + ")")
	return []string{
		"-enroll", h.tokenFile(name),
		"-key", h.keyFile(name),
		"-auth-mode", "strict",
	}
}

// CenterArgs 返回设置中心的启动参数：严格注册鉴权 + 中心自己的密钥 + 引导材料目录
// （-data 决定它去读哪个 enrollment.json）。调用方拼上 -addr（与 -settings）。
func (h *authHarness) CenterArgs(t *testing.T) []string {
	t.Helper()
	h.requireBootstrapped("CenterArgs")
	return []string{
		"-auth-mode", "strict",
		"-key", h.centerKeyFile(),
		"-data", h.dataDir,
	}
}

// AttachCenter 记下设置中心地址并建立只读观察者连接（后续登记与读名册都走它）。
// 必须在设置中心就绪之后、登记任何替身 / 连接任何服务之前调用。
func (h *authHarness) AttachCenter(t *testing.T, centerURL string) {
	t.Helper()
	h.mu.Lock()
	h.centerURL = centerURL
	h.mu.Unlock()
	h.observer = h.dialSigned(t, authHarnessObserver, centerURL)
	t.Cleanup(func() { _ = h.observer.Close() })
	if _, err := h.rosterCall(t); err != nil {
		t.Fatalf("观察者以 %q 身份读取名册失败: %v", authHarnessObserver, err)
	}
}

// Cap 用已登记的 issuer 的私钥签发一枚带指定能力的能力令牌（10 分钟）。
//
// 第四步 D 收口后执行类服务（shell / batch / mcp / files 写 / approval）在协议入口要求
// 相应能力；以测试客户端身份**直调**这些方法的用例必须带一枚这样的令牌。issuer 必须
// 事先 Enroll（它的公钥会在名册里，接收方据此验签），并且它在名册上的名片必须声明
// portal 能力标签——「只有门户可以替自己的主体签发令牌」是第四步 D 收紧的口径，
// 纯调用方身份经 DialAs 登记时已带 portal（测试客户端演的就是门户 / 网页终端）。
//
// 不带令牌的拒绝路径请**不要**用它：显式把帧头 cap 留空。
func (h *authHarness) Cap(t *testing.T, issuer string, caps ...string) string {
	t.Helper()
	return h.capToken(t, issuer, protocol.RoleOwner, "owner:e2e", caps...)
}

// capToken 是 Cap 的通用形态（角色与主体标识由调用方给）。
func (h *authHarness) capToken(t *testing.T, issuer, role, sub string, caps ...string) string {
	t.Helper()
	h.requireEnrolled(issuer)
	claims := protocol.CapabilityClaims{
		V: 1, Iss: issuer, Sub: sub, Role: role,
		Caps: caps, Exp: time.Now().Add(10 * time.Minute).Unix(),
		Jti: "jti-cap-" + spv2.NewID(),
	}
	token, err := protocol.SignCapability(h.keySeed(t, issuer), claims)
	if err != nil {
		t.Fatalf("用 %q 的密钥签发能力令牌失败: %v", issuer, err)
	}
	return token
}

// OwnerCap 是「门户主人令牌」的测试等价物：与真实门户一致，owner 令牌带全部能力
// （shell / files.write / admin / approve / session.read / session.write）。
// 假门户（e2e-boss / e2e-portal …）发 message、网页终端直调工具时用它。
func (h *authHarness) OwnerCap(t *testing.T, issuer string) string {
	t.Helper()
	return h.Cap(t, issuer, protocol.CapShell, protocol.CapFilesWrite, protocol.CapAdmin,
		protocol.CapApprove, protocol.CapSessionRead, protocol.CapSessionWrite)
}

// GuestCap 签发一枚**群友（guest）令牌**：caps 为空——群聊里非主人群友那一侧的形状。
// 用户裁决（第四步 D 收口）：群友触发需要能力的操作必须被协议入口拒绝，且零副作用。
func (h *authHarness) GuestCap(t *testing.T, issuer string) string {
	t.Helper()
	return h.capToken(t, issuer, protocol.RoleGuest, "guest:e2e", nil...)
}

// AdminToken 用已登记的 issuer 的私钥签发一条**含 admin 能力的 owner 令牌**。
//
// 第四步 C 起，set_setting / reset_setting 与各服务的 configure 只接受持 admin 能力的
// 调用方（或设置中心自己的连接身份），所以这些调用要带上这条令牌。issuer 必须事先
// Enroll（它的公钥会在名册里，接收方据此验签）；端到端里通常用 "settings-center"。
func (h *authHarness) AdminToken(t *testing.T, issuer string) string {
	t.Helper()
	h.requireEnrolled(issuer)
	claims := protocol.CapabilityClaims{
		V: 1, Iss: issuer, Sub: "owner:e2e-harness", Role: protocol.RoleOwner,
		Caps: []string{protocol.CapAdmin},
		Exp:  time.Now().Add(10 * time.Minute).Unix(),
		Jti:  "jti-admin-" + spv2.NewID(),
	}
	token, err := protocol.SignCapability(h.keySeed(t, issuer), claims)
	if err != nil {
		t.Fatalf("用 %q 的密钥签发管理令牌失败: %v", issuer, err)
	}
	return token
}

// AdminJump 以 from 身份发起一次带管理令牌的原生调用（改设置类 method 用）。
// 令牌由设置中心签发（端到端里中心自己的私钥在 data/keys/settings-center.key）；
// from 必须等于 c 的连接身份。
func (h *authHarness) AdminJump(t *testing.T, c *spv2.Client, from, to, action string, input any, ctx context.Context) callResult {
	t.Helper()
	call, err := spv2.NewCall(spv2.NewID(), spv2.ServiceRef(from), spv2.ServiceRef(to), action, input)
	if err != nil {
		t.Fatalf("构造 %s→%s.%s 调用失败: %v", from, to, action, err)
	}
	call.Cap = h.AdminToken(t, settingsCenterIssuer)
	resp, err := c.Call(ctx, call)
	if err != nil {
		return callResult{Error: err.Error()}
	}
	return callResult{OK: true, Data: resp.Body}
}

// settingsCenterIssuer 是设置中心的服务名（管理令牌的默认签发者）。
const settingsCenterIssuer = "settings-center"

// RegisterStub 把测试进程内的替身服务（newStubServer + serveStub）以 strict 口径登记进
// 设置中心：签名 hello、提交该名字的注册令牌与验签公钥。登记连接保持到测试结束（替身
// 因此在名册里保持在线），并周期性心跳。
// addr 是替身的真实 /spv2 地址（能被别的服务投递）。
func (h *authHarness) RegisterStub(t *testing.T, srv *spv2.Server, addr string) {
	t.Helper()
	h.RegisterStubAs(t, srv, addr, "")
}

// RegisterStubAs 与 RegisterStub 相同，但额外在注册载荷里声明名片的展示名（title）。
//
// 为什么需要它：「入口显示给人看叫什么」现在只有一个来源——名册名片声明的 title
// （见 src/experience/share.go 的 entryLabel、src/session/entry_titles.go），而
// spv2.Card 没有 title 字段，title 只能由注册载荷给（真实服务骨架就是这样做的，见
// src/service/spv2_center.go 的 connectAndRegister）。要演一个「带展示名的入口」，
// 替身就必须能往注册载荷里塞 title；空 title = 与 RegisterStub 完全一样（不声明展示名）。
func (h *authHarness) RegisterStubAs(t *testing.T, srv *spv2.Server, addr, title string) {
	t.Helper()
	card := srv.Card()
	name := card.Name
	h.requireEnrolled(name)
	if h.isRegistered(name) {
		t.Fatalf("替身 %q 已经登记过（一个名字只登记一次）", name)
	}
	// 测试替身同时扮演入口（假门户 / 假审批）：名片声明 portal，它自签的能力令牌
	// 才构成能力（第四步 D 收紧，见 service.RequireCap）。
	h.register(t, protocol.RegisterPayload{
		Name:         name,
		Addr:         addr,
		Title:        strings.TrimSpace(title),
		Description:  card.Description,
		Methods:      card.Methods,
		EnrollToken:  h.token(t, name),
		Pubkey:       h.pubkey(t, name),
		Capabilities: []string{protocol.CapPortal},
	})
}

// DialAs 以 name 的身份连接某个 /spv2 地址，返回可用于收发帧的客户端。
//
// name 必须事先 Enroll 过。客户端使用与该服务一致的密钥文件（data/keys/<name>.key）：
// 服务由 h.Args 启动时也会读写同一份文件，因此签名出来就是该服务身份；服务还没启动
// （纯调用方身份）时助手生成密钥并登记到名册。
//
// 握手是主动做的（对端的名册广播可能还没到）：只重试握手，不重试任何业务调用。
func (h *authHarness) DialAs(t *testing.T, name, url string) *spv2.Client {
	t.Helper()
	h.requireEnrolled(name)
	if h.centerURL == "" {
		t.Fatalf("DialAs(%q) 之前要先 AttachCenter：登记身份要连设置中心", name)
	}
	roster, err := h.rosterCall(t)
	if err != nil {
		t.Fatalf("DialAs(%q) 读取名册失败: %v", name, err)
	}
	// 名册里没有该名字：服务没启动（或尚未注册），助手生成密钥并登记为纯调用方身份。
	// 名片声明 portal：测试客户端扮演的是**入口**（门户 / 网页终端），它自签的能力令牌
	// 才构成能力（第四步 D 收紧：普通服务自签的令牌不算能力，见 service.RequireCap）。
	if !rosterHasCard(roster, name) {
		if _, err := h.register(t, protocol.RegisterPayload{
			Name:         name,
			Addr:         authCallerPlaceholderAddr,
			Description:  "测试纯调用方身份（占位地址，不可投递）",
			EnrollToken:  h.token(t, name),
			Pubkey:       h.pubkey(t, name),
			Capabilities: []string{protocol.CapPortal},
		}); err != nil {
			t.Fatalf("以 %q 身份登记纯调用方失败: %v", name, err)
		}
	}
	target := ""
	for _, card := range roster.Services {
		if card.Name != name && card.Addr == url {
			target = card.Name
			break
		}
	}
	if target == "" && url == h.centerURL {
		target = "settings-center"
	}
	deadline := time.Now().Add(authHarnessHandshakeWait)
	for {
		c := h.dialSigned(t, name, url)
		if target == "" {
			// 名册里找不到这个地址对应的服务（例如只在本进程监听、未登记的地址）：懒握手。
			t.Cleanup(func() { _ = c.Close() })
			return c
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_, err := c.Hello(ctx, spv2.ServiceRef(name), spv2.ServiceRef(target))
		cancel()
		if err == nil {
			t.Cleanup(func() { _ = c.Close() })
			return c
		}
		_ = c.Close()
		if time.Now().After(deadline) {
			t.Fatalf("以 %q 身份连接 %s（目标 %q）握手失败: %v", name, url, target, err)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// WaitRosterHas 轮询名册直到出现指定名字（strict 观察者口径）。
func (h *authHarness) WaitRosterHas(t *testing.T, name string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		roster, err := h.rosterCall(t)
		if err == nil && rosterHasCard(roster, name) {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("等待名册出现 %q 超时", name)
}

// RosterNames 拉一次名册并摊平成名字集合（缺席断言只能用「不包含」）。
func (h *authHarness) RosterNames(t *testing.T) map[string]bool {
	t.Helper()
	roster, err := h.rosterCall(t)
	if err != nil {
		t.Fatalf("读取名册失败: %v", err)
	}
	names := make(map[string]bool, len(roster.Services))
	for _, card := range roster.Services {
		names[card.Name] = true
	}
	return names
}

// ---------- 内部：路径与密钥 ----------

func (h *authHarness) tokenFile(name string) string {
	return filepath.Join(h.dataDir, "bootstrap", name+".token")
}

func (h *authHarness) keyFile(name string) string {
	h.mu.Lock()
	defer h.mu.Unlock()
	if path, ok := h.keys[name]; ok {
		return path
	}
	path := filepath.Join(h.dataDir, "keys", name+".key")
	h.keys[name] = path
	return path
}

func (h *authHarness) centerKeyFile() string {
	return filepath.Join(h.dataDir, "keys", "settings-center.key")
}

func (h *authHarness) requireEnrolled(name string) {
	h.t.Helper()
	h.mu.Lock()
	ok := h.enrolled[name]
	h.mu.Unlock()
	if !ok {
		h.t.Fatalf("身份 %q 没有登记：先用 h.Enroll 登记（且必须在 h.Bootstrap 之前）", name)
	}
}

func (h *authHarness) requireBootstrapped(what string) {
	h.t.Helper()
	h.mu.Lock()
	ok := h.bootstrapped
	h.mu.Unlock()
	if !ok {
		h.t.Fatalf("%s 之前要先 h.Bootstrap：strict 启动要读注册令牌", what)
	}
}

func (h *authHarness) isRegistered(name string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.registered[name] != nil
}

// keySeed 读取或生成名字的 Ed25519 种子（32 字节）。文件布局与骨架一致：
// 无填充 base64url 的 32 字节种子；服务启动时也会读写同一份文件，所以身份一致。
func (h *authHarness) keySeed(t *testing.T, name string) []byte {
	t.Helper()
	h.mu.Lock()
	if seed, ok := h.seeds[name]; ok {
		out := append([]byte(nil), seed...)
		h.mu.Unlock()
		return out
	}
	h.mu.Unlock()

	path := h.keyFile(name)
	if raw, err := os.ReadFile(path); err == nil {
		seed, derr := base64.RawURLEncoding.DecodeString(strings.TrimSpace(string(raw)))
		if derr != nil || len(seed) != ed25519.SeedSize {
			t.Fatalf("签名密钥文件 %s 不是 32 字节种子的无填充 base64url: %v", path, derr)
		}
		h.mu.Lock()
		h.seeds[name] = seed
		h.mu.Unlock()
		return append([]byte(nil), seed...)
	} else if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("读取签名密钥文件 %s 失败: %v", path, err)
	}

	seed := make([]byte, ed25519.SeedSize)
	if _, err := rand.Read(seed); err != nil {
		t.Fatalf("生成 %q 的签名密钥失败: %v", name, err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatalf("创建签名密钥目录失败: %v", err)
	}
	if err := os.WriteFile(path, []byte(base64.RawURLEncoding.EncodeToString(seed)), 0o600); err != nil {
		t.Fatalf("写签名密钥文件 %s 失败: %v", path, err)
	}
	h.mu.Lock()
	h.seeds[name] = seed
	h.mu.Unlock()
	return append([]byte(nil), seed...)
}

// pubkey 返回名字对应的 Ed25519 公钥（32 字节、无填充 base64url）。
func (h *authHarness) pubkey(t *testing.T, name string) string {
	t.Helper()
	seed := h.keySeed(t, name)
	return base64.RawURLEncoding.EncodeToString(ed25519.NewKeyFromSeed(seed).Public().(ed25519.PublicKey))
}

// token 读取该名字的注册令牌明文（引导生成）。
func (h *authHarness) token(t *testing.T, name string) string {
	t.Helper()
	raw, err := os.ReadFile(h.tokenFile(name))
	if err != nil {
		t.Fatalf("读取 %q 的注册令牌文件失败: %v", name, err)
	}
	token := strings.TrimSpace(string(raw))
	if token == "" {
		t.Fatalf("%q 的注册令牌文件 %s 为空", name, h.tokenFile(name))
	}
	return token
}

// signer 返回用 name 的私钥签 hello.auth 的 signer；nonce 每次握手现生成（16 字节）。
// 它同时也守住「连接身份 = from.id」：actor 与 name 不一致时握手失败，绝不降级成无认证 hello。
func (h *authHarness) signer(t *testing.T, name string) spv2.HelloAuthSigner {
	t.Helper()
	seed := h.keySeed(t, name)
	return func(req spv2.HelloRequest) (*spv2.HelloAuth, error) {
		if req.Actor.ID != name {
			return nil, fmt.Errorf("身份 %q 的连接声明的 actor 是 %q：strict 下 from.id 必须等于连接身份", name, req.Actor.ID)
		}
		nonceRaw := make([]byte, 16)
		if _, err := rand.Read(nonceRaw); err != nil {
			return nil, fmt.Errorf("生成 hello nonce 失败: %w", err)
		}
		nonce := base64.RawURLEncoding.EncodeToString(nonceRaw)
		ts := strconv.FormatInt(time.Now().Unix(), 10)
		sig := spv2.SignHello(seed, name, nonce, ts)
		if sig == "" {
			return nil, fmt.Errorf("hello 签名失败：%q 的签名密钥种子不是 %d 字节", name, ed25519.SeedSize)
		}
		return &spv2.HelloAuth{Name: name, TS: ts, Nonce: nonce, Sig: sig}, nil
	}
}

// dialSigned 用 name 的私钥建立一条签名连接（不握手；握手在首次收发时发生）。
func (h *authHarness) dialSigned(t *testing.T, name, url string) *spv2.Client {
	t.Helper()
	c, err := spv2.Dial(context.Background(), url, spv2.WithHelloAuthSigner(h.signer(t, name)))
	if err != nil {
		t.Fatalf("以 %q 身份连接 %s 失败: %v", name, url, err)
	}
	return c
}

// ---------- 内部：登记与名册 ----------

// register 以 payload.Name 的身份签发连接并注册进设置中心（带注册令牌与公钥）。
// 返回保持打开的登记连接（中心据此维护在线状态）。
func (h *authHarness) register(t *testing.T, payload protocol.RegisterPayload) (*spv2.Client, error) {
	t.Helper()
	h.requireEnrolled(payload.Name)
	if h.centerURL == "" {
		t.Fatalf("登记 %q 之前要先 AttachCenter", payload.Name)
	}
	c := h.dialSigned(t, payload.Name, h.centerURL)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	call, err := spv2.NewCall(spv2.NewID(), spv2.ServiceRef(payload.Name), spv2.ServiceRef("settings-center"), "register", payload)
	if err != nil {
		_ = c.Close()
		return nil, err
	}
	var roster protocol.RosterPayload
	if err := c.CallDecode(ctx, call, &roster); err != nil {
		_ = c.Close()
		return nil, err
	}
	h.mu.Lock()
	h.registered[payload.Name] = c
	h.mu.Unlock()
	t.Cleanup(func() { _ = c.Close() })
	h.startHeartbeats()
	return c, nil
}

// startHeartbeats 为已登记的替身 / 纯调用方周期发心跳：它们没有服务骨架，不心跳的话
// 会在约 30 秒后被中心判离线（名册里的公钥消失，后续握手会被拒）。
func (h *authHarness) startHeartbeats() {
	h.mu.Lock()
	if h.hbDone != nil {
		h.mu.Unlock()
		return
	}
	done := make(chan struct{})
	h.hbDone = done
	h.mu.Unlock()
	t := h.t
	t.Cleanup(func() { close(done) })
	go func() {
		tk := time.NewTicker(5 * time.Second)
		defer tk.Stop()
		for {
			select {
			case <-done:
				return
			case <-tk.C:
				h.mu.Lock()
				conns := make(map[string]*spv2.Client, len(h.registered))
				for name, c := range h.registered {
					conns[name] = c
				}
				h.mu.Unlock()
				for name, c := range conns {
					event, err := spv2.NewEvent(spv2.NewID(), spv2.ServiceRef(name), spv2.ServiceRef("settings-center"), "heartbeat", map[string]any{"status": "ok"})
					if err != nil {
						continue
					}
					_ = c.Send(event)
				}
			}
		}
	}()
}

// rosterCall 用观察者身份拉一次名册。
func (h *authHarness) rosterCall(t *testing.T) (protocol.RosterPayload, error) {
	t.Helper()
	if h.observer == nil {
		return protocol.RosterPayload{}, fmt.Errorf("观察者连接还没建立（先 AttachCenter）")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	call, err := spv2.NewCall(spv2.NewID(), spv2.ServiceRef(authHarnessObserver), spv2.ServiceRef("settings-center"), "roster", nil)
	if err != nil {
		return protocol.RosterPayload{}, err
	}
	resp, err := h.observer.Call(ctx, call)
	if err != nil {
		return protocol.RosterPayload{}, err
	}
	var roster protocol.RosterPayload
	if err := protocol.DecodeRaw(resp.Body, &roster); err != nil {
		return protocol.RosterPayload{}, fmt.Errorf("名册回执无法解码: %w", err)
	}
	return roster, nil
}

// rosterHasCard 判断名册里有没有某个名字。
func rosterHasCard(roster protocol.RosterPayload, name string) bool {
	for _, card := range roster.Services {
		if card.Name == name {
			return true
		}
	}
	return false
}
