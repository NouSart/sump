//go:build windows

package l1check

import (
	"syscall"
	"time"
	"unsafe"
)

var (
	kernel32                = syscall.NewLazyDLL("kernel32.dll")
	procOpenProcess         = kernel32.NewProc("OpenProcess")
	procGetProcessTimes     = kernel32.NewProc("GetProcessTimes")
	procWaitForSingleObject = kernel32.NewProc("WaitForSingleObject")
	procCloseHandle         = kernel32.NewProc("CloseHandle")
)

type rawFiletime struct {
	low  uint32
	high uint32
}

func (ft rawFiletime) bits() uint64 {
	return uint64(ft.high)<<32 | uint64(ft.low)
}

type realKernel struct{}

func rawLastError(err error) uint32 {
	if err == nil {
		return 0
	}
	if errno, ok := err.(syscall.Errno); ok {
		return uint32(errno)
	}
	return 0
}

func (realKernel) OpenProcess(access uint32, inheritHandle bool, pid uint32) (uintptr, uint32) {
	inherit := uintptr(0)
	if inheritHandle {
		inherit = 1
	}
	h, _, e := procOpenProcess.Call(uintptr(access), inherit, uintptr(pid))
	return h, rawLastError(e)
}

func (realKernel) GetProcessTimes(handle uintptr) (uint64, uint64, bool, uint32) {
	var creation, exit, kernel, user rawFiletime
	r1, _, e := procGetProcessTimes.Call(handle,
		uintptr(unsafe.Pointer(&creation)),
		uintptr(unsafe.Pointer(&exit)),
		uintptr(unsafe.Pointer(&kernel)),
		uintptr(unsafe.Pointer(&user)))
	if r1 == 0 {
		return 0, 0, false, rawLastError(e)
	}
	return creation.bits(), exit.bits(), true, rawLastError(e)
}

func (realKernel) WaitForSingleObject(handle uintptr, timeoutMillis uint32) (uint32, uint32) {
	r1, _, e := procWaitForSingleObject.Call(handle, uintptr(timeoutMillis))
	return uint32(r1), rawLastError(e)
}

func (realKernel) CloseHandle(handle uintptr) uint32 {
	_, _, e := procCloseHandle.Call(handle)
	return rawLastError(e)
}

func Supported() bool {
	return true
}

func Query(baseline *Baseline) Result {
	return queryWith(realKernel{}, baseline, time.Now())
}
