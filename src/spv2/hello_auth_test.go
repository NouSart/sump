package spv2

// 连接认证钩子（第四步 B1）：hello.auth 的字节布局、签名/验签、时序与重放窗口、
// 服务端的连接身份（Call.Peer）与客户端 signer 的接线。
// 全部用本机 httptest + 注入时钟，不访问外网、不靠长 sleep。

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/vmihailenco/msgpack/v5"
)

// helloAuthKey 生成一对测试密钥，返回种子（32 字节）与公钥原值。
func helloAuthKey(t *testing.T) (seed, pub []byte) {
	t.Helper()
	pubKey, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("生成 Ed25519 密钥: %v", err)
	}
	return priv.Seed(), pubKey
}

// helloAuthVerifier 用给定公钥验签；通过时连接身份 = auth.name。
func helloAuthVerifier(pub []byte) HelloAuthVerifier {
	return func(req HelloRequest) (string, bool) {
		a := req.Auth
		if a == nil || !VerifyHello(pub, a.Name, a.Nonce, a.TS, a.Sig) {
			return "", false
		}
		return a.Name, true
	}
}

// helloTestClock 是可推进的固定时钟：ts 窗口与 nonce 窗口都跟着它走。
type helloTestClock struct {
	mu sync.Mutex
	at time.Time
}

func newHelloTestClock() *helloTestClock {
	return &helloTestClock{at: time.Unix(1_800_000_000, 0)}
}

func (c *helloTestClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.at
}

func (c *helloTestClock) advance(d time.Duration) {
	c.mu.Lock()
	c.at = c.at.Add(d)
	c.mu.Unlock()
}

// helloTestSigner 用注入时钟与自增 nonce 生成 auth，并记录最近一次签出的载荷。
type helloTestSigner struct {
	seed []byte
	name string
	clk  *helloTestClock
	err  error

	mu   sync.Mutex
	seq  int
	last HelloAuth
}

func (s *helloTestSigner) sign(HelloRequest) (*HelloAuth, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err != nil {
		return nil, s.err
	}
	s.seq++
	a := HelloAuth{
		Name:  s.name,
		TS:    strconv.FormatInt(s.clk.now().Unix(), 10),
		Nonce: fmt.Sprintf("nonce-%015d", s.seq), // 16 字节 ASCII；nonce 的具体格式由签发方决定
	}
	a.Sig = SignHello(s.seed, a.Name, a.Nonce, a.TS)
	s.last = a
	return &a, nil
}

func (s *helloTestSigner) lastAuth() HelloAuth {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.last
}

// helloPeer 是只做握手 + echo 回执的假对端，记录收到的帧与 hello body 的线上键值。
type helloPeer struct {
	mu     sync.Mutex
	frames []Frame
	hellos []map[string]msgpack.RawMessage
}

// startHelloPeer 起一个假对端，返回它的记录器与 ws:// 地址。
func startHelloPeer(t *testing.T, cardName string) (*helloPeer, string) {
	t.Helper()
	p := &helloPeer{}
	up := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer ws.Close()
		for {
			_, data, err := ws.ReadMessage()
			if err != nil {
				return
			}
			f, err := Unmarshal(data)
			if err != nil {
				return
			}
			p.mu.Lock()
			p.frames = append(p.frames, f)
			if f.Method == "hello" {
				var body map[string]msgpack.RawMessage
				if err := msgpack.Unmarshal(f.Body, &body); err == nil {
					p.hellos = append(p.hellos, body)
				}
			}
			p.mu.Unlock()
			var reply Frame
			if f.Method == "hello" {
				card := testCard()
				card.Name = cardName
				card.Actor = ServiceRef(cardName)
				reply, err = NewReply(f, ServiceRef(cardName), HelloResponse{Card: card})
			} else {
				reply, err = NewReply(f, ServiceRef(cardName), "ok")
			}
			if err != nil {
				return
			}
			raw, err := Marshal(reply)
			if err != nil {
				return
			}
			if err := ws.WriteMessage(websocket.BinaryMessage, raw); err != nil {
				return
			}
		}
	}))
	t.Cleanup(ts.Close)
	return p, "ws" + strings.TrimPrefix(ts.URL, "http")
}

func (p *helloPeer) frameCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.frames)
}

// waitHello 等到第 idx 条 hello 的 body 到达，返回它的线上键值。
func (p *helloPeer) waitHello(t *testing.T, idx int) map[string]msgpack.RawMessage {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		p.mu.Lock()
		if len(p.hellos) > idx {
			out := p.hellos[idx]
			p.mu.Unlock()
			return out
		}
		p.mu.Unlock()
		if time.Now().After(deadline) {
			t.Fatalf("等第 %d 条 hello 超时（已收到 %d 条）", idx, len(p.hellos))
		}
		time.Sleep(time.Millisecond)
	}
}

// wsHelloWithAuth 在裸连接上发一条带 auth 的 hello，返回回执。
func wsHelloWithAuth(t *testing.T, conn *websocket.Conn, actor Ref, seed []byte, name, nonce string, tsUnix int64) Frame {
	t.Helper()
	a := &HelloAuth{Name: name, TS: strconv.FormatInt(tsUnix, 10), Nonce: nonce}
	a.Sig = SignHello(seed, a.Name, a.Nonce, a.TS)
	f, err := NewCall(wsTestWork, actor, ServiceRef(wsTestService), "hello", HelloRequest{
		Protocol: ProtocolVersion, Actor: actor, Auth: a,
	})
	if err != nil {
		t.Fatalf("构造带 auth 的 hello: %v", err)
	}
	wsWriteFrame(t, conn, f)
	return wsReadFrame(t, conn)
}

// wsHelloWithoutAuth 在裸连接上发一条不带 auth 的 hello，返回回执。
func wsHelloWithoutAuth(t *testing.T, conn *websocket.Conn, actor Ref) Frame {
	t.Helper()
	f, err := NewCall(wsTestWork, actor, ServiceRef(wsTestService), "hello", HelloRequest{
		Protocol: ProtocolVersion, Actor: actor,
	})
	if err != nil {
		t.Fatalf("构造 hello: %v", err)
	}
	wsWriteFrame(t, conn, f)
	return wsReadFrame(t, conn)
}

// wsExpectClosed 确认服务端关掉了这条连接。
func wsExpectClosed(t *testing.T, conn *websocket.Conn) {
	t.Helper()
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, data, err := conn.ReadMessage(); err == nil {
		t.Fatalf("连接应已关闭，却读到了帧: %q", data)
	}
}

// expectPermissionDenied 断言回执是 permission_denied 的错误 reply。
// 先看 Status 再看 Error：成功回执的 Error 是 nil，直接 IsCode 会解引用空指针。
func expectPermissionDenied(t *testing.T, resp Frame) {
	t.Helper()
	if resp.Type != TypeReply || resp.Status != StatusError || resp.Error == nil || resp.Error.Code != CodePermissionDenied {
		t.Fatalf("回执 = %+v, want permission_denied", resp)
	}
}

// helloAuthEchoCall 构造一条 echo 调用。
func helloAuthEchoCall(t *testing.T, from Ref) Frame {
	t.Helper()
	f, err := NewCall(wsTestWork, from, ServiceRef(wsTestService), "echo", nil)
	if err != nil {
		t.Fatalf("构造 echo 调用: %v", err)
	}
	return f
}

// 签名对象的字节布局：utf8(name) || 0x00 || utf8(nonce) || 0x00 || utf8(ts)。
// 钉在字节上，而不是「本包自己签自己验」——自己对自己永远对得上，改错分隔符也测不出来。
func TestHelloSignBytesLayout(t *testing.T) {
	got := HelloSignBytes("tester", "bm9uY2U", "1800000000")
	want := []byte("tester\x00bm9uY2U\x001800000000")
	if !bytes.Equal(got, want) {
		t.Fatalf("签名对象 = %q, want %q", got, want)
	}
	// 三个字段都为空时只剩两个分隔符。
	if got := HelloSignBytes("", "", ""); !bytes.Equal(got, []byte{0, 0}) {
		t.Fatalf("全空字段的签名对象 = %v, want [0 0]", got)
	}
	// NUL 是分隔符：字段切分点不同就不能撞到同一串字节（否则可换字段位置伪造）。
	if bytes.Equal(HelloSignBytes("ab", "c", "1"), HelloSignBytes("a", "bc", "1")) {
		t.Fatal("字段切分点不同却给出同一签名对象：NUL 分隔失效")
	}
	if bytes.Equal(HelloSignBytes("a", "b", "c"), HelloSignBytes("a", "b", "c ")) {
		t.Fatal("尾随空格被忽略：ts 必须是逐字节比较")
	}
}

// 签名 / 验签往返：签名是无填充 base64url，公钥原值验得过。
func TestHelloAuthSignVerifyRoundTrip(t *testing.T) {
	seed, pub := helloAuthKey(t)
	sig := SignHello(seed, "tester", "nonce-1", "1800000000")
	if sig == "" {
		t.Fatal("SignHello 返回空签名")
	}
	if strings.ContainsAny(sig, "=+/") {
		t.Fatalf("签名不是无填充 base64url: %q", sig)
	}
	raw, err := base64.RawURLEncoding.DecodeString(sig)
	if err != nil {
		t.Fatalf("签名不是 base64url: %v", err)
	}
	if len(raw) != ed25519.SignatureSize {
		t.Fatalf("签名长度 = %d, want %d", len(raw), ed25519.SignatureSize)
	}
	if !VerifyHello(pub, "tester", "nonce-1", "1800000000", sig) {
		t.Fatal("自己签的载荷验不过")
	}
	// 种子长度非法 → 空签名（fail closed：验签必失败，不会静默通过）。
	if s := SignHello(seed[:len(seed)-1], "tester", "nonce-1", "1800000000"); s != "" {
		t.Fatalf("非法种子长度应返回空签名，got %q", s)
	}
	if VerifyHello(pub, "tester", "nonce-1", "1800000000", "") {
		t.Fatal("空签名验过了")
	}
}

// 篡改任一字段都必须验不过；格式不对的输入同样 false（统一「验不过」，不区分原因）。
func TestHelloAuthVerifyRejectsTampering(t *testing.T) {
	seed, pub := helloAuthKey(t)
	otherSeed, otherPub := helloAuthKey(t)
	sig := SignHello(seed, "tester", "nonce-1", "1800000000")
	if !VerifyHello(pub, "tester", "nonce-1", "1800000000", sig) {
		t.Fatal("基线验签失败")
	}
	cases := []struct {
		name  string
		pub   []byte
		name_ string
		nonce string
		ts    string
		sig   string
	}{
		{"改 name", pub, "other", "nonce-1", "1800000000", sig},
		{"改 nonce", pub, "tester", "nonce-2", "1800000000", sig},
		{"改 ts", pub, "tester", "nonce-1", "1800000001", sig},
		{"字段换位", pub, "nonce-1", "tester", "1800000000", sig},
		{"改签名", pub, "tester", "nonce-1", "1800000000", SignHello(seed, "tester", "nonce-2", "1800000000")},
		{"别的密钥签的", pub, "tester", "nonce-1", "1800000000", SignHello(otherSeed, "tester", "nonce-1", "1800000000")},
		{"签名截断", pub, "tester", "nonce-1", "1800000000", sig[:len(sig)-2]},
		{"签名带填充", pub, "tester", "nonce-1", "1800000000", sig + "="},
		{"签名非 base64", pub, "tester", "nonce-1", "1800000000", "!!!not-base64!!!"},
		{"空签名", pub, "tester", "nonce-1", "1800000000", ""},
		{"公钥换成别人的", otherPub, "tester", "nonce-1", "1800000000", sig},
		{"公钥长度不对", pub[:len(pub)-1], "tester", "nonce-1", "1800000000", sig},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if VerifyHello(tc.pub, tc.name_, tc.nonce, tc.ts, tc.sig) {
				t.Fatalf("篡改（%s）后仍然验过了", tc.name)
			}
		})
	}
}

// ts 窗口：与本地时间相差不超过 300 秒；超窗回 permission_denied 并关闭连接。
func TestServerHelloAuthTSWindow(t *testing.T) {
	seed, pub := helloAuthKey(t)
	clk := newHelloTestClock()
	card := wsTestCard(wsTestMethod("echo"))
	_, url := wsStartServer(t, card, WithHelloAuth(helloAuthVerifier(pub)), WithHelloAuthClock(clk.now))
	now := clk.now().Unix()
	cases := []struct {
		name   string
		offset int64
		ok     bool
	}{
		{"准点", 0, true},
		{"慢 299 秒", -299, true},
		{"快 299 秒", 299, true},
		{"慢 301 秒", -301, false},
		{"快 301 秒", 301, false},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			conn := wsDialRaw(t, url)
			resp := wsHelloWithAuth(t, conn, ServiceRef(wsTestService), seed, wsTestService,
				fmt.Sprintf("nonce-ts-%02d", i), now+tc.offset)
			if tc.ok {
				if resp.Status != StatusOK {
					t.Fatalf("窗口内 hello 回执 = %+v, want ok", resp)
				}
				return
			}
			expectPermissionDenied(t, resp)
			wsExpectClosed(t, conn)
		})
	}
}

// nonce 重放：10 分钟窗口内同一 nonce 一律拒；窗口外可按新 nonce 处理（重放面由 ts 窗口兜住）。
func TestServerHelloAuthNonceReplay(t *testing.T) {
	seed, pub := helloAuthKey(t)
	clk := newHelloTestClock()
	card := wsTestCard(wsTestMethod("echo"))
	_, url := wsStartServer(t, card, WithHelloAuth(helloAuthVerifier(pub)), WithHelloAuthClock(clk.now))
	const nonce = "nonce-replayed"

	conn := wsDialRaw(t, url)
	if resp := wsHelloWithAuth(t, conn, ServiceRef(wsTestService), seed, wsTestService, nonce, clk.now().Unix()); resp.Status != StatusOK {
		t.Fatalf("首次 hello 回执 = %+v, want ok", resp)
	}

	conn = wsDialRaw(t, url)
	expectPermissionDenied(t, wsHelloWithAuth(t, conn, ServiceRef(wsTestService), seed, wsTestService, nonce, clk.now().Unix()))
	wsExpectClosed(t, conn)

	// 9 分钟后仍在窗口内：换新 ts 也没用，nonce 已被占位。
	clk.advance(9 * time.Minute)
	conn = wsDialRaw(t, url)
	expectPermissionDenied(t, wsHelloWithAuth(t, conn, ServiceRef(wsTestService), seed, wsTestService, nonce, clk.now().Unix()))
	wsExpectClosed(t, conn)

	// 再往后 2 分钟（共 11 分钟）：占位过期，同一 nonce 可以再用。
	clk.advance(2 * time.Minute)
	conn = wsDialRaw(t, url)
	if resp := wsHelloWithAuth(t, conn, ServiceRef(wsTestService), seed, wsTestService, nonce, clk.now().Unix()); resp.Status != StatusOK {
		t.Fatalf("窗口外同一 nonce 回执 = %+v, want ok", resp)
	}
}

// nonce 缓存必须有界：对端不能用无限 nonce 把内存撑大。
func TestHelloNonceCacheBounded(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	c := newHelloNonceCache(func() time.Time { return now })
	// 每个 nonce 相隔 1ms（远小于 TTL，不会因过期被清），只有容量上限能让最早的条目出局。
	for i := 0; i < helloNonceCap+64; i++ {
		if c.replay(fmt.Sprintf("n-%05d", i)) {
			t.Fatalf("第 %d 个 nonce 被判成重放", i)
		}
		now = now.Add(time.Millisecond)
	}
	c.mu.Lock()
	size := len(c.seen)
	c.mu.Unlock()
	if size > helloNonceCap {
		t.Fatalf("nonce 缓存大小 = %d, 超过上限 %d", size, helloNonceCap)
	}
	// 最早的 64 个 nonce 被容量上限挤出：再出现时按新 nonce 处理（否则缓存会无限增长或直接拒新请求）。
	for i := 0; i < 64; i++ {
		if c.replay(fmt.Sprintf("n-%05d", i)) {
			t.Fatalf("最旧的 nonce n-%05d 应已因容量上限被挤出", i)
		}
	}
	// 窗口内重复必须拒；窗口外（TTL 之后）可以再用。
	if !c.replay("n-01000") {
		t.Fatal("窗口内重复 nonce 未被拒绝")
	}
	now = now.Add(HelloAuthNonceTTL)
	if c.replay("n-01000") {
		t.Fatal("TTL 之后同一 nonce 仍被判成重放")
	}
}

// 配置 verifier 后：验签通过 → 连接身份 = verifier 返回的 peer，处理器能读到；
// 客户端发出的 auth 与对端收到的 auth 逐字段一致。
func TestServerHelloAuthPeerVisibleToHandler(t *testing.T) {
	seed, pub := helloAuthKey(t)
	clk := newHelloTestClock()
	var mu sync.Mutex
	var verifierSaw HelloAuth
	verifier := func(req HelloRequest) (string, bool) {
		if req.Auth == nil || !VerifyHello(pub, req.Auth.Name, req.Auth.Nonce, req.Auth.TS, req.Auth.Sig) {
			return "", false
		}
		mu.Lock()
		verifierSaw = *req.Auth
		mu.Unlock()
		return req.Auth.Name, true
	}
	card := wsTestCard(wsTestMethod("echo"))
	srv, url := wsStartServer(t, card, WithHelloAuth(verifier), WithHelloAuthClock(clk.now))
	peers := make(chan string, 1)
	srv.Handle("echo", func(_ context.Context, c *Call) error {
		peers <- c.Peer()
		return c.Reply("ok")
	})

	signer := &helloTestSigner{seed: seed, name: wsTestService, clk: clk}
	c := wsDialClient(t, url, WithHelloAuthSigner(signer.sign))
	if _, err := c.Call(wsCtx(t), helloAuthEchoCall(t, ServiceRef(wsTestService))); err != nil {
		t.Fatalf("已认证连接的调用失败: %v", err)
	}
	select {
	case got := <-peers:
		if got != wsTestService {
			t.Fatalf("处理器读到的连接身份 = %q, want %q", got, wsTestService)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("处理器没有收到调用")
	}
	mu.Lock()
	saw := verifierSaw
	mu.Unlock()
	last := signer.lastAuth()
	if saw != last {
		t.Fatalf("对端收到的 auth = %+v, 客户端签出的 auth = %+v", saw, last)
	}
	if !VerifyHello(pub, saw.Name, saw.Nonce, saw.TS, saw.Sig) {
		t.Fatal("对端收到的 auth 用公钥验不过：线上字段与签名对象不一致")
	}
}

// 验签失败：回 permission_denied、关闭连接、处理器一次也没被执行。
func TestServerHelloAuthBadSignatureRejected(t *testing.T) {
	_, pub := helloAuthKey(t)
	wrongSeed, _ := helloAuthKey(t)
	clk := newHelloTestClock()
	card := wsTestCard(wsTestMethod("echo"))
	srv, url := wsStartServer(t, card, WithHelloAuth(helloAuthVerifier(pub)), WithHelloAuthClock(clk.now))
	var handled int32
	srv.Handle("echo", func(_ context.Context, c *Call) error {
		atomic.AddInt32(&handled, 1)
		return c.Reply("ok")
	})

	conn := wsDialRaw(t, url)
	expectPermissionDenied(t, wsHelloWithAuth(t, conn, ServiceRef(wsTestService), wrongSeed, wsTestService, "nonce-bad-sig", clk.now().Unix()))
	wsExpectClosed(t, conn)
	wsWaitMetric(t, srv, "sump_errors_total", func(m Metric) bool {
		return m.Labels["code"] == CodePermissionDenied
	})
	if n := atomic.LoadInt32(&handled); n != 0 {
		t.Fatalf("验签失败的连接上处理器被执行了 %d 次", n)
	}
}

// 带理由的 verifier：拒绝时把理由原样带给客户端（code / message 都用它），连接照旧关闭；
// 不给理由时仍回到默认的笼统文案。签名的判定不由这里做，这里只钉「理由怎么上线」。
func TestServerHelloAuthReasonCarriedToClient(t *testing.T) {
	clk := newHelloTestClock()
	seed, _ := helloAuthKey(t)
	const rosterText = "名册里还没有该身份的公钥（测试理由）"

	cases := []struct {
		name     string
		reason   *Error
		wantCode string
		wantMsg  string
	}{
		{"名册未就绪", ErrCode(CodePermissionDenied, rosterText, false, map[string]any{
			"reason": "temporarily_unknown", "internal": "仅供本地使用",
		}), CodePermissionDenied, rosterText},
		{"无公开原因", ErrCode(CodePermissionDenied, "拒绝", false, map[string]any{"reason": 1}), CodePermissionDenied, "拒绝"},
		{"签名不匹配（不给理由）", nil, CodePermissionDenied, "hello.auth 验签失败"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			card := wsTestCard(wsTestMethod("echo"))
			var handled int32
			srv, url := wsStartServer(t, card, WithHelloAuthReason(func(HelloRequest) (string, *Error) {
				return "", tc.reason
			}), WithHelloAuthClock(clk.now))
			srv.Handle("echo", func(_ context.Context, c *Call) error {
				atomic.AddInt32(&handled, 1)
				return c.Reply("ok")
			})

			conn := wsDialRaw(t, url)
			resp := wsHelloWithAuth(t, conn, ServiceRef(wsTestService), seed, wsTestService, "nonce-"+tc.name, clk.now().Unix())
			if resp.Status != StatusError || resp.Error == nil {
				t.Fatalf("被拒的 hello 回执 = %+v, want error", resp)
			}
			if resp.Error.Code != tc.wantCode {
				t.Fatalf("错误码 = %q, want %q（拒绝仍是 permission_denied，不因为带理由而变）", resp.Error.Code, tc.wantCode)
			}
			// 回执文案的 message 取自 err.Error()（含 code 前缀，既有行为，本次未改），
			// 所以这里只钉「理由那一段逐字到了客户端」。
			if !strings.Contains(resp.Error.Message, tc.wantMsg) {
				t.Fatalf("错误文案 = %q, want 含 %q", resp.Error.Message, tc.wantMsg)
			}
			if resp.Error.Retryable {
				t.Fatal("被拒的握手不应标 retryable（等不等由调用方决定，服务端不承诺）")
			}
			details := resp.Error.Details
			if tc.name == "名册未就绪" {
				if len(details) != 1 || details["reason"] != "temporarily_unknown" {
					t.Errorf("只应转交公开原因，得到 %v", details)
				}
			} else if len(details) != 0 {
				t.Errorf("未声明公开原因时不应转交详情 %v", details)
			}
			wsExpectClosed(t, conn)
			if n := atomic.LoadInt32(&handled); n != 0 {
				t.Fatalf("被拒的连接上处理器被执行了 %d 次", n)
			}
		})
	}
}

// 带理由的 verifier 通过时行为与 HelloAuth 一致：连接身份 = 返回的 peer。
func TestServerHelloAuthReasonAccepts(t *testing.T) {
	clk := newHelloTestClock()
	seed, pub := helloAuthKey(t)
	card := wsTestCard(wsTestMethod("echo"))
	srv, url := wsStartServer(t, card, WithHelloAuthReason(func(req HelloRequest) (string, *Error) {
		if req.Auth == nil || !VerifyHello(pub, req.Auth.Name, req.Auth.Nonce, req.Auth.TS, req.Auth.Sig) {
			return "", nil
		}
		return req.Auth.Name, nil
	}), WithHelloAuthClock(clk.now))
	peers := make(chan string, 1)
	srv.Handle("echo", func(_ context.Context, c *Call) error {
		peers <- c.Peer()
		return c.Reply("ok")
	})
	conn := wsDialRaw(t, url)
	if resp := wsHelloWithAuth(t, conn, ServiceRef(wsTestService), seed, wsTestService, "nonce-reason-ok", clk.now().Unix()); resp.Status != StatusOK {
		t.Fatalf("合法 hello 应通过，回执 = %+v", resp)
	}
	wsWriteFrame(t, conn, helloAuthEchoCall(t, ServiceRef(wsTestService)))
	if resp := wsReadFrame(t, conn); resp.Status != StatusOK {
		t.Fatalf("握手后的 echo 回执 = %+v, want ok", resp)
	}
	select {
	case got := <-peers:
		if got != wsTestService {
			t.Fatalf("Call.Peer() = %q, want %q", got, wsTestService)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("处理器没有收到调用")
	}
}

// 配置 verifier 但不带 auth：同样 permission_denied + 关闭（不放行成未认证连接）。
func TestServerHelloAuthMissingRejected(t *testing.T) {
	_, pub := helloAuthKey(t)
	clk := newHelloTestClock()
	card := wsTestCard(wsTestMethod("echo"))
	_, url := wsStartServer(t, card, WithHelloAuth(helloAuthVerifier(pub)), WithHelloAuthClock(clk.now))
	conn := wsDialRaw(t, url)
	expectPermissionDenied(t, wsHelloWithoutAuth(t, conn, ServiceRef(wsTestService)))
	wsExpectClosed(t, conn)
}

// 未配置 verifier：带 auth 的 hello 照样成功（协议只增不改），且连接身份为空。
func TestServerWithoutHelloAuthKeepsOldBehavior(t *testing.T) {
	card := wsTestCard(wsTestMethod("echo"))
	srv, url := wsStartServer(t, card)
	peers := make(chan string, 1)
	srv.Handle("echo", func(_ context.Context, c *Call) error {
		peers <- c.Peer()
		return c.Reply("ok")
	})
	seed, _ := helloAuthKey(t)
	conn := wsDialRaw(t, url)
	// 没配 verifier 时 auth 不参与判定：拿一个随便签的 auth 也必须照旧成功。
	if resp := wsHelloWithAuth(t, conn, ServiceRef(wsTestService), seed, wsTestService, "nonce-ignored", time.Now().Unix()); resp.Status != StatusOK {
		t.Fatalf("未配置 verifier 时带 auth 的 hello 回执 = %+v, want ok", resp)
	}
	wsWriteFrame(t, conn, helloAuthEchoCall(t, ServiceRef(wsTestService)))
	if resp := wsReadFrame(t, conn); resp.Status != StatusOK {
		t.Fatalf("握手后的 echo 回执 = %+v, want ok", resp)
	}
	select {
	case got := <-peers:
		if got != "" {
			t.Fatalf("未经认证的连接 Call.Peer() = %q, want 空串", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("处理器没有收到调用")
	}
}

// hello 里的 auth 是加法字段：没有 signer 时线上不出现 auth 键（旧实现互通），
// 有 signer 时 auth.name/ts/nonce/sig 四个键都出现且与签出一致。
func TestClientHelloAuthWireKeys(t *testing.T) {
	// 结构体层面：未设置 auth → 键不出现；设置 → 键出现。
	base := HelloRequest{Protocol: ProtocolVersion, Actor: ServiceRef("client"), Capabilities: []string{"msgpack"}}
	if got := wireKeys(t, base); strings.Contains(strings.Join(got, ","), "auth") {
		t.Fatalf("未设置 auth 时线上键名 = %v，不应含 auth", got)
	}
	withAuth := base
	withAuth.Auth = &HelloAuth{Name: "client", TS: "1800000000", Nonce: "n1", Sig: "s1"}
	wantTop := []string{"actor", "auth", "capabilities", "protocol"}
	if got := wireKeys(t, withAuth); strings.Join(got, ",") != strings.Join(wantTop, ",") {
		t.Fatalf("带 auth 的 hello 线上键名 = %v, want %v", got, wantTop)
	}
	wantSub := []string{"name", "nonce", "sig", "ts"}
	if got := wireKeys(t, *withAuth.Auth); strings.Join(got, ",") != strings.Join(wantSub, ",") {
		t.Fatalf("auth 子字段键名 = %v, want %v", got, wantSub)
	}

	// 线上端到端：客户端不配 signer 时 hello body 没有 auth 键。
	peer, url := startHelloPeer(t, wsTestService)
	plain := wsDialClient(t, url)
	if _, err := plain.Call(wsCtx(t), helloAuthEchoCall(t, AgentRef("client"))); err != nil {
		t.Fatalf("无认证客户端的调用失败: %v", err)
	}
	if body := peer.waitHello(t, 0); body["auth"] != nil {
		t.Fatalf("未配置 signer 时 hello body 出现了 auth: %s", body["auth"])
	}
	_ = plain.Close()

	// 配了 signer：hello body 带 auth，且与 signer 签出的字段一致。
	seed, _ := helloAuthKey(t)
	clk := newHelloTestClock()
	signer := &helloTestSigner{seed: seed, name: "client", clk: clk}
	authed := wsDialClient(t, url, WithHelloAuthSigner(signer.sign))
	if _, err := authed.Call(wsCtx(t), helloAuthEchoCall(t, AgentRef("client"))); err != nil {
		t.Fatalf("带 signer 客户端的调用失败: %v", err)
	}
	body := peer.waitHello(t, 1)
	rawAuth, ok := body["auth"]
	if !ok {
		t.Fatalf("配置 signer 后 hello body 没有 auth：%v", body)
	}
	var got HelloAuth
	if err := msgpack.Unmarshal(rawAuth, &got); err != nil {
		t.Fatalf("解 hello.auth: %v", err)
	}
	if want := signer.lastAuth(); got != want {
		t.Fatalf("线上 auth = %+v, signer 签出 = %+v", got, want)
	}
}

// signer 出错：握手失败（线上不发 hello），错误被粘住，绝不退化成不带认证的 hello。
func TestClientHelloAuthSignerErrorFailsHandshake(t *testing.T) {
	// 假对端用真服务名：若实现退化成「不带 auth 的 hello」，这里会握手成功——测试立刻变红。
	peer, url := startHelloPeer(t, wsTestService)
	seed, _ := helloAuthKey(t)
	signer := &helloTestSigner{seed: seed, name: "client", clk: newHelloTestClock(), err: fmt.Errorf("boom-密钥读不出来")}
	c := wsDialClient(t, url, WithHelloAuthSigner(signer.sign))
	_, err := c.Call(wsCtx(t), helloAuthEchoCall(t, AgentRef("client")))
	if err == nil {
		t.Fatal("signer 出错时调用应失败")
	}
	if !IsCode(err, CodeInternal) || !strings.Contains(err.Error(), "签名失败") {
		t.Fatalf("signer 出错时的错误 = %v, want internal 且说明签名失败", err)
	}
	if c.Handshook() {
		t.Fatal("signer 出错后不应标记握手完成")
	}
	_, again := c.Call(wsCtx(t), helloAuthEchoCall(t, AgentRef("client")))
	if again == nil || again.Error() != err.Error() {
		t.Fatalf("第二次调用的错误 = %v, want 与第一次相同（粘住）", again)
	}
	if n := peer.frameCount(); n != 0 {
		t.Fatalf("signer 出错时线上发出了 %d 帧，want 0（不能发不带 auth 的 hello）", n)
	}
}
