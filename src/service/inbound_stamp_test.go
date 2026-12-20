package service

import (
	"context"
	"errors"
	"io"
	"log"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/NouSart/sump/spv2"
)

func stampTestLogger() *log.Logger { return log.New(io.Discard, "", 0) }

type stampRecord struct {
	stamp   InboundStamp
	ok      bool
	hasConn bool
}

type stampCapture struct {
	mu      sync.Mutex
	records []stampRecord
}

func (c *stampCapture) handler() NativeHandler {
	return func(ctx context.Context, call *spv2.Call) error {
		st, ok := InboundStampFrom(ctx)
		c.mu.Lock()
		c.records = append(c.records, stampRecord{stamp: st, ok: ok, hasConn: call.HasLiveConn()})
		c.mu.Unlock()
		return call.Reply(map[string]any{"ok": true})
	}
}

func (c *stampCapture) snapshot() []stampRecord {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]stampRecord(nil), c.records...)
}

func (c *stampCapture) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.records)
}

func assertInboundStamp(t *testing.T, st InboundStamp, mode string, authenticated bool, peerID, claimedID, method, frameID, workID, callID string) {
	t.Helper()
	if got := st.AuthMode(); got != mode {
		t.Errorf("AuthMode() = %q，期望 %q", got, mode)
	}
	if got := st.Authenticated(); got != authenticated {
		t.Errorf("Authenticated() = %v，期望 %v", got, authenticated)
	}
	if got := st.PeerID(); got != peerID {
		t.Errorf("PeerID() = %q，期望 %q", got, peerID)
	}
	if got := st.ClaimedID(); got != claimedID {
		t.Errorf("ClaimedID() = %q，期望 %q", got, claimedID)
	}
	if got := st.Method(); got != method {
		t.Errorf("Method() = %q，期望 %q", got, method)
	}
	if got := st.FrameID(); got != frameID {
		t.Errorf("FrameID() = %q，期望 %q", got, frameID)
	}
	if got := st.WorkID(); got != workID {
		t.Errorf("WorkID() = %q，期望 %q", got, workID)
	}
	if got := st.CallID(); got != callID {
		t.Errorf("CallID() = %q，期望 %q", got, callID)
	}
}

func invokeStampGuard(h spv2.Handler, ctx context.Context, call *spv2.Call) (err error, panicked any) {
	defer func() {
		if r := recover(); r != nil {
			panicked = r
		}
	}()
	err = h(ctx, call)
	return err, nil
}

func TestInboundStampStrictMint(t *testing.T) {
	const svcName = "stamp-target"
	s := New(Config{Name: svcName, AuthMode: AuthModeStrict, KeyFile: "-", SecretFile: "-", Logger: stampTestLogger()})
	capture := &stampCapture{}
	for _, name := range []string{"report_result", "store", "work_open"} {
		s.HandleNative(spv2.Method{Name: name}, capture.handler())
	}
	if err := s.buildSPv2(); err != nil {
		t.Fatalf("buildSPv2: %v", err)
	}
	ts := httptest.NewServer(s.spv2Srv.Handler())
	t.Cleanup(ts.Close)

	shellID := newTestIdentity(t)
	trustKey(s, "shell", shellID.pub)
	client := dialAsTest(t, "ws"+strings.TrimPrefix(ts.URL, "http"), "shell", shellID)

	specs := []struct {
		method, frameID, work, callID string
	}{
		{"report_result", " frame-strict-1 ", " work-strict-1 ", " call-strict-1 "},
		{"store", "frame-strict-2", "work-strict-2", "call-strict-2"},
		{"work_open", "frame-strict-3", "work-strict-3", ""},
	}
	for i, sp := range specs {
		f, err := spv2.NewCall(sp.work, spv2.ServiceRef("shell"), spv2.ServiceRef(svcName), sp.method, map[string]any{"n": i})
		if err != nil {
			t.Fatalf("构造 %s 调用帧: %v", sp.method, err)
		}
		f.ID = sp.frameID
		f.CallID = sp.callID
		resp, err := client.Call(context.Background(), f)
		if err != nil {
			t.Fatalf("strict 真回环调用 %s 失败: %v", sp.method, err)
		}
		if resp.Status != spv2.StatusOK {
			t.Fatalf("strict 真回环调用 %s status=%q，期望 ok", sp.method, resp.Status)
		}
	}

	records := capture.snapshot()
	if len(records) != len(specs) {
		t.Fatalf("strict handler 调用次数 = %d，期望 %d", len(records), len(specs))
	}
	for i, sp := range specs {
		rec := records[i]
		if !rec.ok {
			t.Fatalf("strict 第 %d 次调用（%s）handler 未取得入站章", i, sp.method)
		}
		if !rec.hasConn {
			t.Errorf("strict 第 %d 次调用（%s）handler 内 HasLiveConn() = false，期望 true", i, sp.method)
		}
		want := InboundStamp{
			authMode: AuthModeStrict, authenticated: true, peerID: "shell", claimedID: "shell",
			method: sp.method, frameID: sp.frameID, workID: sp.work, callID: sp.callID,
		}
		if rec.stamp != want {
			t.Errorf("strict 第 %d 次调用（%s）章 = %+v，期望 %+v", i, sp.method, rec.stamp, want)
		}
		assertInboundStamp(t, rec.stamp, AuthModeStrict, true, "shell", "shell", sp.method, sp.frameID, sp.work, sp.callID)
	}
}

func TestInboundStampOffMint(t *testing.T) {
	const svcName = "stamp-target"
	s := New(Config{Name: svcName, AuthMode: AuthModeOff, KeyFile: "-", SecretFile: "-", Logger: stampTestLogger()})
	capture := &stampCapture{}
	for _, name := range []string{"report_result", "work_open"} {
		s.HandleNative(spv2.Method{Name: name}, capture.handler())
	}
	if err := s.buildSPv2(); err != nil {
		t.Fatalf("buildSPv2: %v", err)
	}
	ts := httptest.NewServer(s.spv2Srv.Handler())
	t.Cleanup(ts.Close)

	client, err := spv2.Dial(t.Context(), "ws"+strings.TrimPrefix(ts.URL, "http"))
	if err != nil {
		t.Fatalf("off 真回环拨号失败: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })

	specs := []struct {
		method, from, frameID, work, callID string
	}{
		{"work_open", " timer-off ", " frame-off-1 ", " work-off-1 ", " call-off-1 "},
		{"report_result", "shell", "frame-off-2", "work-off-2", ""},
	}
	for i, sp := range specs {
		f, err := spv2.NewCall(sp.work, spv2.ServiceRef(sp.from), spv2.ServiceRef(svcName), sp.method, map[string]any{"n": i})
		if err != nil {
			t.Fatalf("构造 off %s 调用帧: %v", sp.method, err)
		}
		f.ID = sp.frameID
		f.CallID = sp.callID
		resp, err := client.Call(context.Background(), f)
		if err != nil {
			t.Fatalf("off 真回环调用 %s 失败: %v", sp.method, err)
		}
		if resp.Status != spv2.StatusOK {
			t.Fatalf("off 真回环调用 %s status=%q，期望 ok", sp.method, resp.Status)
		}
	}

	records := capture.snapshot()
	if len(records) != len(specs) {
		t.Fatalf("off handler 调用次数 = %d，期望 %d", len(records), len(specs))
	}
	for i, sp := range specs {
		rec := records[i]
		if !rec.ok {
			t.Fatalf("off 第 %d 次调用（%s）handler 未取得入站章", i, sp.method)
		}
		if !rec.hasConn {
			t.Errorf("off 第 %d 次调用（%s）handler 内 HasLiveConn() = false，期望 true", i, sp.method)
		}
		want := InboundStamp{
			authMode: AuthModeOff, authenticated: false, peerID: "", claimedID: sp.from,
			method: sp.method, frameID: sp.frameID, workID: sp.work, callID: sp.callID,
		}
		if rec.stamp != want {
			t.Errorf("off 第 %d 次调用（%s）章 = %+v，期望 %+v", i, sp.method, rec.stamp, want)
		}
		assertInboundStamp(t, rec.stamp, AuthModeOff, false, "", sp.from, sp.method, sp.frameID, sp.work, sp.callID)
	}
}

func TestInboundStampGuardRejectsFabricatedCall(t *testing.T) {
	legitFrame := func(t *testing.T, event bool) spv2.Frame {
		t.Helper()
		if event {
			f, err := spv2.NewEvent("w-fabricated", spv2.ServiceRef("shell"), spv2.ServiceRef("guard-target"), "report_result", map[string]any{"n": 1})
			if err != nil {
				t.Fatalf("构造合法形状的 event 帧: %v", err)
			}
			return f
		}
		f, err := spv2.NewCall("w-fabricated", spv2.ServiceRef("shell"), spv2.ServiceRef("guard-target"), "report_result", map[string]any{"n": 1})
		if err != nil {
			t.Fatalf("构造合法形状的 call 帧: %v", err)
		}
		f.CallID = "call-fabricated"
		return f
	}
	builders := []struct {
		name  string
		build func(*testing.T) *spv2.Call
	}{
		{"nil_call", func(*testing.T) *spv2.Call { return nil }},
		{"zero_value_call", func(*testing.T) *spv2.Call { return &spv2.Call{} }},
		{"valid_shape_call_conn_nil", func(t *testing.T) *spv2.Call { return &spv2.Call{Frame: legitFrame(t, false)} }},
		{"valid_shape_event_conn_nil", func(t *testing.T) *spv2.Call { return &spv2.Call{Frame: legitFrame(t, true)} }},
	}
	for _, mode := range []string{AuthModeStrict, AuthModeOff} {
		for _, b := range builders {
			t.Run(mode+"/"+b.name, func(t *testing.T) {
				s := New(Config{Name: "guard-target", AuthMode: mode, KeyFile: "-", SecretFile: "-", Logger: stampTestLogger()})
				probeCalled := 0
				probeGotStamp := false
				guarded := s.guardHandler("report_result", func(ctx context.Context, _ *spv2.Call) error {
					probeCalled++
					_, probeGotStamp = InboundStampFrom(ctx)
					return nil
				})
				call := b.build(t)
				var before spv2.Frame
				if call != nil {
					before = call.Frame
				}
				parent := context.Background()
				err, panicked := invokeStampGuard(guarded, parent, call)
				if panicked != nil {
					t.Fatalf("守卫对裸造 Call 发生 panic：%v", panicked)
				}
				if probeCalled != 0 {
					t.Fatalf("探针处理器被调用了 %d 次，期望 0", probeCalled)
				}
				if probeGotStamp {
					t.Fatal("探针处理器取到章，期望失败路径不铸章")
				}
				var se *spv2.Error
				if !errors.As(err, &se) {
					t.Fatalf("守卫应返回 *spv2.Error permission_denied，实际 %T: %v", err, err)
				}
				if se.Code != spv2.CodePermissionDenied {
					t.Errorf("守卫拒绝码 = %q，期望 %q（message=%q）", se.Code, spv2.CodePermissionDenied, se.Message)
				}
				if _, ok := InboundStampFrom(parent); ok {
					t.Error("守卫不得把章写回调用方传入的父 context")
				}
				if call != nil && !reflect.DeepEqual(call.Frame, before) {
					t.Errorf("守卫改写了 call.Frame：before=%+v after=%+v", before, call.Frame)
				}
				if st, ok := mintInboundStamp(mode, "report_result", call); ok {
					t.Errorf("mintInboundStamp 不应为没有真实连接的 Call 铸章，实际得到 %+v", st)
				}
			})
		}
	}
}

func TestInboundStampStrictRejectsUnfinishedHello(t *testing.T) {
	const svcName = "stamp-target"
	s := New(Config{Name: svcName, AuthMode: AuthModeStrict, KeyFile: "-", SecretFile: "-", Logger: stampTestLogger()})
	capture := &stampCapture{}
	s.HandleNative(spv2.Method{Name: "report_result"}, capture.handler())
	if err := s.buildSPv2(); err != nil {
		t.Fatalf("buildSPv2: %v", err)
	}
	ts := httptest.NewServer(s.spv2Srv.Handler())
	t.Cleanup(ts.Close)

	conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(ts.URL, "http"), nil)
	if err != nil {
		t.Fatalf("裸 WS 拨号失败: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	f, err := spv2.NewCall("w-no-hello", spv2.ServiceRef("shell"), spv2.ServiceRef(svcName), "report_result", map[string]any{"n": 1})
	if err != nil {
		t.Fatalf("构造业务帧: %v", err)
	}
	raw, err := spv2.Marshal(f)
	if err != nil {
		t.Fatalf("编码业务帧: %v", err)
	}
	if err := conn.WriteMessage(websocket.BinaryMessage, raw); err != nil {
		t.Fatalf("写未握手业务帧: %v", err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	_, data, err := conn.ReadMessage()
	if err != nil {
		t.Fatalf("未完成 hello 发业务帧后未收到错误回执: %v", err)
	}
	resp, err := spv2.Unmarshal(data)
	if err != nil {
		t.Fatalf("解码回执: %v", err)
	}
	if resp.Type != spv2.TypeReply || resp.Status != spv2.StatusError || resp.Error == nil {
		t.Fatalf("未完成 hello 业务帧的回执 = %+v，期望 error reply", resp)
	}
	if resp.Error.Code != spv2.CodeInvalidArgument {
		t.Errorf("未完成 hello 的拒绝码 = %q，期望 %q（message=%q）", resp.Error.Code, spv2.CodeInvalidArgument, resp.Error.Message)
	}
	if got := capture.count(); got != 0 {
		t.Fatalf("未完成 hello 的帧到达了 handler %d 次，期望 0", got)
	}
}

func TestInboundStampStrictRejectsEmptyPeerOnLiveConn(t *testing.T) {
	const svcName = "stamp-target"
	s := New(Config{Name: svcName, AuthMode: AuthModeStrict, KeyFile: "-", SecretFile: "-", Logger: stampTestLogger()})
	capture := &stampCapture{}
	card := spv2.Card{
		Protocol: spv2.ProtocolVersion, Name: svcName, Actor: spv2.ServiceRef(svcName), Version: "test",
		Methods:       []spv2.Method{{Name: "report_result", Shape: spv2.ShapeCall, Version: 1}},
		Limits:        spv2.Limits{MaxBody: 1 << 20},
		Observability: spv2.Observability{Health: true, Metrics: true},
	}
	srv, err := spv2.NewServer(card, spv2.WithLogger(stampTestLogger()))
	if err != nil {
		t.Fatalf("构造不带 hello verifier 的服务端: %v", err)
	}
	srv.Handle("report_result", s.guardHandler("report_result", spv2.Handler(capture.handler())))
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	client, err := spv2.Dial(t.Context(), "ws"+strings.TrimPrefix(ts.URL, "http"))
	if err != nil {
		t.Fatalf("无签名客户端拨号失败: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })
	f, err := spv2.NewCall("w-empty-peer", spv2.ServiceRef("shell"), spv2.ServiceRef(svcName), "report_result", map[string]any{"n": 1})
	if err != nil {
		t.Fatalf("构造业务帧: %v", err)
	}
	_, err = client.Call(context.Background(), f)
	var se *spv2.Error
	if !errors.As(err, &se) {
		t.Fatalf("不验签连接上的 strict 业务调用应得 *spv2.Error permission_denied，实际 %T: %v", err, err)
	}
	if se.Code != spv2.CodePermissionDenied {
		t.Errorf("strict 空 peer 拒绝码 = %q，期望 %q（message=%q）", se.Code, spv2.CodePermissionDenied, se.Message)
	}
	if got := capture.count(); got != 0 {
		t.Fatalf("strict 空 peer 的调用到达了 handler %d 次，期望 0", got)
	}
}

func TestInboundStampStrictRejectsFailedHelloAuth(t *testing.T) {
	const svcName = "stamp-target"
	for _, tc := range []struct {
		name  string
		build func(t *testing.T, s *Service, url string) *spv2.Client
	}{
		{"missing_auth", func(t *testing.T, _ *Service, url string) *spv2.Client {
			c, err := spv2.Dial(t.Context(), url)
			if err != nil {
				t.Fatalf("无签名客户端拨号失败: %v", err)
			}
			return c
		}},
		{"bad_signature", func(t *testing.T, _ *Service, url string) *spv2.Client {
			wrong := newTestIdentity(t)
			c, err := spv2.Dial(t.Context(), url, wrong.signer("shell"))
			if err != nil {
				t.Fatalf("错误签名客户端拨号失败: %v", err)
			}
			return c
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := New(Config{Name: svcName, AuthMode: AuthModeStrict, KeyFile: "-", SecretFile: "-", Logger: stampTestLogger()})
			capture := &stampCapture{}
			s.HandleNative(spv2.Method{Name: "report_result"}, capture.handler())
			if err := s.buildSPv2(); err != nil {
				t.Fatalf("buildSPv2: %v", err)
			}
			trusted := newTestIdentity(t)
			trustKey(s, "shell", trusted.pub)
			ts := httptest.NewServer(s.spv2Srv.Handler())
			t.Cleanup(ts.Close)

			client := tc.build(t, s, "ws"+strings.TrimPrefix(ts.URL, "http"))
			t.Cleanup(func() { _ = client.Close() })
			f, err := spv2.NewCall("w-failed-hello", spv2.ServiceRef("shell"), spv2.ServiceRef(svcName), "report_result", map[string]any{"n": 1})
			if err != nil {
				t.Fatalf("构造业务帧: %v", err)
			}
			_, err = client.Call(context.Background(), f)
			if err == nil {
				t.Fatal("hello 验签失败后的业务调用不应成功")
			}
			var se *spv2.Error
			if errors.As(err, &se) && se.Code != spv2.CodePermissionDenied {
				t.Errorf("hello 拒绝错误码 = %q，期望 %q（message=%q）", se.Code, spv2.CodePermissionDenied, se.Message)
			}
			if got := capture.count(); got != 0 {
				t.Fatalf("hello 验签失败后的调用到达了 handler %d 次，期望 0", got)
			}
		})
	}
}

func TestInboundStampGuardChecksBeforeMint(t *testing.T) {
	const svcName = "stamp-target"
	t.Run("strict/from_mismatch", func(t *testing.T) {
		s := New(Config{Name: svcName, AuthMode: AuthModeStrict, KeyFile: "-", SecretFile: "-", Logger: stampTestLogger()})
		capture := &stampCapture{}
		s.HandleNative(spv2.Method{Name: "report_result"}, capture.handler())
		if err := s.buildSPv2(); err != nil {
			t.Fatalf("buildSPv2: %v", err)
		}
		shellID := newTestIdentity(t)
		trustKey(s, "shell", shellID.pub)
		ts := httptest.NewServer(s.spv2Srv.Handler())
		t.Cleanup(ts.Close)
		client := dialAsTest(t, "ws"+strings.TrimPrefix(ts.URL, "http"), "shell", shellID)

		good, err := spv2.NewCall("w-ok", spv2.ServiceRef("shell"), spv2.ServiceRef(svcName), "report_result", map[string]any{"n": 1})
		if err != nil {
			t.Fatalf("构造正对照帧: %v", err)
		}
		if _, err := client.Call(context.Background(), good); err != nil {
			t.Fatalf("strict 正对照调用失败: %v", err)
		}
		bad, err := spv2.NewCall("w-bad-from", spv2.ServiceRef("timer"), spv2.ServiceRef(svcName), "report_result", map[string]any{"n": 2})
		if err != nil {
			t.Fatalf("构造 from 不符帧: %v", err)
		}
		_, err = client.Call(context.Background(), bad)
		var se *spv2.Error
		if !errors.As(err, &se) || se.Code != spv2.CodePermissionDenied {
			t.Fatalf("strict from 不符应得 permission_denied，实际 %T: %v", err, err)
		}
		if got := capture.count(); got != 1 {
			t.Fatalf("strict from 不符后 handler 调用次数 = %d，期望仍为 1", got)
		}
	})

	t.Run("strict/bad_cap", func(t *testing.T) {
		s := New(Config{Name: svcName, AuthMode: AuthModeStrict, KeyFile: "-", SecretFile: "-", Logger: stampTestLogger()})
		capture := &stampCapture{}
		s.HandleNative(spv2.Method{Name: "report_result"}, capture.handler())
		if err := s.buildSPv2(); err != nil {
			t.Fatalf("buildSPv2: %v", err)
		}
		shellID := newTestIdentity(t)
		trustKey(s, "shell", shellID.pub)
		ts := httptest.NewServer(s.spv2Srv.Handler())
		t.Cleanup(ts.Close)
		client := dialAsTest(t, "ws"+strings.TrimPrefix(ts.URL, "http"), "shell", shellID)

		good, err := spv2.NewCall("w-ok", spv2.ServiceRef("shell"), spv2.ServiceRef(svcName), "report_result", map[string]any{"n": 1})
		if err != nil {
			t.Fatalf("构造正对照帧: %v", err)
		}
		if _, err := client.Call(context.Background(), good); err != nil {
			t.Fatalf("strict 正对照调用失败: %v", err)
		}
		bad, err := spv2.NewCall("w-bad-cap", spv2.ServiceRef("shell"), spv2.ServiceRef(svcName), "report_result", map[string]any{"n": 2})
		if err != nil {
			t.Fatalf("构造坏令牌帧: %v", err)
		}
		bad.Cap = "not-a-valid-capability-token"
		_, err = client.Call(context.Background(), bad)
		var se *spv2.Error
		if !errors.As(err, &se) || se.Code != spv2.CodePermissionDenied {
			t.Fatalf("strict 坏能力令牌应得 permission_denied，实际 %T: %v", err, err)
		}
		if got := capture.count(); got != 1 {
			t.Fatalf("strict 坏能力令牌后 handler 调用次数 = %d，期望仍为 1", got)
		}
	})

	t.Run("off/bad_cap", func(t *testing.T) {
		s := New(Config{Name: svcName, AuthMode: AuthModeOff, KeyFile: "-", SecretFile: "-", Logger: stampTestLogger()})
		capture := &stampCapture{}
		s.HandleNative(spv2.Method{Name: "report_result"}, capture.handler())
		if err := s.buildSPv2(); err != nil {
			t.Fatalf("buildSPv2: %v", err)
		}
		ts := httptest.NewServer(s.spv2Srv.Handler())
		t.Cleanup(ts.Close)
		client, err := spv2.Dial(t.Context(), "ws"+strings.TrimPrefix(ts.URL, "http"))
		if err != nil {
			t.Fatalf("off 拨号失败: %v", err)
		}
		t.Cleanup(func() { _ = client.Close() })

		good, err := spv2.NewCall("w-ok", spv2.ServiceRef("shell"), spv2.ServiceRef(svcName), "report_result", map[string]any{"n": 1})
		if err != nil {
			t.Fatalf("构造正对照帧: %v", err)
		}
		if _, err := client.Call(context.Background(), good); err != nil {
			t.Fatalf("off 正对照调用失败: %v", err)
		}
		bad, err := spv2.NewCall("w-bad-cap", spv2.ServiceRef("shell"), spv2.ServiceRef(svcName), "report_result", map[string]any{"n": 2})
		if err != nil {
			t.Fatalf("构造坏令牌帧: %v", err)
		}
		bad.Cap = "not-a-valid-capability-token"
		_, err = client.Call(context.Background(), bad)
		var se *spv2.Error
		if !errors.As(err, &se) || se.Code != spv2.CodePermissionDenied {
			t.Fatalf("off 坏能力令牌应得 permission_denied，实际 %T: %v", err, err)
		}
		if got := capture.count(); got != 1 {
			t.Fatalf("off 坏能力令牌后 handler 调用次数 = %d，期望仍为 1", got)
		}
		records := capture.snapshot()
		if records[0].stamp.Authenticated() || records[0].stamp.AuthMode() != AuthModeOff {
			t.Errorf("off 正对照章 = %+v，期望未认证自称档", records[0].stamp)
		}
	})
}

func TestInboundStampGuardMintsFreshStampForEachCall(t *testing.T) {
	const svcName = "stamp-target"
	s := New(Config{Name: svcName, AuthMode: AuthModeStrict, KeyFile: "-", SecretFile: "-", Logger: stampTestLogger()})
	var mu sync.Mutex
	var liveCalls []*spv2.Call
	s.HandleNative(spv2.Method{Name: "report_result"}, func(_ context.Context, call *spv2.Call) error {
		mu.Lock()
		liveCalls = append(liveCalls, call)
		mu.Unlock()
		return call.Reply(map[string]any{"ok": true})
	})
	s.HandleNative(spv2.Method{Name: "work_open"}, func(_ context.Context, call *spv2.Call) error {
		mu.Lock()
		liveCalls = append(liveCalls, call)
		mu.Unlock()
		return call.Reply(map[string]any{"ok": true})
	})
	if err := s.buildSPv2(); err != nil {
		t.Fatalf("buildSPv2: %v", err)
	}
	shellID := newTestIdentity(t)
	trustKey(s, "shell", shellID.pub)
	ts := httptest.NewServer(s.spv2Srv.Handler())
	t.Cleanup(ts.Close)
	client := dialAsTest(t, "ws"+strings.TrimPrefix(ts.URL, "http"), "shell", shellID)

	send := func(method, work, frameID, callID string) {
		f, err := spv2.NewCall(work, spv2.ServiceRef("shell"), spv2.ServiceRef(svcName), method, map[string]any{"n": 1})
		if err != nil {
			t.Fatalf("构造 %s 帧: %v", method, err)
		}
		f.ID = frameID
		f.CallID = callID
		if _, err := client.Call(context.Background(), f); err != nil {
			t.Fatalf("调用 %s 失败: %v", method, err)
		}
	}
	send("report_result", "w-first", "frame-first", "call-first")
	send("work_open", "w-second", "frame-second", "call-second")

	mu.Lock()
	calls := append([]*spv2.Call(nil), liveCalls...)
	mu.Unlock()
	if len(calls) != 2 {
		t.Fatalf("真回环捕获 live Call 数 = %d，期望 2", len(calls))
	}

	var muProbe sync.Mutex
	var got []InboundStamp
	probe := func(name string) spv2.Handler {
		return func(ctx context.Context, _ *spv2.Call) error {
			st, ok := InboundStampFrom(ctx)
			if !ok {
				t.Errorf("重新过守卫（%s）后 handler 未取得章", name)
			}
			muProbe.Lock()
			got = append(got, st)
			muProbe.Unlock()
			return nil
		}
	}
	guardedFirst := s.guardHandler("report_result", probe("report_result"))
	guardedSecond := s.guardHandler("work_open", probe("work_open"))

	var firstCtx context.Context
	firstHolder := s.guardHandler("report_result", func(ctx context.Context, _ *spv2.Call) error {
		firstCtx = ctx
		return nil
	})
	if err, panicked := invokeStampGuard(firstHolder, context.Background(), calls[0]); panicked != nil || err != nil {
		t.Fatalf("首章捕获调用失败：err=%v panic=%v", err, panicked)
	}
	st, ok := InboundStampFrom(firstCtx)
	if !ok {
		t.Fatal("首章捕获 context 中没有章")
	}
	assertInboundStamp(t, st, AuthModeStrict, true, "shell", "shell", "report_result", "frame-first", "w-first", "call-first")

	// 把带着第一枚章的 context 交给处理另一帧的守卫：必须返回第二帧的新章，而不是沿用父 context 的旧章。
	if err, panicked := invokeStampGuard(guardedSecond, firstCtx, calls[1]); panicked != nil || err != nil {
		t.Fatalf("带着旧章重新过守卫失败：err=%v panic=%v", err, panicked)
	}
	if len(got) != 1 {
		t.Fatalf("重新过守卫后探针调用次数 = %d，期望 1", len(got))
	}
	assertInboundStamp(t, got[0], AuthModeStrict, true, "shell", "shell", "work_open", "frame-second", "w-second", "call-second")
	old, ok := InboundStampFrom(firstCtx)
	if !ok {
		t.Fatal("重新铸章不应改写父 context 中的旧章")
	}
	assertInboundStamp(t, old, AuthModeStrict, true, "shell", "shell", "report_result", "frame-first", "w-first", "call-first")

	// 直接以空 context 进入另一方法的守卫：同样铸出当次章。
	if err, panicked := invokeStampGuard(guardedFirst, nil, calls[0]); panicked != nil || err != nil {
		t.Fatalf("nil context 直接过守卫失败：err=%v panic=%v", err, panicked)
	}
	if len(got) != 2 {
		t.Fatalf("nil context 重新过守卫后探针调用次数 = %d，期望 2", len(got))
	}
	assertInboundStamp(t, got[1], AuthModeStrict, true, "shell", "shell", "report_result", "frame-first", "w-first", "call-first")
}
