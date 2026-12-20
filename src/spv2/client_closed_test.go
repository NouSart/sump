package spv2

import (
	"errors"
	"fmt"
	"net"
	"syscall"
	"testing"

	"github.com/gorilla/websocket"
)

// 关闭语义只有一种：对端消失（RST/EPIPE/已关闭/WebSocket close）都归一到 ErrConnClosed；真网络故障仍上抛。
func TestConnGoneClassification(t *testing.T) {
	for _, err := range []error{
		websocket.ErrCloseSent,
		&websocket.CloseError{Code: websocket.CloseNormalClosure},
		fmt.Errorf("read: %w", &websocket.CloseError{Code: websocket.CloseGoingAway, Text: "bye"}),
		net.ErrClosed,
		fmt.Errorf("write: %w", syscall.ECONNRESET),
		fmt.Errorf("write: %w", syscall.ECONNABORTED),
		fmt.Errorf("write: %w", syscall.EPIPE),
	} {
		if !connGone(err) {
			t.Fatalf("%v 应视为连接已关闭", err)
		}
	}
	for _, err := range []error{errors.New("some transient network error"), syscall.ETIMEDOUT} {
		if connGone(err) {
			t.Fatalf("%v 不应被当成连接已关闭", err)
		}
	}
	if connGone(nil) {
		t.Fatal("nil 不是关闭")
	}
}
