//go:build windows

package server

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"unsafe"

	"golang.org/x/sys/windows"
)

var procGetHandleInformation = windows.NewLazySystemDLL("kernel32.dll").NewProc("GetHandleInformation")

func queryHandleFlags(h windows.Handle) (uint32, error) {
	var flags uint32
	r1, _, e1 := procGetHandleInformation.Call(uintptr(h), uintptr(unsafe.Pointer(&flags)))
	if r1 == 0 {
		if e1 != nil {
			return 0, e1
		}
		return 0, errors.New("GetHandleInformation 调用失败")
	}
	return flags, nil
}

func TestWindowsInheritProbeHelper(t *testing.T) {
	if os.Getenv("SUMP_INHERIT_PROBE") != "1" {
		return
	}
	v, err := strconv.ParseUint(os.Getenv("SUMP_INHERIT_PROBE_HANDLE"), 16, 64)
	if err != nil {
		fmt.Println("PROBE_BAD_VALUE")
		return
	}
	if _, err := queryHandleFlags(windows.Handle(v)); err == nil {
		fmt.Printf("PROBE_INHERITED value=0x%x\n", v)
		return
	} else {
		fmt.Printf("PROBE_ABSENT value=0x%x err=%v\n", v, err)
	}
}

func TestWindowsSpawnInheritsOnlyListedStdHandles(t *testing.T) {
	self, err := windows.GetCurrentProcess()
	if err != nil {
		t.Fatalf("取当前进程句柄失败: %v", err)
	}
	event, err := windows.CreateEvent(nil, 0, 0, nil)
	if err != nil {
		t.Fatalf("创建探针事件失败: %v", err)
	}
	defer func() { _ = windows.CloseHandle(event) }()
	var probe windows.Handle
	if err := windows.DuplicateHandle(self, event, self, &probe, 0, true, windows.DUPLICATE_SAME_ACCESS); err != nil {
		t.Fatalf("复制可继承探针句柄失败: %v", err)
	}
	defer func() { _ = windows.CloseHandle(probe) }()
	flags, err := queryHandleFlags(probe)
	if err != nil || flags&windows.HANDLE_FLAG_INHERIT == 0 {
		t.Fatalf("探针句柄应可继承: flags=0x%x err=%v", flags, err)
	}
	t.Setenv("SUMP_INHERIT_PROBE", "1")
	t.Setenv("SUMP_INHERIT_PROBE_HANDLE", strconv.FormatUint(uint64(probe), 16))

	dbPath := filepath.Join(t.TempDir(), "data", "shell.db")
	s := New(Config{Name: "shell", Root: t.TempDir(), DBPath: dbPath}, log.New(io.Discard, "", 0))
	t.Cleanup(s.Shutdown)
	j := &job{item: "job-inherit-probe", trace: "work-inherit", callID: "call-inherit", command: "inherit-probe", workDir: t.TempDir()}
	var stdout, stderr bytes.Buffer
	outcome := s.runProcess(context.Background(), j, os.Args[0], []string{"-test.run=^TestWindowsInheritProbeHelper$"}, &stdout, &stderr)
	if outcome.startErr != nil || outcome.waitErr != nil {
		t.Fatalf("子进程探针失败: startErr=%v waitErr=%v stdout=%q stderr=%q", outcome.startErr, outcome.waitErr, stdout.String(), stderr.String())
	}
	out := stdout.String()
	t.Logf("父进程可继承事件句柄 value=0x%x；子进程探针输出: %s", uint64(probe), strings.TrimSpace(out))
	if !strings.Contains(out, "PROBE_ABSENT") || strings.Contains(out, "PROBE_INHERITED") {
		t.Fatalf("子进程不应继承白名单外句柄 0x%x: stdout=%q stderr=%q", uint64(probe), out, stderr.String())
	}
}
