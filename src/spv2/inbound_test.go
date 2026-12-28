package spv2

import (
	"context"
	"errors"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/vmihailenco/msgpack/v5"
)

func TestServerRejectsMissingWireHeaders(t *testing.T) {
	srv, url := wsStartServer(t, wsTestCard(wsTestMethod("count")))
	var handled atomic.Int32
	srv.Handle("count", func(_ context.Context, c *Call) error {
		handled.Add(1)
		return c.Reply("ok")
	})
	for _, field := range []string{"v", "id", "work", "from", "to"} {
		t.Run(field, func(t *testing.T) {
			conn := wsDialRaw(t, url)
			wsHandshake(t, conn)
			fields := map[string]any{
				"v": ProtocolVersion, "id": "request", "type": TypeCall,
				"work": wsTestWork, "from": AgentRef("client"), "to": ServiceRef(wsTestService), "method": "count",
			}
			delete(fields, field)
			data, err := msgpack.Marshal(fields)
			if err != nil {
				t.Fatal(err)
			}
			if err := conn.WriteMessage(websocket.BinaryMessage, data); err != nil {
				t.Fatal(err)
			}
			if err := conn.SetReadDeadline(time.Now().Add(wsTestTimeout)); err != nil {
				t.Fatal(err)
			}
			_, _, err = conn.ReadMessage()
			var networkErr net.Error
			if err == nil || (errors.As(err, &networkErr) && networkErr.Timeout()) {
				t.Fatalf("缺 %s 应断开，不应收到回复或读超时，实际 %v", field, err)
			}
		})
	}
	if n := handled.Load(); n != 0 {
		t.Fatalf("缺字段的请求被执行了 %d 次", n)
	}
	waitReasonCounter(t, srv, "sump_dropped_total", "invalid_frame", 5)
}

func TestServerRejectionIsValidReply(t *testing.T) {
	_, url := wsStartServer(t, wsTestCard())
	conn := wsDialRaw(t, url)
	wsHandshake(t, conn)
	for _, tc := range []struct {
		name, code string
		change     func(*Frame)
	}{
		{"method", CodeInvalidArgument, func(f *Frame) { f.Method = "" }},
		{"content_type", CodeInvalidArgument, func(f *Frame) { f.ContentType = "application/unknown" }},
		{"tenant", CodeNotSupported, func(f *Frame) { f.From.Tenant = "reserved" }},
	} {
		f, err := NewCall(wsTestWork, AgentRef("client"), ServiceRef(wsTestService), "health", nil)
		if err != nil {
			t.Fatal(err)
		}
		tc.change(&f)
		wsWriteFrame(t, conn, f)
		got := wsReadFrame(t, conn)
		if err := got.Validate(); err != nil {
			t.Errorf("%s 的错误回复未通过校验: %v", tc.name, err)
		}
		if got.ReplyTo != f.ID || got.Work != f.Work || got.To.ID != f.From.ID || got.Type != TypeReply || got.Status != StatusError || got.Error == nil || got.Error.Code != tc.code {
			t.Fatalf("%s 的错误回复归属或错误码不符: %+v", tc.name, got)
		}
	}
	f, err := NewCall(wsTestWork, AgentRef("client"), ServiceRef(wsTestService), "health", nil)
	if err != nil {
		t.Fatal(err)
	}
	f.ContentType, f.From.Authority = "", ""
	wsWriteFrame(t, conn, f)
	if got := wsReadFrame(t, conn); got.Status != StatusOK || got.ReplyTo != f.ID || got.To.Authority != AuthorityNone || got.ContentType != ContentTypeMsgPack {
		t.Fatalf("省略可选字段后未按默认值执行: %+v", got)
	}
}
