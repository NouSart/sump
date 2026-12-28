package spv2

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestClientInvalidFirstUseLeavesConnectionIdle(t *testing.T) {
	from, to := ServiceRef("client"), ServiceRef(wsTestService)
	for _, name := range []string{"event_as_call", "event_as_stream", "invalid_send", "reply_as_send", "invalid_hello", "logical_first_target"} {
		t.Run(name, func(t *testing.T) {
			peer, url := startHelloPeer(t, to.ID)
			c := wsDialClient(t, url)
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			ev, err := NewEvent(wsTestWork, from, to, "progress", nil)
			if err != nil {
				t.Fatal(err)
			}
			req := wsCall(t, from, "echo", nil)
			switch name {
			case "event_as_call":
				_, err = c.Call(ctx, ev)
			case "event_as_stream":
				_, err = c.Stream(ctx, ev)
			case "invalid_send":
				ev.Work = ""
				err = c.Send(ev)
			case "reply_as_send":
				reply, e := NewReply(req, to, "done")
				if e != nil {
					t.Fatal(e)
				}
				err = c.Send(reply)
			case "invalid_hello":
				_, err = c.Hello(ctx, Ref{}, to)
			case "logical_first_target":
				f := req
				f.To = WorkRef(f.Work)
				_, err = c.Call(ctx, f)
			}
			if !IsCode(err, CodeInvalidArgument) {
				t.Errorf("本地参数错误未拒绝: %v", err)
			}
			if peer.frameCount() != 0 || c.Handshook() {
				t.Error("错误请求不应触发握手或业务发送")
			}
			if _, err = c.Call(wsCtx(t), req); err != nil {
				t.Fatalf("合法调用仍然失败: %v", err)
			}
			if n := peer.frameCount(); n != 2 {
				t.Fatalf("应只有 hello 与一次 echo，实发 %d 帧", n)
			}
		})
	}
}

func TestClientDispatchesEventsOnlyAfterValidHello(t *testing.T) {
	for _, mode := range []string{"ok", "wrong_actor", "no_actor", "duplicate_method"} {
		t.Run(mode, func(t *testing.T) {
			up := websocket.Upgrader{}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				ws, err := up.Upgrade(w, r, nil)
				if err != nil {
					return
				}
				defer ws.Close()
				_, raw, err := ws.ReadMessage()
				if err != nil {
					return
				}
				req, err := Unmarshal(raw)
				if err != nil {
					return
				}
				card := wsTestCard(wsTestMethod("echo"))
				switch mode {
				case "wrong_actor":
					card.Actor = ServiceRef("other")
				case "no_actor":
					card.Actor = Ref{}
				case "duplicate_method":
					card.Methods = append(card.Methods, card.Methods[0])
				}
				before, err := NewEvent(req.Work, req.To, req.From, "early", nil)
				if err != nil {
					return
				}
				reply, err := NewReply(req, req.To, HelloResponse{Card: card})
				if err != nil {
					return
				}
				after, err := NewEvent(req.Work, req.To, req.From, "ready", nil)
				if err != nil {
					return
				}
				for _, f := range []Frame{before, reply, after} {
					b, err := Marshal(f)
					if err != nil || ws.WriteMessage(websocket.BinaryMessage, b) != nil {
						return
					}
				}
				if mode != "ok" {
					return
				}
				for {
					if _, _, err := ws.ReadMessage(); err != nil {
						return
					}
				}
			}))
			defer server.Close()
			var early atomic.Int32
			ready := make(chan struct{}, 1)
			c := wsDialClient(t, HTTPToWS(server.URL), WithOnEvent(func(f Frame) {
				if f.Method == "ready" {
					ready <- struct{}{}
				} else {
					early.Add(1)
				}
			}))
			ctx := wsCtx(t)
			_, err := c.Hello(ctx, ServiceRef("caller"), ServiceRef(wsTestService))
			if mode == "ok" {
				if err != nil {
					t.Fatal(err)
				}
				select {
				case <-ready:
				case <-ctx.Done():
					t.Fatal("握手后紧随的事件丢失")
				}
			} else {
				if !IsCode(err, CodeInvalidArgument) || c.Handshook() {
					t.Fatalf("错误服务卡仍然握手: %v", err)
				}
				select {
				case <-c.Done():
				case <-ctx.Done():
					t.Fatal("测试服务断开后读循环仍未退出")
				}
				if len(ready) != 0 {
					t.Fatal("握手失败后事件进入业务")
				}
			}
			if early.Load() != 0 {
				t.Fatal("握手前的事件进入业务")
			}
		})
	}
}
