//go:build windows

package spv2

import (
	"net"
	"os"
	"syscall"
	"testing"
)

func TestConnGoneWindowsSocketErrors(t *testing.T) {
	const (
		wsaErrNoBufs   = syscall.Errno(10055)
		wsaErrTimedOut = syscall.Errno(10060)
	)
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"WSAECONNRESET", syscall.WSAECONNRESET},
		{"WSAECONNABORTED", syscall.WSAECONNABORTED},
		{"ERROR_NETNAME_DELETED", syscall.ERROR_NETNAME_DELETED},
		{"ERROR_BROKEN_PIPE", syscall.ERROR_BROKEN_PIPE},
		{"ERROR_OPERATION_ABORTED", syscall.ERROR_OPERATION_ABORTED},
		{"WSAENETRESET", wsaErrNetReset},
		{"WSAENOTCONN", wsaErrNotConn},
		{"WSAESHUTDOWN", wsaErrShutdown},
		{"WSAEDISCON", wsaErrDiscon},
		{"WSAENOBUFS", wsaErrNoBufs},
		{"WSAETIMEDOUT", wsaErrTimedOut},
	} {
		t.Run(tc.name, func(t *testing.T) {
			errno, ok := tc.err.(syscall.Errno)
			if !ok {
				t.Fatalf("测试夹具不是 syscall.Errno: %T", tc.err)
			}
			err := &net.OpError{Op: "write", Net: "tcp", Err: os.NewSyscallError("wsasend", errno)}
			wantGone := tc.name != "WSAENOBUFS" && tc.name != "WSAETIMEDOUT"
			if got := connGone(err); got != wantGone {
				t.Fatalf("connGone(%v) = %v, want %v", err, got, wantGone)
			}
		})
	}
}
