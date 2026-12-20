package spv2

import (
	"context"
	"errors"
	"io"
	"log"
	"sync/atomic"
	"testing"

	"github.com/gorilla/websocket"
)

const wantUnsupportedContentTypeReason = "unsupported_content_type"

func requireUnsupportedContentTypeReason(t *testing.T, err error) {
	t.Helper()
	if err == nil {
		t.Fatalf("期望 invalid_argument（reason=%s），实际没有错误", wantUnsupportedContentTypeReason)
	}
	var se *Error
	if !errors.As(err, &se) {
		t.Fatalf("期望 *Error，实际 %T: %v", err, err)
	}
	if se.Code != CodeInvalidArgument {
		t.Fatalf("错误码 = %q，期望 %q（message=%q）", se.Code, CodeInvalidArgument, se.Message)
	}
	reason, _ := se.Details["reason"].(string)
	if reason != wantUnsupportedContentTypeReason {
		t.Fatalf("Details[reason] = %q，期望 %q（details=%#v）", reason, wantUnsupportedContentTypeReason, se.Details)
	}
}

func TestR1ValidateContentTypeReason(t *testing.T) {
	base, err := NewCall(wsTestWork, ServiceRef("caller"), ServiceRef(wsTestService), "probe", []byte{0x80})
	if err != nil {
		t.Fatalf("构造基础帧: %v", err)
	}
	for _, ct := range []string{ContentTypeMsgPack, ContentTypeJSON, ContentTypeText, ContentTypeBinary, ""} {
		f := base
		f.ContentType = ct
		if err := f.Validate(); err != nil {
			t.Errorf("已知 content_type %q 不应被 Validate 拒绝: %v", ct, err)
		}
	}
	for _, ct := range []string{"application/xml", "text/html", "application/x-unknown", "APPLICATION/MSGPACK", "application/msgpack; charset=utf-8", " "} {
		f := base
		f.ContentType = ct
		requireUnsupportedContentTypeReason(t, f.Validate())
	}
}

func TestR1DecodeBodyUnknownContentTypeReason(t *testing.T) {
	for _, ct := range []string{"application/xml", "application/x-unknown", " "} {
		f := Frame{ContentType: ct, Body: []byte{0x80}}
		var dst map[string]any
		requireUnsupportedContentTypeReason(t, f.DecodeBody(&dst))
	}
}

func TestR1RawWebSocketUnknownContentTypeRejected(t *testing.T) {
	srv, url := wsStartServer(t, wsTestCard(wsTestMethod("probe")), WithLogger(log.New(io.Discard, "", 0)))
	var calls atomic.Int32
	srv.Handle("probe", func(_ context.Context, c *Call) error {
		calls.Add(1)
		return c.Reply(map[string]any{"ok": true})
	})
	conn := wsDialRaw(t, url)
	wsHandshake(t, conn)
	for i, ct := range []string{"application/xml", "application/x-unknown", "APPLICATION/MSGPACK", "text/html"} {
		f, err := NewCall(wsTestWork, ServiceRef("caller"), ServiceRef(wsTestService), "probe", map[string]any{"n": i})
		if err != nil {
			t.Fatalf("构造业务帧: %v", err)
		}
		f.ContentType = ct
		if err := f.Validate(); err == nil {
			t.Fatalf("前置：未知 content_type %q 应在高层客户端就被 Validate 拒绝", ct)
		} else {
			requireUnsupportedContentTypeReason(t, err)
		}
		data, err := Marshal(f)
		if err != nil {
			t.Fatalf("编码原始 WS 帧: %v", err)
		}
		if err := conn.WriteMessage(websocket.BinaryMessage, data); err != nil {
			t.Fatalf("写原始 WS 帧（content_type=%q）: %v", ct, err)
		}
		resp := wsReadFrame(t, conn)
		if resp.Type != TypeReply || resp.Status != StatusError || resp.Error == nil {
			t.Fatalf("原始 WS 帧（content_type=%q）的回执 = %+v，期望 error reply", ct, resp)
		}
		if resp.ReplyTo != f.ID {
			t.Fatalf("回执 reply_to=%q，期望 %q", resp.ReplyTo, f.ID)
		}
		requireUnsupportedContentTypeReason(t, resp.Error)
		if got := calls.Load(); got != 0 {
			t.Fatalf("未知 content_type %q 的原始帧进入了 handler：calls=%d", ct, got)
		}
	}

	okFrame, err := NewCall(wsTestWork, ServiceRef("caller"), ServiceRef(wsTestService), "probe", map[string]any{"n": 99})
	if err != nil {
		t.Fatalf("构造合法 MsgPack 正对照帧: %v", err)
	}
	wsWriteFrame(t, conn, okFrame)
	okResp := wsReadFrame(t, conn)
	if okResp.Status != StatusOK || okResp.Error != nil {
		t.Fatalf("同一连接上的合法 MsgPack 正对照回执 = %+v，期望 ok", okResp)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("正对照 handler 调用次数 = %d，期望 1", got)
	}
}
