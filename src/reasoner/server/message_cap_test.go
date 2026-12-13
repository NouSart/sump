package server

// message 入口的令牌转发（第四步 D3-2 收口）的包内测试：真 reasoner 实例（严格鉴权）+
// 真 WS 会话替身 + 真令牌（用测试身份的私钥签，reasoner 按名册里的公钥验签）。
//
// 要证的三件事：
//   - 带令牌的 message → reasoner 替入口调用 work_open / store 时，帧头 cap **逐字节等于**
//     入站帧的令牌（会话据此把令牌落到 works.cap_token，后续步骤的 step_open 回执带回）；
//   - A2A 入队（message_post）同样原样转发；
//   - 不带令牌的 message → 这几帧的帧头 cap 为空（不是空串占位、也不是别的值），
//     读取类调用（work_get）任何情况下都不带令牌（令牌只在替调用方写会话时扩散）。

import (
	"context"
	"io"
	"log"
	"sync"
	"testing"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/reasoner/llm"
	"github.com/NouSart/sump/spv2"
)

// testCapToken 用测试身份 iss 的私钥签一枚带指定能力的令牌。
// reasoner 的入站守卫要按名册里 iss 的公钥验签，所以 iss 必须是登记过的测试身份。
func testCapToken(t *testing.T, iss string, caps ...string) string {
	t.Helper()
	token, err := protocol.SignCapability(testSeed(iss), protocol.CapabilityClaims{
		V: 1, Iss: iss, Sub: "owner:" + iss, Role: protocol.RoleOwner,
		Caps: caps, Exp: time.Now().Add(10 * time.Minute).Unix(),
		Jti: "jti-msgcap-" + spv2.NewID(),
	})
	if err != nil {
		t.Fatalf("签令牌失败: %v", err)
	}
	return token
}

// msgSessionStub 是会话替身：只记帧头（方法名 + cap），并回最小合法回执。
type msgSessionStub struct {
	mu     sync.Mutex
	frames []stepSessionFrame
	entry  string // work_get 回执里的入口；空 = 冷启动（回 not_found）
}

func (m *msgSessionStub) noteFrame(method string, call *spv2.Call) {
	m.mu.Lock()
	m.frames = append(m.frames, stepSessionFrame{Method: method, Cap: call.Frame.Cap})
	m.mu.Unlock()
}

func (m *msgSessionStub) snapshot() []stepSessionFrame {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]stepSessionFrame(nil), m.frames...)
}

// startMsgSession 起会话替身（work_get / work_open / store / message_post / wake），
// 并以 session 之名注册进替身中心。
func startMsgSession(t *testing.T, c *stepCenter, name string) *msgSessionStub {
	t.Helper()
	m := &msgSessionStub{}
	srv, url := stepEndpoint(t, name,
		spv2.Method{Name: "work_get", Shape: spv2.ShapeCall},
		spv2.Method{Name: "work_open", Shape: spv2.ShapeCall},
		spv2.Method{Name: "store", Shape: spv2.ShapeCall},
		spv2.Method{Name: "message_post", Shape: spv2.ShapeCall},
		spv2.Method{Name: "wake", Shape: spv2.ShapeCall},
	)
	srv.Handle("work_get", func(_ context.Context, call *spv2.Call) error {
		m.noteFrame("work_get", call)
		m.mu.Lock()
		entry := m.entry
		m.mu.Unlock()
		if entry == "" {
			// 冷启动：work 还没登记（首次消息由 work_open 现场登记）。
			return call.ReplyError(spv2.CodeNotFound, "work 不存在（测试替身：冷启动）", false, nil)
		}
		return call.Reply(map[string]any{"work": spv2.Work{
			ID: call.WorkID(), Root: call.WorkID(), Class: spv2.ClassRequest, Status: spv2.WorkRunning,
			Owner: spv2.ServiceRef(entry), Agent: spv2.AgentRef("reasoner"), Entry: spv2.ServiceRef(entry),
		}})
	})
	srv.Handle("work_open", func(_ context.Context, call *spv2.Call) error {
		m.noteFrame("work_open", call)
		var p protocol.WorkOpenPayload
		if err := call.Frame.DecodeBody(&p); err != nil {
			return call.ReplyError(spv2.CodeInvalidArgument, err.Error(), false, nil)
		}
		m.mu.Lock()
		m.entry = p.Boss
		m.mu.Unlock()
		return call.Reply(protocol.WorkOpenResult{TaskID: "task-cap"})
	})
	srv.Handle("store", func(_ context.Context, call *spv2.Call) error {
		m.noteFrame("store", call)
		var p protocol.StorePayload
		if err := call.Frame.DecodeBody(&p); err != nil {
			return call.ReplyError(spv2.CodeInvalidArgument, err.Error(), false, nil)
		}
		return call.Reply(protocol.StoreResult{ItemID: "item-cap-1", Seq: 1})
	})
	srv.Handle("message_post", func(_ context.Context, call *spv2.Call) error {
		m.noteFrame("message_post", call)
		return call.Reply(map[string]any{"message": map[string]any{"body_ref": int64(7)}})
	})
	srv.Handle("wake", func(_ context.Context, call *spv2.Call) error {
		m.noteFrame("wake", call)
		return call.Reply(protocol.WakeResult{Pending: true})
	})
	c.register(t, name, url, srv.Card().Methods)
	return m
}

// msgCapServer 起一个严格鉴权的真 reasoner（会话服务名按 sessionName）。
func msgCapServer(t *testing.T, c *stepCenter, sessionName string) *Server {
	t.Helper()
	s := New(strictTestConfig(t, Config{
		Name: "reasoner", Listen: "127.0.0.1:0", Center: c.url,
		HeartbeatInterval: 100 * time.Millisecond, Session: sessionName,
		LLM: &llm.Fake{}, SecretFile: "-",
	}), log.New(io.Discard, "", 0))
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	if err := s.Start(ctx); err != nil {
		t.Fatalf("启动严格鉴权的 reasoner 失败: %v", err)
	}
	t.Cleanup(s.Shutdown)
	return s
}

// sendMessageFrame 以 who 身份（登记身份 + 签名 hello）向 reasoner 发一帧 message。
func sendMessageFrame(t *testing.T, s *Server, who, work string, from spv2.Ref, p protocol.MessagePayload, token string) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	c := dialAs(t, ctx, s.WsURL(), "reasoner", who)
	f, err := spv2.NewCall(work, from, spv2.ServiceRef("reasoner"), "message", p)
	if err != nil {
		t.Fatalf("构造 message 帧失败: %v", err)
	}
	f.Cap = token
	_, err = c.Call(ctx, f)
	return err
}

// TestMessageForwardsTokenToWorkOpenAndStore：入口带令牌发消息 → 替调用方写会话的两跳
// （work_open / store）原样带上同一枚令牌；读取类 work_get 不带。
func TestMessageForwardsTokenToWorkOpenAndStore(t *testing.T) {
	c := startStepCenter(t)
	sess := startMsgSession(t, c, "session")
	s := msgCapServer(t, c, "session")

	const entry = "e2e-entry"
	token := testCapToken(t, entry, protocol.CapShell, protocol.CapSessionWrite)
	if err := sendMessageFrame(t, s, entry, "w-entry-cap",
		spv2.ServiceRef(entry),
		protocol.MessagePayload{Text: "帮我跑 echo hi", Conversation: "c-cap",
			Sender: &protocol.Sender{Channel: "private", Owner: true}},
		token); err != nil {
		t.Fatalf("带令牌的 message 应被受理: %v", err)
	}

	frames := sess.snapshot()
	for _, method := range []string{"work_open", "store"} {
		got := capsOf(frames, method)
		if len(got) != 1 {
			t.Fatalf("会话替身应收到 1 帧 %s，实际 %d 帧（%+v）", method, len(got), frames)
		}
		if got[0] != token {
			t.Fatalf("%s 的帧头 cap 应原样等于入站令牌（逐字节），实际 %q", method, got[0])
		}
	}
	// 入口归属校验读账本事实（work_get）是读取类调用：任何情况下都不带令牌。
	if got := capsOf(frames, "work_get"); len(got) != 1 || got[0] != "" {
		t.Fatalf("work_get 是读账本事实，不带令牌，实际 %v", got)
	}
}

// TestMessageWithoutTokenForwardsNoCap：不带令牌的 message → 替调用方写会话的帧头也不带
// cap（不带令牌就不转发，绝不带一个空串或别的值）。
func TestMessageWithoutTokenForwardsNoCap(t *testing.T) {
	c := startStepCenter(t)
	sess := startMsgSession(t, c, "session")
	s := msgCapServer(t, c, "session")

	const entry = "e2e-entry"
	if err := sendMessageFrame(t, s, entry, "w-no-cap",
		spv2.ServiceRef(entry),
		protocol.MessagePayload{Text: "没有令牌的一轮", Conversation: "c-nocap",
			Sender: &protocol.Sender{Channel: "private", Owner: true}},
		""); err != nil {
		t.Fatalf("不带令牌的 message 仍应被受理: %v", err)
	}

	frames := sess.snapshot()
	for _, method := range []string{"work_open", "store"} {
		got := capsOf(frames, method)
		if len(got) != 1 {
			t.Fatalf("会话替身应收到 1 帧 %s，实际 %d 帧（%+v）", method, len(got), frames)
		}
		if got[0] != "" {
			t.Fatalf("没有入站令牌时 %s 不得带 cap，实际 %q", method, got[0])
		}
	}
}

// TestMessageForwardsTokenToA2APost：A2A 入队（agent 消息）同样是「替调用方往会话里写」，
// 帧头原样带令牌；随后的 wake 是 reasoner 自己的账本动作，不带。
func TestMessageForwardsTokenToA2APost(t *testing.T) {
	c := startStepCenter(t)
	sess := startMsgSession(t, c, "session")
	s := msgCapServer(t, c, "session")

	const sender = "e2e-sender"
	token := testCapToken(t, sender, protocol.CapShell)
	if err := sendMessageFrame(t, s, sender, "w-src-cap",
		spv2.AgentRef(sender),
		protocol.MessagePayload{Text: "进展？", Work: "w-target-cap"}, token); err != nil {
		t.Fatalf("agent message 应被受理: %v", err)
	}

	frames := sess.snapshot()
	posts := capsOf(frames, "message_post")
	if len(posts) != 1 || posts[0] != token {
		t.Fatalf("A2A 入队的帧头 cap 应原样等于入站令牌，实际 %v（%+v）", posts, frames)
	}
	if got := capsOf(frames, "wake"); len(got) != 1 || got[0] != "" {
		t.Fatalf("A2A 唤醒是 reasoner 自己的账本动作，不带令牌，实际 %v", got)
	}
}
