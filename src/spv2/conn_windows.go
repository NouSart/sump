//go:build windows

package spv2

import (
	"errors"
	"syscall"
)

// Go syscall 未导出以下 Winsock 错误码，使用稳定数值声明。
const (
	wsaErrNetReset = syscall.Errno(10052)
	wsaErrNotConn  = syscall.Errno(10057)
	wsaErrShutdown = syscall.Errno(10058)
	wsaErrDiscon   = syscall.Errno(10101)
)

var connGoneErrnos = [...]syscall.Errno{
	syscall.WSAECONNRESET,
	syscall.WSAECONNABORTED,
	syscall.ERROR_NETNAME_DELETED,
	syscall.ERROR_BROKEN_PIPE,
	syscall.ERROR_OPERATION_ABORTED,
	wsaErrNetReset,
	wsaErrNotConn,
	wsaErrShutdown,
	wsaErrDiscon,
}

func connGonePlatform(err error) bool {
	for _, errno := range connGoneErrnos {
		if errors.Is(err, errno) {
			return true
		}
	}
	return false
}
