package spv2

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"testing"
	"time"
)

func TestServerCloseDisconnectsPendingCalls(t *testing.T) {
	srv, url := wsStartServer(t, wsTestCard(wsTestMethod("wait")))
	started := make(chan struct{})
	finish := make(chan struct{})
	defer close(finish)
	srv.Handle("wait", func(ctx context.Context, call *Call) error {
		close(started)
		select {
		case <-finish:
			return call.Reply(nil)
		case <-ctx.Done():
			return ctx.Err()
		}
	})
	active, idle := wsDialClient(t, url), wsDialClient(t, url)
	req, err := NewCall(wsTestWork, AgentRef("client"), ServiceRef(wsTestService), "wait", nil)
	if err != nil {
		t.Fatal(err)
	}
	callDone := make(chan error, 1)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	go func() {
		_, err := active.Call(ctx, req)
		callDone <- err
	}()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("应用未收到调用")
	}
	var group sync.WaitGroup
	for range 12 {
		group.Go(func() {
			if err := srv.Close(); err != nil {
				t.Errorf("重复关闭: %v", err)
			}
		})
	}
	group.Wait()
	select {
	case err := <-callDone:
		if !errors.Is(err, ErrConnClosed) {
			t.Fatalf("待回执调用没有收到断线，得到 %v", err)
		}
	case <-ctx.Done():
		t.Fatal("仍在等回执")
	}
	select {
	case <-idle.Done():
	case <-ctx.Done():
		t.Fatal("未握手连接没有断开")
	}
	if c, err := Dial(ctx, url); err == nil {
		_ = c.Close()
		t.Fatal("停止接入后仍升级了新的连接")
	}
}

func TestServerCloseDuringUpgrade(t *testing.T) {
	srv, url := wsStartServer(t, wsTestCard(wsTestMethod("unused")))
	inside := make(chan struct{})
	release := make(chan struct{})
	resume := sync.OnceFunc(func() { close(release) })
	defer resume()
	srv.upgrader.CheckOrigin = func(*http.Request) bool {
		close(inside)
		<-release
		return true
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	dialed := make(chan *Client, 1)
	go func() {
		c, _ := Dial(ctx, url)
		dialed <- c
	}()
	select {
	case <-inside:
	case <-ctx.Done():
		t.Fatal("未进入升级阶段")
	}
	stopped := make(chan error, 1)
	go func() { stopped <- srv.Close() }()
	select {
	case err := <-stopped:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("关停被升级阻塞")
	}
	resume()
	select {
	case c := <-dialed:
		if c == nil {
			return
		}
		defer c.Close()
		select {
		case <-c.Done():
		case <-ctx.Done():
			t.Fatal("关停时完成升级的连接未关闭")
		}
	case <-ctx.Done():
		t.Fatal("连接升级没有结束")
	}
}

func TestServerDropsFinishedConnections(t *testing.T) {
	srv, url := wsStartServer(t, wsTestCard(wsTestMethod("unused")))
	defer srv.Close()
	for range 16 {
		c := wsDialClient(t, url)
		if _, err := c.Hello(t.Context(), AgentRef("client"), ServiceRef(wsTestService)); err != nil {
			t.Fatal(err)
		}
		_ = c.Close()
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		srv.connMu.Lock()
		got := len(srv.conns)
		srv.connMu.Unlock()
		if got == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("断连后仍保留 %d 条连接", got)
		}
		time.Sleep(time.Millisecond)
	}
}
