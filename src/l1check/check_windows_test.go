//go:build windows

package l1check

import (
	"os"
	"os/exec"
	"syscall"
	"testing"
	"time"
	"unsafe"
)

const helperEnv = "L1CHECK_TEST_HELPER"

func TestMain(m *testing.M) {
	switch os.Getenv(helperEnv) {
	case "":
		os.Exit(m.Run())
	case "exit7":
		os.Exit(7)
	case "exit259":
		os.Exit(259)
	case "sleeper":
		time.Sleep(90 * time.Second)
		os.Exit(259)
	default:
		os.Exit(125)
	}
}

type helperProc struct {
	t      *testing.T
	cmd    *exec.Cmd
	pid    uint32
	waited bool
}

func startHelper(t *testing.T, mode string) *helperProc {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("定位测试进程可执行文件失败: %v", err)
	}
	cmd := exec.Command(exe)
	cmd.Env = append(os.Environ(), helperEnv+"="+mode)
	if err := cmd.Start(); err != nil {
		t.Fatalf("启动真实子进程 helper=%s 失败: %v", mode, err)
	}
	p := &helperProc{t: t, cmd: cmd, pid: uint32(cmd.Process.Pid)}
	t.Cleanup(func() {
		if !p.waited {
			_ = p.cmd.Process.Kill()
			_ = p.cmd.Wait()
			p.waited = true
		}
	})
	return p
}

func (p *helperProc) wait() {
	p.t.Helper()
	if p.waited {
		return
	}
	p.waited = true
	if err := p.cmd.Wait(); err != nil {
		if _, ok := err.(*exec.ExitError); !ok {
			p.t.Fatalf("等待真实子进程 pid=%d 失败: %v", p.pid, err)
		}
	}
}

type probeHandle struct {
	t      *testing.T
	h      uintptr
	closed bool
}

func openProbe(t *testing.T, pid uint32) *probeHandle {
	t.Helper()
	h, lastErr := realKernel{}.OpenProcess(processQueryAccess, false, pid)
	if h == 0 {
		t.Fatalf("测试探针 OpenProcess(0x101000, pid=%d) 失败 lastError=%d", pid, lastErr)
	}
	p := &probeHandle{t: t, h: h}
	t.Cleanup(func() { p.close() })
	return p
}

func (p *probeHandle) close() {
	if p == nil || p.closed {
		return
	}
	realKernel{}.CloseHandle(p.h)
	p.closed = true
}

func probeTimes(t *testing.T, h uintptr) (uint64, uint64) {
	t.Helper()
	creation, exit, ok, lastErr := realKernel{}.GetProcessTimes(h)
	if !ok {
		t.Fatalf("测试探针 GetProcessTimes 失败 lastError=%d", lastErr)
	}
	return creation, exit
}

var procTestGetExitCodeProcess = syscall.NewLazyDLL("kernel32.dll").NewProc("GetExitCodeProcess")

func probeExitCode(t *testing.T, h uintptr) uint32 {
	t.Helper()
	var code uint32
	r1, _, e := procTestGetExitCodeProcess.Call(h, uintptr(unsafe.Pointer(&code)))
	if r1 == 0 {
		t.Fatalf("测试探针 GetExitCodeProcess 失败: %v", e)
	}
	return code
}

var procTestGetProcessHandleCount = syscall.NewLazyDLL("kernel32.dll").NewProc("GetProcessHandleCount")

func currentHandleCount(t *testing.T) uint32 {
	t.Helper()
	var count uint32
	r1, _, e := procTestGetProcessHandleCount.Call(^uintptr(0), uintptr(unsafe.Pointer(&count)))
	if r1 == 0 {
		t.Fatalf("测试探针 GetProcessHandleCount 失败: %v", e)
	}
	return count
}

func waitSignaledProbe(t *testing.T, h uintptr, timeout time.Duration) {
	t.Helper()
	wait, lastErr := realKernel{}.WaitForSingleObject(h, uint32(timeout/time.Millisecond))
	if wait != waitObject0 {
		t.Fatalf("测试探针等待真实进程 signaled 失败: wait=0x%x lastError=%d", wait, lastErr)
	}
}

func TestWindowsRealExitedClosedNotPresentNow(t *testing.T) {
	p := startHelper(t, "exit7")
	probe := openProbe(t, p.pid)
	creation, _ := probeTimes(t, probe.h)
	waitSignaledProbe(t, probe.h, 10*time.Second)
	exitCode := probeExitCode(t, probe.h)
	_, exitRaw := probeTimes(t, probe.h)
	if exitCode != 7 || exitRaw == 0 {
		t.Fatalf("真实进程应已退出且最终码为 7: exitCode=%d exitRaw=%#x", exitCode, exitRaw)
	}
	t.Logf("E04 真实进程已退出(probe): pid=%d creation_raw=%s probe_exit_code=%d probe_exit_time_raw=%s", p.pid, FiletimeRaw(creation), exitCode, FiletimeRaw(exitRaw))

	probe.close()
	p.wait()

	raw := realKernel{}
	started := time.Now()
	attempts := 0
	var lastErr uint32
	for {
		attempts++
		h, errCode := raw.OpenProcess(processQueryAccess, false, p.pid)
		lastErr = errCode
		if h != 0 {
			raw.CloseHandle(h)
		} else if errCode == 87 {
			break
		}
		if time.Since(started) > 10*time.Second {
			t.Fatalf("退出且全部句柄关闭后 OpenProcess 未返回 87: lastError=%d attempts=%d", lastErr, attempts)
		}
		time.Sleep(10 * time.Millisecond)
	}
	elapsed := time.Since(started)

	base := storedFixtureBaseline(t, Baseline{BaselineID: "e04-real", PID: p.pid, CreationFiletimeRaw: creation, JobMemberRecorded: true})
	res := Query(base)
	t.Logf("E04 全部句柄关闭后原始 OpenProcess(0x101000) lastError=%d 轮询=%d 耗时=%s; 经只读库取基线(id=%s)再 Query => conclusion=%s open_last_error_raw=%d baseline_creation_raw=%s same_account_windows_precondition=%v",
		lastErr, attempts, elapsed, base.BaselineID, res.Conclusion, res.OpenLastErrorRaw, res.BaselineCreationFiletimeRaw, res.SameAccountWindowsPrecondition)
	if res.Conclusion != ConclusionNotPresentNow || res.OpenLastErrorRaw != 87 {
		t.Fatalf("E04 期望 not_present_now/87，实际 %+v", res)
	}
	if !res.SameAccountWindowsPrecondition || res.BaselineCreationFiletimeRaw != FiletimeRaw(creation) {
		t.Fatalf("E04 基线位型或前置标记不符: %+v", res)
	}
	if res.ObservedCreationFiletimeRaw != 0 || res.ObservedExitTimeFiletimeRaw != 0 || res.TimesLastErrorRaw != 0 || res.WaitRaw != 0 || res.WaitLastErrorRaw != 0 {
		t.Fatalf("E04 OpenProcess 失败时不应有后续观测: %+v", res)
	}

	hNoBase, leNoBase := raw.OpenProcess(processQueryAccess, false, p.pid)
	if hNoBase != 0 {
		raw.CloseHandle(hNoBase)
		t.Fatal("无基线对照时该 PID 应仍返回 87")
	}
	noBase := Query(nil)
	invalidBase := Query(&Baseline{BaselineID: "e04-invalid-creation", PID: p.pid, CreationFiletimeRaw: 0, JobMemberRecorded: true})
	t.Logf("E04 同一真实错误码无基线: raw_OpenProcess_lastError=%d; Query(nil) => conclusion=%s same_account_windows_precondition=%v; Query(creation=0 非法基线) => conclusion=%s same_account_windows_precondition=%v",
		leNoBase, noBase.Conclusion, noBase.SameAccountWindowsPrecondition, invalidBase.Conclusion, invalidBase.SameAccountWindowsPrecondition)
	if leNoBase != 87 {
		t.Fatalf("无基线对照应观察到同一错误 87，实际 %d", leNoBase)
	}
	if noBase.Conclusion != ConclusionUnknownNoBaseline || invalidBase.Conclusion != ConclusionUnknownNoBaseline {
		t.Fatalf("无基线/非法基线不得判死: noBase=%s invalidBase=%s", noBase.Conclusion, invalidBase.Conclusion)
	}
	if noBase.SameAccountWindowsPrecondition || invalidBase.SameAccountWindowsPrecondition {
		t.Fatal("无基线时同账号 Windows 前置标记应为 false")
	}
}

func TestWindowsRealExitedReopenableAndAlive(t *testing.T) {
	dead := startHelper(t, "exit7")
	deadProbe := openProbe(t, dead.pid)
	deadCreation, _ := probeTimes(t, deadProbe.h)
	waitSignaledProbe(t, deadProbe.h, 10*time.Second)
	deadExitCode := probeExitCode(t, deadProbe.h)
	_, deadExitRaw := probeTimes(t, deadProbe.h)
	if deadExitCode != 7 || deadExitRaw == 0 {
		t.Fatalf("真实进程应已退出且最终码为 7: code=%d exitRaw=%#x", deadExitCode, deadExitRaw)
	}
	deadBase := storedFixtureBaseline(t, Baseline{BaselineID: "e06-dead-reopenable", PID: dead.pid, CreationFiletimeRaw: deadCreation, JobMemberRecorded: true})
	deadRes := Query(deadBase)
	t.Logf("E06 已退出但句柄可重开(测试探针与 os/exec 原句柄仍持有): pid=%d creation_raw=%s probe_exit_code=%d observed_creation_raw=%s observed_exit_time_raw=%s wait_raw=0x%x wait_last_error_raw=%d conclusion=%s",
		dead.pid, FiletimeRaw(deadCreation), deadExitCode, deadRes.ObservedCreationFiletimeRaw, deadRes.ObservedExitTimeFiletimeRaw, deadRes.WaitRaw, deadRes.WaitLastErrorRaw, deadRes.Conclusion)
	if deadRes.Conclusion != ConclusionOriginalExitedAtQuery {
		t.Fatalf("E06 已退出但可重开应得 original_exited_at_query，实际 %+v", deadRes)
	}
	if deadRes.OpenLastErrorRaw != 0 || deadRes.TimesLastErrorRaw != 0 {
		t.Fatalf("E06 已退出但可重开应成功打开并读时间: %+v", deadRes)
	}
	if deadRes.ObservedCreationFiletimeRaw != FiletimeRaw(deadCreation) || deadRes.ObservedExitTimeFiletimeRaw != FiletimeRaw(deadExitRaw) {
		t.Fatalf("E06 观测位型不符: %+v", deadRes)
	}
	if deadRes.WaitRaw != waitObject0 || deadRes.WaitLastErrorRaw != 0 {
		t.Fatalf("E06 已退出应 signaled: %+v", deadRes)
	}
	if !deadRes.SameAccountWindowsPrecondition || deadRes.BaselineCreationFiletimeRaw != FiletimeRaw(deadCreation) {
		t.Fatalf("E06 前置标记或基线位型不符: %+v", deadRes)
	}
	deadProbe.close()
	dead.wait()

	alive := startHelper(t, "sleeper")
	aliveProbe := openProbe(t, alive.pid)
	aliveCreation, aliveExitBefore := probeTimes(t, aliveProbe.h)
	if aliveExitBefore != 0 {
		t.Fatalf("存活 sleeper 的 ExitTime 应为 0，实际 %s", FiletimeRaw(aliveExitBefore))
	}
	aliveBase := storedFixtureBaseline(t, Baseline{BaselineID: "e06-alive", PID: alive.pid, CreationFiletimeRaw: aliveCreation, JobMemberRecorded: true})
	aliveRes := Query(aliveBase)
	t.Logf("E06 真存活: pid=%d creation_raw=%s observed_creation_raw=%s observed_exit_time_raw=%s wait_raw=0x%x wait_last_error_raw=%d conclusion=%s",
		alive.pid, FiletimeRaw(aliveCreation), aliveRes.ObservedCreationFiletimeRaw, aliveRes.ObservedExitTimeFiletimeRaw, aliveRes.WaitRaw, aliveRes.WaitLastErrorRaw, aliveRes.Conclusion)
	if aliveRes.Conclusion != ConclusionOriginalAliveAtQuery {
		t.Fatalf("E06 真存活应得 original_alive_at_query，实际 %+v", aliveRes)
	}
	if aliveRes.OpenLastErrorRaw != 0 || aliveRes.TimesLastErrorRaw != 0 || aliveRes.WaitLastErrorRaw != 0 {
		t.Fatalf("E06 真存活原始码异常: %+v", aliveRes)
	}
	if aliveRes.ObservedCreationFiletimeRaw != FiletimeRaw(aliveCreation) || aliveRes.ObservedExitTimeFiletimeRaw != 0 || aliveRes.WaitRaw != waitTimeout {
		t.Fatalf("E06 真存活观测不符: %+v", aliveRes)
	}
	if !aliveRes.SameAccountWindowsPrecondition || aliveRes.BaselineCreationFiletimeRaw != FiletimeRaw(aliveCreation) {
		t.Fatalf("E06 前置标记或基线位型不符: %+v", aliveRes)
	}
	handlesBefore := currentHandleCount(t)
	const queryRounds = 128
	for i := 0; i < queryRounds; i++ {
		if rr := Query(aliveBase); rr.Conclusion != ConclusionOriginalAliveAtQuery {
			t.Fatalf("E06 连续查询第 %d 次结论异常: %+v", i+1, rr)
		}
	}
	handlesAfter := currentHandleCount(t)
	t.Logf("E06 句柄关闭核对: 连续 Query %d 次，本进程句柄数 %d -> %d", queryRounds, handlesBefore, handlesAfter)
	if handlesAfter > handlesBefore+8 {
		t.Fatalf("E06 连续 Query 后句柄数增长过多，疑有句柄未关闭: before=%d after=%d rounds=%d", handlesBefore, handlesAfter, queryRounds)
	}
	if code := probeExitCode(t, aliveProbe.h); code != 259 {
		t.Fatalf("E06 查询后 sleeper 应仍存活（探针退出码 259），实际 %d", code)
	}
	aliveProbe.close()
}

func TestWindowsRealWrongCreationBitsNotOriginal(t *testing.T) {
	p := startHelper(t, "sleeper")
	probe := openProbe(t, p.pid)
	creation, exitBefore := probeTimes(t, probe.h)
	if creation == 0 || exitBefore != 0 {
		t.Fatalf("存活 sleeper 的原始时间读数异常: creation=%#x exit=%#x", creation, exitBefore)
	}
	wrong := creation ^ 1
	base := storedFixtureBaseline(t, Baseline{BaselineID: "e07-wrong-bits", PID: p.pid, CreationFiletimeRaw: wrong, JobMemberRecorded: true})
	res := Query(base)
	t.Logf("E07 活 PID 配错基线位型: pid=%d real_creation_raw=%s baseline_creation_raw=%s xor=%s observed_creation_raw=%s observed_exit_time_raw=%s conclusion=%s",
		p.pid, FiletimeRaw(creation), FiletimeRaw(wrong), FiletimeRaw(creation^wrong), res.ObservedCreationFiletimeRaw, res.ObservedExitTimeFiletimeRaw, res.Conclusion)
	if res.Conclusion != ConclusionNotOriginalProcessNow {
		t.Fatalf("E07 CreationTime 位型不同应得 not_original_process_now，实际 %+v", res)
	}
	if res.BaselineCreationFiletimeRaw != FiletimeRaw(wrong) || res.ObservedCreationFiletimeRaw != FiletimeRaw(creation) {
		t.Fatalf("E07 基线/观测位型不符: %+v", res)
	}
	if res.ObservedExitTimeFiletimeRaw != 0 || res.OpenLastErrorRaw != 0 || res.TimesLastErrorRaw != 0 || res.WaitRaw != 0 || res.WaitLastErrorRaw != 0 {
		t.Fatalf("E07 不应把其它读数算到原进程: %+v", res)
	}
	if !res.SameAccountWindowsPrecondition {
		t.Fatal("E07 同账号 Windows 前置标记应为 true")
	}
	if code := probeExitCode(t, probe.h); code != 259 {
		t.Fatalf("E07 查询后原进程应仍存活，实际探针退出码 %d", code)
	}
	wait, _ := realKernel{}.WaitForSingleObject(probe.h, 0)
	if wait != waitTimeout {
		t.Fatalf("E07 查询后原进程应仍 wait_timeout，实际 wait=0x%x", wait)
	}
	probe.close()
}

func TestWindowsRealExit259VsAlive259(t *testing.T) {
	dead := startHelper(t, "exit259")
	deadProbe := openProbe(t, dead.pid)
	deadCreation, _ := probeTimes(t, deadProbe.h)
	waitSignaledProbe(t, deadProbe.h, 10*time.Second)
	deadCode := probeExitCode(t, deadProbe.h)
	_, deadExitRaw := probeTimes(t, deadProbe.h)
	if deadCode != 259 || deadExitRaw == 0 {
		t.Fatalf("真实 exit 259 进程应 signaled 且最终码 259: code=%d exitRaw=%#x", deadCode, deadExitRaw)
	}
	deadBase := storedFixtureBaseline(t, Baseline{BaselineID: "e08-dead-259", PID: dead.pid, CreationFiletimeRaw: deadCreation, JobMemberRecorded: true})
	deadRes := Query(deadBase)
	t.Logf("E08 已死且真实退出码 259(句柄可重开): pid=%d probe_GetExitCodeProcess=%d probe_exit_time_raw=%s observed_exit_time_raw=%s wait_raw=0x%x wait_last_error_raw=%d conclusion=%s",
		dead.pid, deadCode, FiletimeRaw(deadExitRaw), deadRes.ObservedExitTimeFiletimeRaw, deadRes.WaitRaw, deadRes.WaitLastErrorRaw, deadRes.Conclusion)
	if deadRes.Conclusion != ConclusionOriginalExitedAtQuery || deadRes.WaitRaw != waitObject0 || deadRes.ObservedExitTimeFiletimeRaw == 0 || deadRes.ObservedExitTimeFiletimeRaw != FiletimeRaw(deadExitRaw) {
		t.Fatalf("E08 已退出 259 应得 original_exited_at_query（signaled、ExitTime 非零），实际 %+v", deadRes)
	}
	if deadRes.ObservedCreationFiletimeRaw != FiletimeRaw(deadCreation) || !deadRes.SameAccountWindowsPrecondition {
		t.Fatalf("E08 已退出 259 观测不符: %+v", deadRes)
	}
	deadProbe.close()
	dead.wait()

	alive := startHelper(t, "sleeper")
	aliveProbe := openProbe(t, alive.pid)
	aliveCreation, _ := probeTimes(t, aliveProbe.h)
	aliveCode := probeExitCode(t, aliveProbe.h)
	aliveWait, aliveWaitErr := realKernel{}.WaitForSingleObject(aliveProbe.h, 0)
	aliveBase := storedFixtureBaseline(t, Baseline{BaselineID: "e08-alive-259", PID: alive.pid, CreationFiletimeRaw: aliveCreation, JobMemberRecorded: true})
	aliveRes := Query(aliveBase)
	t.Logf("E08 存活且 GetExitCodeProcess=259(将来也以 259 退出): pid=%d probe_GetExitCodeProcess=%d probe_wait_raw=0x%x probe_wait_last_error_raw=%d observed_exit_time_raw=%s wait_raw=0x%x wait_last_error_raw=%d conclusion=%s",
		alive.pid, aliveCode, aliveWait, aliveWaitErr, aliveRes.ObservedExitTimeFiletimeRaw, aliveRes.WaitRaw, aliveRes.WaitLastErrorRaw, aliveRes.Conclusion)
	if aliveCode != 259 || aliveWait != waitTimeout {
		t.Fatalf("存活样本探针应同时呈现 259 与 WAIT_TIMEOUT: code=%d wait=0x%x", aliveCode, aliveWait)
	}
	if aliveRes.Conclusion != ConclusionOriginalAliveAtQuery || aliveRes.WaitRaw != waitTimeout || aliveRes.WaitLastErrorRaw != 0 || aliveRes.ObservedExitTimeFiletimeRaw != 0 {
		t.Fatalf("E08 存活 259 应得 original_alive_at_query（ExitTime 零、WAIT_TIMEOUT），实际 %+v", aliveRes)
	}
	if aliveRes.ObservedCreationFiletimeRaw != FiletimeRaw(aliveCreation) || !aliveRes.SameAccountWindowsPrecondition {
		t.Fatalf("E08 存活 259 观测不符: %+v", aliveRes)
	}
	if deadCode == aliveCode && deadRes.Conclusion == aliveRes.Conclusion {
		t.Fatal("E08 两样本 GetExitCodeProcess 同为 259 时 L1 结论必须相反")
	}
	if code := probeExitCode(t, aliveProbe.h); code != 259 {
		t.Fatalf("E08 查询后存活进程应仍存活: %d", code)
	}
	aliveProbe.close()
}

func TestPOSIXQueryUnsupportedNoGuarantee(t *testing.T) {
	t.Skip("不适用：POSIX 专属的无保证路径；本机为 Windows")
}
