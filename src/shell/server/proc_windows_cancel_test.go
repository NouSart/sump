//go:build windows

package server

import (
	"context"
	"errors"
	"io"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"golang.org/x/sys/windows"
)

func newCancelRaceServer(t *testing.T, dbPath string) *Server {
	t.Helper()
	s := New(Config{Name: "shell", Root: t.TempDir(), DBPath: dbPath}, log.New(io.Discard, "", 0))
	t.Cleanup(s.Shutdown)
	return s
}

func drainProcPipes(sp *suspendedProc) (<-chan error, <-chan error) {
	stdoutDone := make(chan error, 1)
	stderrDone := make(chan error, 1)
	go func() {
		_, err := io.Copy(io.Discard, sp.stdoutR)
		stdoutDone <- err
	}()
	go func() {
		_, err := io.Copy(io.Discard, sp.stderrR)
		stderrDone <- err
	}()
	return stdoutDone, stderrDone
}

func waitProcSignaled(t *testing.T, sp *suspendedProc) uint32 {
	t.Helper()
	ev, err := windows.WaitForSingleObject(sp.process, 10000)
	if err != nil || ev != windows.WAIT_OBJECT_0 {
		sp.terminateAndClose()
		t.Fatalf("等待进程 %d 退出失败: wait=0x%x err=%v", sp.pid, ev, err)
	}
	var code uint32
	if err := windows.GetExitCodeProcess(sp.process, &code); err != nil {
		sp.terminateAndClose()
		t.Fatalf("读取进程 %d 退出码失败: %v", sp.pid, err)
	}
	return code
}

func storedExitCode(t *testing.T, dbPath, baselineID string) int64 {
	t.Helper()
	db := openShellDBTCP(t, dbPath)
	var exitCode int64
	if err := db.QueryRow(`SELECT exit_code FROM process_readings WHERE baseline_id = ?`, baselineID).Scan(&exitCode); err != nil {
		t.Fatalf("读取进程退出读数失败: %v", err)
	}
	return exitCode
}

func assertPIDNotOpenable(t *testing.T, pid uint32) {
	t.Helper()
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err == nil {
		_ = windows.CloseHandle(h)
		t.Fatalf("收尾后不应仍能按 PID %d 打开已退出进程", pid)
	}
	if !errors.Is(err, windows.ERROR_INVALID_PARAMETER) {
		t.Fatalf("收尾后按 PID %d 打开应得 ERROR_INVALID_PARAMETER(87)，实际 %v", pid, err)
	}
}

func TestWaitWindowsProcessNaturalExitBeforeCancelIsProcessDone(t *testing.T) {
	bash := testBash(t)
	dbPath := filepath.Join(t.TempDir(), "data", "shell.db")
	s := newCancelRaceServer(t, dbPath)
	workDir := t.TempDir()
	j := &job{item: "job-natural-exit-cancel", trace: "work-natural-exit", callID: "call-natural-exit", command: "exit 7", workDir: workDir}
	sp, err := s.prepareSuspendedCommand(j, bash, []string{"-c", "exit 7"})
	if err != nil {
		t.Fatalf("挂起创建进程失败: %v", err)
	}
	if err := sp.resumeThread(); err != nil {
		sp.terminateAndClose()
		t.Fatalf("恢复线程失败: %v", err)
	}
	if code := waitProcSignaled(t, sp); code != 7 {
		sp.terminateAndClose()
		t.Fatalf("自然退出码=%d want=7", code)
	}
	stdoutDone, stderrDone := drainProcPipes(sp)

	ctl := newJobControl()
	ctl.requestCancel()
	outcome := s.waitWindowsProcess(ctl.ctx, sp, stdoutDone, stderrDone)
	misreported := outcome.killErr != nil && !errors.Is(outcome.killErr, os.ErrProcessDone)
	t.Logf("自然退出后走取消路径: pid=%d killErr=%v misreported=%v exited=%v waitErr=%v", sp.pid, outcome.killErr, misreported, outcome.exited, outcome.waitErr)
	if !errors.Is(outcome.killErr, os.ErrProcessDone) {
		t.Fatalf("进程已自然退出，killErr 应归一为 os.ErrProcessDone，实际 %v", outcome.killErr)
	}
	if misreported {
		t.Fatalf("自然退出不得误报终止失败: %v", outcome.killErr)
	}
	if !outcome.exited {
		t.Fatal("进程已退出，exited 应为 true")
	}
	var ee interface{ ExitCode() int }
	if !errors.As(outcome.waitErr, &ee) || ee.ExitCode() != 7 {
		t.Fatalf("应按真实退出码 7 记账，实际 waitErr=%v", outcome.waitErr)
	}
	ctl.recordRun(errors.Is(ctl.ctx.Err(), context.Canceled), outcome.exited, outcome.killErr)
	if confirmed, unconfirmed := ctl.cancelState(); confirmed || unconfirmed {
		t.Fatalf("自然退出不算被取消，也不应 unconfirmed: confirmed=%v unconfirmed=%v", confirmed, unconfirmed)
	}
	if code := storedExitCode(t, dbPath, sp.baselineID); code != 7 {
		t.Fatalf("L2 读数应按真实退出码 7 记账，实际 %d", code)
	}
	assertPIDNotOpenable(t, sp.pid)
}

func TestWaitWindowsProcessKillRaceAfterNaturalExitNormalizes(t *testing.T) {
	bash := testBash(t)
	dbPath := filepath.Join(t.TempDir(), "data", "shell.db")
	s := newCancelRaceServer(t, dbPath)
	workDir := t.TempDir()
	command := "sleep 1; exit 5"
	j := &job{item: "job-kill-race-cancel", trace: "work-kill-race", callID: "call-kill-race", command: command, workDir: workDir}
	var sp *suspendedProc
	var found *os.Process
	killEntered := make(chan struct{})
	old := killProcessTree
	killProcessTree = func(p *os.Process) error {
		found = p
		close(killEntered)
		_, _ = windows.WaitForSingleObject(sp.process, 10000)
		return errors.New("simulated taskkill denial after process exited")
	}
	t.Cleanup(func() { killProcessTree = old })

	var err error
	sp, err = s.prepareSuspendedCommand(j, bash, []string{"-c", command})
	if err != nil {
		t.Fatalf("挂起创建进程失败: %v", err)
	}
	if err := sp.resumeThread(); err != nil {
		sp.terminateAndClose()
		t.Fatalf("恢复线程失败: %v", err)
	}
	stdoutDone, stderrDone := drainProcPipes(sp)
	ctl := newJobControl()
	ctl.requestCancel()
	outcome := s.waitWindowsProcess(ctl.ctx, sp, stdoutDone, stderrDone)
	select {
	case <-killEntered:
	default:
		t.Fatal("取消瞬间进程应仍存活并进入终止路径")
	}
	if found == nil {
		t.Fatal("终止路径应通过 os.FindProcess 取得进程句柄")
	}
	misreported := outcome.killErr != nil && !errors.Is(outcome.killErr, os.ErrProcessDone)
	t.Logf("终止调用报错但进程已退出: pid=%d killErr=%v misreported=%v exited=%v waitErr=%v", sp.pid, outcome.killErr, misreported, outcome.exited, outcome.waitErr)
	if !errors.Is(outcome.killErr, os.ErrProcessDone) {
		t.Fatalf("终止调用报错但进程已退出，killErr 应归一为 os.ErrProcessDone，实际 %v", outcome.killErr)
	}
	if misreported {
		t.Fatalf("自然退出不得误报终止失败: %v", outcome.killErr)
	}
	if !outcome.exited {
		t.Fatal("进程已退出，exited 应为 true")
	}
	var ee interface{ ExitCode() int }
	if !errors.As(outcome.waitErr, &ee) || ee.ExitCode() != 5 {
		t.Fatalf("应按真实退出码 5 记账，实际 waitErr=%v", outcome.waitErr)
	}
	ctl.recordRun(errors.Is(ctl.ctx.Err(), context.Canceled), outcome.exited, outcome.killErr)
	if confirmed, unconfirmed := ctl.cancelState(); confirmed || unconfirmed {
		t.Fatalf("自然退出不算被取消，也不应 unconfirmed: confirmed=%v unconfirmed=%v", confirmed, unconfirmed)
	}
	if code := storedExitCode(t, dbPath, sp.baselineID); code != 5 {
		t.Fatalf("L2 读数应按真实退出码 5 记账，实际 %d", code)
	}
	h, openErr := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, sp.pid)
	if openErr == nil {
		_ = windows.CloseHandle(h)
		t.Fatalf("终止探针的句柄应已释放，不应仍能按 PID %d 打开已退出进程", sp.pid)
	}
	if !errors.Is(openErr, windows.ERROR_INVALID_PARAMETER) {
		t.Fatalf("终止探针的句柄应已释放（期望 ERROR_INVALID_PARAMETER=87），实际 %v", openErr)
	}
	runtime.KeepAlive(found)
}
