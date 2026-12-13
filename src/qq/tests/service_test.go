package tests

// qq 服务级测试：真 qq 服务 + stub NapCat / stub center / stub reasoner / stub images。
// 覆盖：主人文本 → message（boss/cid 正确）→ deliver → 发回 QQ；
//       图片消息 → images.save → message 携带图片 id；
//       非主人私聊被拒绝（回拒绝语、不触发任务）。

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/qq/server"
	"github.com/NouSart/sump/service"
	"github.com/NouSart/sump/spv2"
)

// ---------- 设置中心替身（SPv2：注册是 call、名册是 event）----------

// callerPlaceholderAddr 是「纯调用方身份」在名册里的占位地址：只为让名字连同公钥进名册
// （strict 下每条入站连接都要有名册公钥），它不提供可达的 /spv2。
const callerPlaceholderAddr = "ws://127.0.0.1:1/spv2"

type stubCenter struct {
	srv  *spv2.Server
	http *httptest.Server

	mu    sync.Mutex
	cards map[string]protocol.ServiceCard
	calls map[string]*spv2.Call
	ids   *identityKeys // 替身身份的签名密钥（strict 下名册要带公钥）
}

func startStubCenter(t *testing.T) *stubCenter {
	t.Helper()
	srv, err := spv2.NewServer(spv2.Card{
		Protocol: spv2.ProtocolVersion, Name: "settings-center", Actor: spv2.ServiceRef("settings-center"),
		Version: "stub/1", Methods: []spv2.Method{
			{Name: "register", Shape: spv2.ShapeCall},
			{Name: "list_settings", Shape: spv2.ShapeCall},
		},
		Limits: spv2.Limits{MaxBody: 1 << 20},
	})
	if err != nil {
		t.Fatal(err)
	}
	sc := &stubCenter{
		srv: srv, cards: map[string]protocol.ServiceCard{},
		calls: map[string]*spv2.Call{}, ids: newIdentityKeys(),
	}
	srv.Handle("register", sc.handleRegister)
	srv.Handle("list_settings", func(_ context.Context, call *spv2.Call) error {
		return call.Reply(protocol.SettingsResult{})
	})
	sc.http = httptest.NewServer(srv.Handler())
	t.Cleanup(sc.http.Close)
	sc.cards["settings-center"] = protocol.ServiceCard{
		Name: "settings-center", Addr: sc.URL(), Description: "设置中心替身",
		Pubkey: sc.pubkey("settings-center"),
	}
	return sc
}

func (sc *stubCenter) URL() string {
	return "ws" + strings.TrimPrefix(sc.http.URL, "http") + "/spv2"
}

func (sc *stubCenter) handleRegister(_ context.Context, call *spv2.Call) error {
	var reg protocol.RegisterPayload
	if err := call.Frame.DecodeBody(&reg); err != nil {
		return call.ReplyError(spv2.CodeInvalidArgument, err.Error(), false, nil)
	}
	sc.mu.Lock()
	sc.cards[reg.Name] = reg.Card()
	sc.calls[reg.Name] = call
	roster := sc.snapshotLocked()
	sc.mu.Unlock()
	if err := call.Reply(roster); err != nil {
		return err
	}
	sc.broadcast(roster)
	return nil
}

// hasService 判断某个替身是否已注册（startQQ 用它避免重复启动 session 替身）。
func (sc *stubCenter) hasService(name string) bool {
	sc.mu.Lock()
	defer sc.mu.Unlock()
	_, ok := sc.cards[name]
	return ok
}

func (sc *stubCenter) snapshotLocked() protocol.RosterPayload {
	names := make([]string, 0, len(sc.cards))
	for n := range sc.cards {
		names = append(names, n)
	}
	sort.Strings(names)
	services := make([]protocol.ServiceCard, 0, len(names))
	for _, n := range names {
		services = append(services, sc.cards[n])
	}
	return protocol.RosterPayload{Services: services, Revision: 1}
}

func (sc *stubCenter) broadcast(roster protocol.RosterPayload) {
	sc.mu.Lock()
	targets := make([]*spv2.Call, 0, len(sc.calls))
	for _, call := range sc.calls {
		targets = append(targets, call)
	}
	sc.mu.Unlock()
	for _, call := range targets {
		_ = call.SendEvent("roster", roster)
	}
}

// registerService 用一个原生 call 把替身登记进名册（地址就是替身自己的 /spv2）。
// strict 下名册条目要带该身份的公钥：被测服务据此验它入站连接的 hello 签名。
func registerService(t *testing.T, sc *stubCenter, name, addr string) {
	t.Helper()
	c, err := spv2.Dial(context.Background(), sc.URL())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	call, err := spv2.NewCall("w-reg-"+name, spv2.ServiceRef(name), spv2.ServiceRef("settings-center"), "register",
		protocol.RegisterPayload{Name: name, Addr: addr, Description: name + " 替身", Pubkey: sc.pubkey(name)})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var roster protocol.RosterPayload
	if err := c.CallDecode(ctx, call, &roster); err != nil {
		t.Fatalf("%s 注册失败: %v", name, err)
	}
}

// ---------- 严格鉴权的替身身份（第四步 B）----------

// identityKeys 给替身身份发签名密钥：strict 下名册要带每条连接的公钥、连接要签名，
// 且帧的 from.id 必须等于连接身份。同一个名字只生成一次密钥——同一个身份既可能先以
// 「纯调用方」占位、后来又由真替身注册真实地址，两处必须复用同一把，否则名册里的公钥
// 和连接签名对不上。
type identityKeys struct {
	mu    sync.Mutex
	seeds map[string][]byte
}

func newIdentityKeys() *identityKeys { return &identityKeys{seeds: map[string][]byte{}} }

// seed 返回名字的 Ed25519 种子（32 字节；没有就现生成），返回副本。
func (k *identityKeys) seed(name string) []byte {
	k.mu.Lock()
	defer k.mu.Unlock()
	if s, ok := k.seeds[name]; ok {
		return append([]byte(nil), s...)
	}
	s := make([]byte, ed25519.SeedSize)
	if _, err := rand.Read(s); err != nil {
		panic("生成替身签名密钥失败: " + err.Error())
	}
	k.seeds[name] = s
	return append([]byte(nil), s...)
}

// pubkey 返回名字的无填充 base64url 公钥（名册条目里登记的就是它）。
func (k *identityKeys) pubkey(name string) string {
	pub := ed25519.NewKeyFromSeed(k.seed(name)).Public().(ed25519.PublicKey)
	return base64.RawURLEncoding.EncodeToString(pub)
}

// signHelloAs 返回用 name 的密钥签 hello.auth 的 signer：actor 与 name 不一致时握手失败
// （strict 下连接身份就是 from.id，绝不降级成「不带认证的 hello」）。
func signHelloAs(name string, seed []byte) spv2.HelloAuthSigner {
	return func(req spv2.HelloRequest) (*spv2.HelloAuth, error) {
		if req.Actor.ID != name {
			return nil, fmt.Errorf("身份 %q 的连接声明了 actor %q：strict 下 from.id 必须等于连接身份", name, req.Actor.ID)
		}
		nonceRaw := make([]byte, 16)
		if _, err := rand.Read(nonceRaw); err != nil {
			return nil, fmt.Errorf("生成 hello nonce 失败: %w", err)
		}
		ts := strconv.FormatInt(time.Now().Unix(), 10)
		nonce := base64.RawURLEncoding.EncodeToString(nonceRaw)
		return &spv2.HelloAuth{Name: name, TS: ts, Nonce: nonce, Sig: spv2.SignHello(seed, name, nonce, ts)}, nil
	}
}

// pubkey 返回替身名字的公钥（登记名册条目时带上）。
func (sc *stubCenter) pubkey(name string) string { return sc.ids.pubkey(name) }

// dialAs 以已登记身份 name 连接 service 的 /spv2，返回可用于收发帧的客户端（测试结束自动关闭）。
//
// 名册是异步广播的：刚补登记的身份可能还没到对端，所以这里只重试**握手**（握手错误在客户端
// 是粘住的，每次换一条新连接），不重试任何业务调用——业务错误一律原样交给用例断言。
func (sc *stubCenter) dialAs(t *testing.T, name, service, addr string) *spv2.Client {
	t.Helper()
	sc.ensureCaller(t, name)
	seed := sc.ids.seed(name)
	deadline := time.Now().Add(5 * time.Second)
	for {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		c, err := spv2.Dial(ctx, addr, spv2.WithHelloAuthSigner(signHelloAs(name, seed)))
		if err != nil {
			cancel()
			t.Fatalf("以 %q 身份连接 %s 失败: %v", name, addr, err)
		}
		_, herr := c.Hello(ctx, spv2.ServiceRef(name), spv2.ServiceRef(service))
		cancel()
		if herr == nil {
			t.Cleanup(func() { _ = c.Close() })
			return c
		}
		_ = c.Close()
		if time.Now().After(deadline) {
			t.Fatalf("以 %q 身份连接 %s（服务 %q）握手失败: %v", name, addr, service, herr)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// ensureCaller 给 name 在名册里补一条「纯调用方身份」（占位地址 + 公钥）；已有条目不动
// （真替身注册的真实地址优先，稍后注册也会覆盖占位地址）。
func (sc *stubCenter) ensureCaller(t *testing.T, name string) {
	t.Helper()
	sc.mu.Lock()
	_, ok := sc.cards[name]
	sc.mu.Unlock()
	if ok {
		return
	}
	registerService(t, sc, name, callerPlaceholderAddr)
}

// ---------- stub NapCat（模拟正向 WS 服务端；OneBot 自己的协议，不是 SUMP）----------

var wsUpgrader = websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}

type stubNapCat struct {
	ln            net.Listener
	srv           *http.Server
	writeMu       sync.Mutex
	mu            sync.Mutex
	conn          *websocket.Conn
	sent          []map[string]any                         // 收到的 action 调用
	failSend      bool                                     // 测试用：send_msg 一律回失败
	failGroupInfo bool                                     // 测试用：get_group_info 一律失败（模拟网关不支持）
	replyShape    func(action string, resp map[string]any) // 测试用：改响应形状（如去掉 status）
}

// setReplyShape 换响应形状（并发安全：读侧在 handleWS 的锁里）。
func (n *stubNapCat) setReplyShape(fn func(action string, resp map[string]any)) {
	n.mu.Lock()
	n.replyShape = fn
	n.mu.Unlock()
}

func startStubNapCat(t *testing.T) *stubNapCat {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	n := &stubNapCat{ln: ln}
	mux := http.NewServeMux()
	mux.HandleFunc("/ws", n.handleWS)
	n.srv = &http.Server{Handler: mux}
	go func() { _ = n.srv.Serve(ln) }()
	t.Cleanup(func() { _ = n.srv.Close() })
	return n
}

func (n *stubNapCat) URL() string { return "ws://" + n.ln.Addr().String() + "/ws" }

func (n *stubNapCat) handleWS(w http.ResponseWriter, r *http.Request) {
	ws, err := wsUpgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	n.mu.Lock()
	n.conn = ws
	n.mu.Unlock()
	defer ws.Close()
	for {
		_, data, err := ws.ReadMessage()
		if err != nil {
			return
		}
		var m map[string]any
		if json.Unmarshal(data, &m) != nil {
			continue
		}
		n.mu.Lock()
		n.sent = append(n.sent, m)
		n.mu.Unlock()
		// 回动作响应（echo 配对）。
		resp := map[string]any{"status": "ok", "retcode": 0}
		n.mu.Lock()
		failSend := n.failSend
		failGroup := n.failGroupInfo
		shape := n.replyShape
		n.mu.Unlock()
		action, _ := m["action"].(string)
		if failSend && action == "send_msg" {
			resp = map[string]any{"status": "failed", "retcode": 100, "message": "stub send failure"}
		}
		if action == "get_group_info" {
			if failGroup {
				resp = map[string]any{"status": "failed", "retcode": 1400, "message": "stub get_group_info failure"}
			} else {
				// 群名与成员数（= 消息的扩散面），qq 会把它们标进来源标注。
				resp["data"] = map[string]any{
					"group_id": 67890, "group_name": "测试群", "member_count": 7, "max_member_count": 200,
				}
			}
		}
		if shape != nil {
			shape(action, resp)
		}
		if echo, _ := m["echo"].(string); echo != "" {
			resp["echo"] = echo
		}
		respData, _ := json.Marshal(resp)
		n.writeMu.Lock()
		_ = ws.WriteMessage(websocket.TextMessage, respData)
		n.writeMu.Unlock()
	}
}

func (n *stubNapCat) waitConn(t *testing.T, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		n.mu.Lock()
		ok := n.conn != nil
		n.mu.Unlock()
		if ok {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("qq 未连接到 stubNapCat")
}

func (n *stubNapCat) sendEvent(t *testing.T, ev map[string]any) {
	t.Helper()
	n.mu.Lock()
	conn := n.conn
	n.mu.Unlock()
	if conn == nil {
		t.Fatal("qq 尚未连接")
	}
	data, _ := json.Marshal(ev)
	n.writeMu.Lock()
	defer n.writeMu.Unlock()
	if err := conn.WriteMessage(websocket.TextMessage, data); err != nil {
		t.Fatal(err)
	}
}

// waitAction 等待某个 action 出现（返回最新一条匹配）。
func (n *stubNapCat) waitAction(t *testing.T, action string, timeout time.Duration) map[string]any {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		n.mu.Lock()
		for i := len(n.sent) - 1; i >= 0; i-- {
			if a, _ := n.sent[i]["action"].(string); a == action {
				m := n.sent[i]
				n.mu.Unlock()
				return m
			}
		}
		n.mu.Unlock()
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("等待 action %s 超时", action)
	return nil
}

func privateTextEvent(uid int64, text string) map[string]any {
	return map[string]any{
		"post_type": "message", "message_type": "private", "sub_type": "friend",
		"user_id": uid, "self_id": 2578428650, "message_id": 100, "time": time.Now().Unix(),
		"raw_message": text, "font": 0,
		"message": []any{map[string]any{"type": "text", "data": map[string]any{"text": text}}},
	}
}

func privateImageEvent(uid int64, text, url string) map[string]any {
	segs := []any{}
	if text != "" {
		segs = append(segs, map[string]any{"type": "text", "data": map[string]any{"text": text}})
	}
	segs = append(segs, map[string]any{"type": "image", "data": map[string]any{"url": url, "file": "x.png"}})
	return map[string]any{
		"post_type": "message", "message_type": "private", "sub_type": "friend",
		"user_id": uid, "self_id": 2578428650, "message_id": 101, "time": time.Now().Unix(),
		"raw_message": text, "font": 0, "message": segs,
	}
}

func privateFileEvent(uid int64, text, url, name string) map[string]any {
	segs := []any{}
	if text != "" {
		segs = append(segs, map[string]any{"type": "text", "data": map[string]any{"text": text}})
	}
	segs = append(segs, map[string]any{"type": "file", "data": map[string]any{"url": url, "file": name}})
	return map[string]any{
		"post_type": "message", "message_type": "private", "sub_type": "friend",
		"user_id": uid, "self_id": 2578428650, "message_id": 102, "time": time.Now().Unix(),
		"raw_message": text, "font": 0, "message": segs,
	}
}

// ---------- stub reasoner ----------

type reasonerRequest struct {
	From    string
	Boss    string // 原生帧没有单独的 boss：来源即结果归属（入口服务把 from 设成自己）
	Cap     string // 帧头能力令牌（第四步 D：qq 按发言者签发并随帧携带）
	Payload map[string]any
}

type stubReasoner struct {
	srv    *spv2.Server
	http   *httptest.Server
	center *stubCenter // strict 下用它取自己的签名密钥（以登记身份连接被测服务）
	mu     sync.Mutex
	reqs   []reasonerRequest
}

func startStubReasoner(t *testing.T, center *stubCenter) *stubReasoner {
	t.Helper()
	a := &stubReasoner{center: center}
	srv, err := spv2.NewServer(spv2.Card{
		Protocol: spv2.ProtocolVersion, Name: "reasoner", Actor: spv2.ServiceRef("reasoner"),
		Version: "stub/1", Methods: []spv2.Method{{Name: "message", Shape: spv2.ShapeCall}},
		Limits: spv2.Limits{MaxBody: 1 << 20},
	})
	if err != nil {
		t.Fatal(err)
	}
	a.srv = srv
	srv.Handle("message", func(_ context.Context, call *spv2.Call) error {
		var payload map[string]any
		_ = call.Frame.DecodeBody(&payload)
		from := call.Frame.From.ID
		a.mu.Lock()
		a.reqs = append(a.reqs, reasonerRequest{From: from, Boss: from, Cap: call.Frame.Cap, Payload: payload})
		a.mu.Unlock()
		return call.Reply(map[string]any{"ok": true})
	})
	a.http = httptest.NewServer(srv.Handler())
	t.Cleanup(a.http.Close)
	registerService(t, center, "reasoner", a.URL())
	return a
}

func (a *stubReasoner) URL() string {
	return "ws" + strings.TrimPrefix(a.http.URL, "http") + "/spv2"
}

func (a *stubReasoner) waitRequest(t *testing.T, timeout time.Duration) reasonerRequest {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		a.mu.Lock()
		if len(a.reqs) > 0 {
			r := a.reqs[0]
			a.mu.Unlock()
			return r
		}
		a.mu.Unlock()
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("等待 message 超时")
	return reasonerRequest{}
}

func (a *stubReasoner) count() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.reqs)
}

// snapshot 返回已收到的全部 message（按到达顺序，浅拷贝）。
func (a *stubReasoner) snapshot() []reasonerRequest {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := make([]reasonerRequest, len(a.reqs))
	copy(out, a.reqs)
	return out
}

// waitCount 等到至少收到 n 条 message 后返回全部快照（多用于「同一发言者复用同一枚令牌」）。
func (a *stubReasoner) waitCount(t *testing.T, n int, timeout time.Duration) []reasonerRequest {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if a.count() >= n {
			return a.snapshot()
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("等待第 %d 条 message 超时（已收到 %d 条）", n, a.count())
	return nil
}

// sendDeliver 模拟链终点向 qq 交付结果（原生 deliver；原生帧里来源即结果归属）。
// strict 下这条连接必须以 reasoner 的登记身份签名，from.id 才是它。
func (a *stubReasoner) sendDeliver(t *testing.T, qqURL, text, cid string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	c := a.center.dialAs(t, "reasoner", "qq", qqURL)
	call, err := spv2.NewCall("trace-deliver", spv2.AgentRef("reasoner").WithAuthority(spv2.AuthorityRuntime), spv2.ServiceRef("qq"), "deliver",
		protocol.DeliverPayload{Text: text, ConversationID: cid})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Call(ctx, call); err != nil {
		t.Fatalf("deliver 被拒: %v", err)
	}
}

// ---------- stub images ----------

type stubImages struct {
	srv   *spv2.Server
	http  *httptest.Server
	mu    sync.Mutex
	saves []string
	caps  []string // 每次 save 的帧头 cap（第四步 D）
}

func startStubImages(t *testing.T, center *stubCenter) *stubImages {
	t.Helper()
	im := &stubImages{}
	srv, err := spv2.NewServer(spv2.Card{
		Protocol: spv2.ProtocolVersion, Name: "images", Actor: spv2.ServiceRef("images"),
		Version: "stub/1", Methods: []spv2.Method{{Name: "save", Shape: spv2.ShapeCall}},
		Limits: spv2.Limits{MaxBody: 1 << 20},
	})
	if err != nil {
		t.Fatal(err)
	}
	im.srv = srv
	srv.Handle("save", func(_ context.Context, call *spv2.Call) error {
		var p protocol.ImageSavePayload
		if err := call.Frame.DecodeBody(&p); err != nil {
			return call.ReplyError(spv2.CodeInvalidArgument, err.Error(), false, nil)
		}
		im.mu.Lock()
		im.saves = append(im.saves, p.URL)
		im.caps = append(im.caps, call.Frame.Cap)
		im.mu.Unlock()
		return call.Reply(protocol.ImageSaveResult{ID: "img-1", Mime: "image/png", Size: 3})
	})
	im.http = httptest.NewServer(srv.Handler())
	t.Cleanup(im.http.Close)
	registerService(t, center, "images", im.URL())
	return im
}

func (im *stubImages) URL() string {
	return "ws" + strings.TrimPrefix(im.http.URL, "http") + "/spv2"
}

func (im *stubImages) waitSave(t *testing.T, timeout time.Duration) string {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		im.mu.Lock()
		if len(im.saves) > 0 {
			u := im.saves[0]
			im.mu.Unlock()
			return u
		}
		im.mu.Unlock()
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("等待 images.save 超时")
	return ""
}

// capAt 返回第 i 次 save 的帧头 cap（越界时 Fatal）。
func (im *stubImages) capAt(t *testing.T, i int) string {
	t.Helper()
	im.mu.Lock()
	defer im.mu.Unlock()
	if i >= len(im.caps) {
		t.Fatalf("第 %d 次 images.save 不存在（共 %d 次）", i, len(im.caps))
	}
	return im.caps[i]
}

// ---------- stub files ----------

type fileSave struct {
	URL      string
	Filename string
}

type stubFiles struct {
	srv   *spv2.Server
	http  *httptest.Server
	mu    sync.Mutex
	saves []fileSave
	caps  []string // 每次 save 的帧头 cap（第四步 D）
}

func startStubFiles(t *testing.T, center *stubCenter) *stubFiles {
	return startStubFilesNamed(t, center, "files")
}

// startStubFilesNamed 同上，但可指定注册名（测 files 设置项热改用）。
func startStubFilesNamed(t *testing.T, center *stubCenter, name string) *stubFiles {
	t.Helper()
	sf := &stubFiles{}
	srv, err := spv2.NewServer(spv2.Card{
		Protocol: spv2.ProtocolVersion, Name: name, Actor: spv2.ServiceRef(name),
		Version: "stub/1", Methods: []spv2.Method{{Name: "save", Shape: spv2.ShapeCall}},
		Limits: spv2.Limits{MaxBody: 1 << 20},
	})
	if err != nil {
		t.Fatal(err)
	}
	sf.srv = srv
	srv.Handle("save", func(_ context.Context, call *spv2.Call) error {
		var p protocol.FileSavePayload
		if err := call.Frame.DecodeBody(&p); err != nil {
			return call.ReplyError(spv2.CodeInvalidArgument, err.Error(), false, nil)
		}
		sf.mu.Lock()
		sf.saves = append(sf.saves, fileSave{URL: p.URL, Filename: p.Filename})
		sf.caps = append(sf.caps, call.Frame.Cap)
		sf.mu.Unlock()
		return call.Reply(protocol.FileSaveResult{ID: "file-1", Filename: p.Filename, Mime: "text/markdown", Size: 3})
	})
	sf.http = httptest.NewServer(srv.Handler())
	t.Cleanup(sf.http.Close)
	registerService(t, center, name, sf.URL())
	return sf
}

func (sf *stubFiles) URL() string {
	return "ws" + strings.TrimPrefix(sf.http.URL, "http") + "/spv2"
}

// savesLen 返回已收到的 save 条数（并发安全）。
func (sf *stubFiles) savesLen() int {
	sf.mu.Lock()
	defer sf.mu.Unlock()
	return len(sf.saves)
}

func (sf *stubFiles) waitSave(t *testing.T, timeout time.Duration) fileSave {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		sf.mu.Lock()
		if len(sf.saves) > 0 {
			s := sf.saves[0]
			sf.mu.Unlock()
			return s
		}
		sf.mu.Unlock()
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("等待 files.save 超时")
	return fileSave{}
}

// capAt 返回第 i 次 save 的帧头 cap（越界时 Fatal）。
func (sf *stubFiles) capAt(t *testing.T, i int) string {
	t.Helper()
	sf.mu.Lock()
	defer sf.mu.Unlock()
	if i >= len(sf.caps) {
		t.Fatalf("第 %d 次 files.save 不存在（共 %d 次）", i, len(sf.caps))
	}
	return sf.caps[i]
}

// ---------- 启动 qq 服务 ----------

func startQQ(t *testing.T, sc *stubCenter, nc *stubNapCat, owner string) *server.Server {
	t.Helper()
	return startQQWithLog(t, sc, nc, owner, os.Stdout)
}

// startQQWithLog 同 startQQ，但把日志写到指定 writer（断言"失败有信号"时用）。
func startQQWithLog(t *testing.T, sc *stubCenter, nc *stubNapCat, owner string, out io.Writer) *server.Server {
	t.Helper()
	// deliver 归属校验要读 session 的 work 行；测试没自建 session 时补一个最小替身。
	if !sc.hasService("session") {
		startStubSession(t, sc)
	}
	logger := log.New(out, "[qq-test] ", log.LstdFlags)
	srv := server.New(server.Config{
		Name:              "qq",
		Listen:            "127.0.0.1:0",
		Center:            sc.URL(),
		HeartbeatInterval: 200 * time.Millisecond,
		NapCatURL:         nc.URL(),
		Owner:             owner,
		Reasoner:          "reasoner",
		Images:            "images",
		// 秘密项落盘：指到临时目录，别写进仓库工作目录
		SecretFile: filepath.Join(t.TempDir(), "qq-secret.json"),
		// 第四步 B：被测服务显式跑在严格模式（骨架默认也是它），签名密钥同样落在临时目录。
		AuthMode: service.AuthModeStrict,
		KeyFile:  filepath.Join(t.TempDir(), "qq.key"),
	}, logger)
	// t.Context()：随测试结束取消——napcat 连接循环需要活的 ctx，不能用 defer cancel()。
	if err := srv.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(srv.Shutdown)
	// deliver 归属校验要解析 session；等名册广播到 qq 再让用例继续（避免瞬时未知目标服务）。
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if _, _, err := srv.Resolve("session"); err == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	return srv
}

// ---------- 用例 ----------

// TestPrivateTextFlow 主人文本消息的完整桥接：message → deliver → send_msg。
func TestPrivateTextFlow(t *testing.T) {
	sc := startStubCenter(t)
	nc := startStubNapCat(t)
	al := startStubReasoner(t, sc)
	_ = startStubImages(t, sc)
	qq := startQQ(t, sc, nc, "2271917353")

	nc.waitConn(t, 5*time.Second)
	nc.sendEvent(t, privateTextEvent(2271917353, "你好"))

	req := al.waitRequest(t, 5*time.Second)
	if req.Payload["text"] != "你好" {
		t.Fatalf("文本不符: %+v", req.Payload)
	}
	if req.Payload["conversation"] != "qq:private:2271917353" {
		t.Fatalf("会话标识不符: %+v", req.Payload)
	}
	if req.Boss != "qq" || req.From != "qq" {
		t.Fatalf("from/boss 不符: from=%s boss=%s", req.From, req.Boss)
	}

	al.sendDeliver(t, qq.WsURL(), "回复内容", "qq:private:2271917353")
	act := nc.waitAction(t, "send_msg", 5*time.Second)
	params, _ := act["params"].(map[string]any)
	if params["message"] != "回复内容" || params["message_type"] != "private" {
		t.Fatalf("send_msg 参数不符: %+v", params)
	}
	if int64(params["user_id"].(float64)) != 2271917353 {
		t.Fatalf("send_msg 目标不符: %+v", params)
	}
}

// TestPrivateImageFlow 图片消息：先存 images 服务，再随 message 传 id。
func TestPrivateImageFlow(t *testing.T) {
	sc := startStubCenter(t)
	nc := startStubNapCat(t)
	al := startStubReasoner(t, sc)
	im := startStubImages(t, sc)
	_ = startQQ(t, sc, nc, "2271917353")

	nc.waitConn(t, 5*time.Second)
	nc.sendEvent(t, privateImageEvent(2271917353, "看看这图", "http://stub/img.png"))

	if u := im.waitSave(t, 5*time.Second); u != "http://stub/img.png" {
		t.Fatalf("images.save URL 不符: %s", u)
	}
	req := al.waitRequest(t, 5*time.Second)
	if req.Payload["text"] != "看看这图" {
		t.Fatalf("文本不符: %+v", req.Payload)
	}
	imgsAny, _ := req.Payload["images"].([]any)
	if len(imgsAny) != 1 || imgsAny[0] != "img-1" {
		t.Fatalf("图片 id 未随行: %+v", req.Payload)
	}
}

// TestPrivateFileFlow 文件消息：先存 files 服务（URL+文件名），占位文本带 id，再随 message 传文件 id。
func TestPrivateFileFlow(t *testing.T) {
	sc := startStubCenter(t)
	nc := startStubNapCat(t)
	al := startStubReasoner(t, sc)
	sf := startStubFiles(t, sc)
	_ = startQQ(t, sc, nc, "2271917353")

	nc.waitConn(t, 5*time.Second)
	nc.sendEvent(t, privateFileEvent(2271917353, "看看这个", "http://stub/report.md", "report.md"))

	save := sf.waitSave(t, 5*time.Second)
	if save.URL != "http://stub/report.md" || save.Filename != "report.md" {
		t.Fatalf("files.save 不符: %+v", save)
	}
	req := al.waitRequest(t, 5*time.Second)
	text, _ := req.Payload["text"].(string)
	if !strings.Contains(text, "[文件: report.md, id=file-1]") {
		t.Fatalf("占位文本不符（须带文件名与 id）: %+v", req.Payload)
	}
	filesAny, _ := req.Payload["files"].([]any)
	if len(filesAny) != 1 || filesAny[0] != "file-1" {
		t.Fatalf("文件 id 未随行: %+v", req.Payload)
	}
}

// TestNonOwnerRejected 非主人私聊：回拒绝语，不触发任务。
func TestNonOwnerRejected(t *testing.T) {
	sc := startStubCenter(t)
	nc := startStubNapCat(t)
	al := startStubReasoner(t, sc)
	_ = startStubImages(t, sc)
	_ = startQQ(t, sc, nc, "2271917353")

	nc.waitConn(t, 5*time.Second)
	nc.sendEvent(t, privateTextEvent(999, "hi"))

	act := nc.waitAction(t, "send_msg", 5*time.Second)
	params, _ := act["params"].(map[string]any)
	if msg, _ := params["message"].(string); !strings.Contains(msg, "授权用户") {
		t.Fatalf("拒绝语不符: %+v", params)
	}
	time.Sleep(300 * time.Millisecond)
	if al.count() != 0 {
		t.Fatal("非主人消息不应触发任务")
	}
}
