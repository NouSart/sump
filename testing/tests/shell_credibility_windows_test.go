//go:build windows

package tests

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/NouSart/sump/protocol"
	"golang.org/x/sys/windows"
)

const shellCredWaitTimeout = 0x00000102

type winProcSnapshot struct {
	alive       bool
	waitNow     uint32
	exitCode    uint32
	creationRaw uint64
	exitRaw     uint64
}

func filetimeRaw(ft windows.Filetime) uint64 {
	return uint64(ft.HighDateTime)<<32 | uint64(ft.LowDateTime)
}

func winReadProcess(pid int) (winProcSnapshot, error) {
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION|windows.SYNCHRONIZE, false, uint32(pid))
	if err != nil {
		if errors.Is(err, windows.ERROR_INVALID_PARAMETER) {
			return winProcSnapshot{alive: false}, nil
		}
		return winProcSnapshot{}, err
	}
	defer func() { _ = windows.CloseHandle(h) }()
	ev, err := windows.WaitForSingleObject(h, 0)
	if err != nil {
		return winProcSnapshot{}, err
	}
	var code uint32
	if err := windows.GetExitCodeProcess(h, &code); err != nil {
		return winProcSnapshot{}, err
	}
	var creation, exitTime, kernel, user windows.Filetime
	if err := windows.GetProcessTimes(h, &creation, &exitTime, &kernel, &user); err != nil {
		return winProcSnapshot{}, err
	}
	return winProcSnapshot{
		alive:       ev == shellCredWaitTimeout,
		waitNow:     ev,
		exitCode:    code,
		creationRaw: filetimeRaw(creation),
		exitRaw:     filetimeRaw(exitTime),
	}, nil
}

func readPIDFile(t *testing.T, path string, timeout time.Duration) int {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		raw, err := os.ReadFile(path)
		if err == nil {
			s := strings.TrimSpace(string(raw))
			if s != "" {
				n, err := strconv.Atoi(s)
				if err != nil {
					t.Fatalf("PID 文件 %s 内容不是整数: %q", path, s)
				}
				return n
			}
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("等待 PID 文件超时: %s", path)
	return 0
}

func killPIDsForCredCleanup(pids []int) {
	for _, pid := range pids {
		if pid <= 0 {
			continue
		}
		_ = exec.Command("taskkill", "/F", "/T", "/PID", strconv.Itoa(pid)).Run()
	}
}

func TestShellCredibilityE02HardKillTreeAndGit(t *testing.T) {
	bash := m1Bash(t)
	st := startShellCredStack(t, bash)

	workGit := "w-cred-git-" + protocol.NewID()
	resGit, _, dataGit := st.run(t, workGit, "git --version")
	if dataGit.ExitCode != 0 || !strings.Contains(dataGit.Stdout, "git version") {
		t.Fatalf("Job 下直接 git --version 失败: exit=%d stdout=%q stderr=%q error=%q",
			dataGit.ExitCode, dataGit.Stdout, dataGit.Stderr, dataGit.Error)
	}
	t.Logf("E02 git --version exit=0 item=%s stdout=%q", resGit.ItemID, strings.TrimSpace(dataGit.Stdout))

	workBash := "w-cred-bash-" + protocol.NewID()
	resBash, _, dataBash := st.run(t, workBash, "echo BASH_UNDER_JOB_OK; git --version")
	if dataBash.ExitCode != 0 || !strings.Contains(dataBash.Stdout, "BASH_UNDER_JOB_OK") || !strings.Contains(dataBash.Stdout, "git version") {
		t.Fatalf("Job 下 Git Bash 脚本失败: exit=%d stdout=%q stderr=%q error=%q",
			dataBash.ExitCode, dataBash.Stdout, dataBash.Stderr, dataBash.Error)
	}
	t.Logf("E02 Git Bash exit=0 item=%s stdout=%q", resBash.ItemID, strings.TrimSpace(dataBash.Stdout))

	cmdPidPath := filepath.Join(st.root, "cmd.pid")
	childPidPath := filepath.Join(st.root, "child.pid")
	grandPidPath := filepath.Join(st.root, "grandchild.pid")
	sleepPidPath := filepath.Join(st.root, "sleep.pid")
	command := fmt.Sprintf(
		"cat /proc/$$/winpid > '%s'; bash -c 'sleep 120 & p=$!; cat /proc/$p/winpid > \"%s\"; wait' & c=$!; cat /proc/$c/winpid > '%s'; sleep 120 & s=$!; cat /proc/$s/winpid > '%s'; wait",
		filepath.ToSlash(cmdPidPath), filepath.ToSlash(grandPidPath), filepath.ToSlash(childPidPath), filepath.ToSlash(sleepPidPath))
	workTree := "w-cred-tree-" + protocol.NewID()
	callTree := "call-" + protocol.NewID()
	resTree := st.dispatch(t, workTree, callTree, command)

	var pids []int
	t.Cleanup(func() { killPIDsForCredCleanup(pids) })
	for _, path := range []string{cmdPidPath, childPidPath, grandPidPath, sleepPidPath} {
		pids = append(pids, readPIDFile(t, path, 15*time.Second))
	}
	var db *sql.DB
	hookPID := 0
	if _, statErr := os.Stat(st.dbPath); statErr == nil {
		db = openShellDBReadOnly(t, st.dbPath)
		preBase := waitShellBaseline(t, db, resTree.ItemID, 5*time.Second)
		hookPID = int(preBase.PID)
		pids = append(pids, hookPID)
	}
	for _, pid := range pids {
		snap, err := winReadProcess(pid)
		if err != nil {
			t.Fatalf("杀 shell 前读进程 %d 失败: %v", pid, err)
		}
		if !snap.alive {
			t.Fatalf("杀 shell 前后代进程 %d 已不在（应仍存活等待）：%+v", pid, snap)
		}
	}
	t.Logf("E02 杀 shell 前已记录后代全部存活: pids=%v（含直接子进程 hook_pid=%d）item=%s", pids, hookPID, resTree.ItemID)

	if err := st.shellCmd.Process.Kill(); err != nil {
		t.Fatalf("硬杀 shell 失败: %v", err)
	}
	start := time.Now()
	deadline := start.Add(10 * time.Second)
	for {
		var alive []int
		for _, pid := range pids {
			snap, err := winReadProcess(pid)
			if err != nil {
				t.Fatalf("硬杀 shell 后读进程 %d 失败: %v", pid, err)
			}
			if snap.alive {
				alive = append(alive, pid)
			}
		}
		if len(alive) == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("硬杀 shell 10s 内仍存活的后代 %v（旧基线行为：命令与子孙变为孤儿）", alive)
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Logf("E02 硬杀 shell 后已记录后代全部消失: pids=%v 耗时=%v", pids, time.Since(start))

	if db == nil {
		db = openShellDBReadOnly(t, st.dbPath)
	}
	base := waitShellBaseline(t, db, resTree.ItemID, 5*time.Second)
	if base.JobMemberRecorded != 1 {
		t.Fatalf("job_member_recorded 应为 1，实际 %d（baseline=%+v）", base.JobMemberRecorded, base)
	}
	if base.Work != workTree || base.CallID != callTree {
		t.Fatalf("基线 work/call_id 不符: work=%q call_id=%q（期望 %q / %q）", base.Work, base.CallID, workTree, callTree)
	}
	if hookPID != 0 && base.PID != int64(hookPID) {
		t.Fatalf("杀 shell 前读到的基线 pid=%d 与杀后 %d 不一致", hookPID, base.PID)
	}
	if base.PID <= 0 {
		t.Fatalf("基线 pid 无效: %d", base.PID)
	}
	if base.ShellInstanceID == "" {
		t.Fatal("基线 shell_instance_id 为空")
	}
	readings, err := queryShellReadings(db, base.BaselineID)
	if err != nil {
		t.Fatalf("读 process_readings 失败: %v", err)
	}
	if len(readings) != 0 {
		t.Fatalf("shell 在读取前被硬杀，不应有 process_readings（不补造读数），实际: %+v", readings)
	}
	t.Logf("E02 基线可读: baseline_id=%s hook_pid=%d bash_winpid=%d creation_raw=0x%016x job_member_recorded=%d readings=0",
		base.BaselineID, base.PID, pids[0], base.CreationRawBits, base.JobMemberRecorded)

	baseGit := waitShellBaseline(t, db, resGit.ItemID, 5*time.Second)
	rGit := waitShellReading(t, db, baseGit.BaselineID, 5*time.Second)
	if rGit.ExitCode != 0 || rGit.ExitTimeRawBits == 0 {
		t.Fatalf("git 命令的 L2 读数不符: %+v", rGit)
	}
	baseBash := waitShellBaseline(t, db, resBash.ItemID, 5*time.Second)
	rBash := waitShellReading(t, db, baseBash.BaselineID, 5*time.Second)
	if rBash.ExitCode != 0 || rBash.ExitTimeRawBits == 0 {
		t.Fatalf("Git Bash 命令的 L2 读数不符: %+v", rBash)
	}
	t.Logf("E02 git/Git Bash 读数: git exit_code=%d exit_time_raw=0x%016x; bash exit_code=%d exit_time_raw=0x%016x",
		rGit.ExitCode, rGit.ExitTimeRawBits, rBash.ExitCode, rBash.ExitTimeRawBits)
}

func TestShellCredibilityE01E03E09BaselineReadingsAndBits(t *testing.T) {
	psExe, err := exec.LookPath("powershell.exe")
	if err != nil {
		t.Fatalf("找不到 powershell.exe: %v", err)
	}
	st := startShellCredStack(t, psExe)
	db := openShellDBReadOnly(t, st.dbPath)

	work := "w-cred-alive-" + protocol.NewID()
	callID := "call-" + protocol.NewID()
	res := st.dispatch(t, work, callID, "Start-Sleep -Seconds 4")
	base := waitShellBaseline(t, db, res.ItemID, 15*time.Second)
	if base.Work != work || base.CallID != callID {
		t.Fatalf("E01 基线 work/call_id 不符: work=%q call_id=%q（期望 %q / %q）", base.Work, base.CallID, work, callID)
	}
	if base.JobMemberRecorded != 1 {
		t.Fatalf("E01 基线 job_member_recorded 应为 1，实际 %d", base.JobMemberRecorded)
	}
	if base.ShellInstanceID == "" || base.CapturedAt == "" || base.BaselineID == "" {
		t.Fatalf("E01 基线标识字段缺失: %+v", base)
	}
	snap, err := winReadProcess(int(base.PID))
	if err != nil {
		t.Fatalf("E01 读活跃进程 %d 失败: %v", base.PID, err)
	}
	if !snap.alive || snap.waitNow != shellCredWaitTimeout || snap.exitCode != 259 || snap.exitRaw != 0 {
		t.Fatalf("E03 存活子进程应为 STILL_ACTIVE(259)/WAIT_TIMEOUT/ExitTime=0，实际 %+v", snap)
	}
	if snap.creationRaw != base.CreationRawBits {
		t.Fatalf("E09 基线 Creation FILETIME 与内核逐位不符: db=0x%016x kernel=0x%016x", base.CreationRawBits, snap.creationRaw)
	}
	var rawSigned int64
	if err := db.QueryRow(`SELECT creation_filetime_raw FROM spawn_baselines WHERE baseline_id = ?`, base.BaselineID).Scan(&rawSigned); err != nil {
		t.Fatalf("E09 直接读取 creation_filetime_raw 失败: %v", err)
	}
	if uint64(rawSigned) != base.CreationRawBits {
		t.Fatalf("E09 int64→uint64 读回不一致: %d -> 0x%016x != 0x%016x", rawSigned, uint64(rawSigned), base.CreationRawBits)
	}
	t.Logf("E01/E09 命令尚在运行时基线已持久化: job_id=%s pid=%d creation_filetime_raw(int64)=%d bits=0x%016x kernel_bits=0x%016x work=%s call_id=%s shell_instance_id=%s",
		base.JobID, base.PID, rawSigned, base.CreationRawBits, snap.creationRaw, base.Work, base.CallID, base.ShellInstanceID)
	t.Logf("E03 存活期内核读数: GetExitCodeProcess=%d WaitForSingleObject(h,0)=0x%x ExitTime_raw=0x%016x", snap.exitCode, snap.waitNow, snap.exitRaw)

	aliveReadings, err := queryShellReadings(db, base.BaselineID)
	if err != nil {
		t.Fatalf("E03 读存活期 process_readings 失败: %v", err)
	}
	if len(aliveReadings) != 0 {
		t.Fatalf("E03 进程仍存活（259 只是 STILL_ACTIVE）时不得写最终读数，实际: %+v", aliveReadings)
	}
	_, data0 := st.waitDone(t, res.ItemID, 30*time.Second)
	if data0.ExitCode != 0 {
		t.Fatalf("存活用例命令退出码应为 0，实际 %d（stderr=%q error=%q）", data0.ExitCode, data0.Stderr, data0.Error)
	}
	r0 := waitShellReading(t, db, base.BaselineID, 10*time.Second)
	if r0.ExitCode != 0 || r0.ExitTimeRawBits == 0 {
		t.Fatalf("E03 正常退出 0 的 L2 读数不符: %+v", r0)
	}
	if r0.ExitTimeRawBits < base.CreationRawBits {
		t.Fatalf("E09 退出 FILETIME(0x%016x) 早于创建 FILETIME(0x%016x)", r0.ExitTimeRawBits, base.CreationRawBits)
	}
	var exitSigned int64
	if err := db.QueryRow(`SELECT exit_time_filetime_raw FROM process_readings WHERE id = ?`, r0.ID).Scan(&exitSigned); err != nil {
		t.Fatalf("E09 直接读取 exit_time_filetime_raw 失败: %v", err)
	}
	if uint64(exitSigned) != r0.ExitTimeRawBits {
		t.Fatalf("E09 exit 时间 int64→uint64 读回不一致: %d -> 0x%016x != 0x%016x", exitSigned, uint64(exitSigned), r0.ExitTimeRawBits)
	}
	t.Logf("E03 exit0 退出后才写 L2: reading_id=%d exit_code=%d exit_time_raw(int64)=%d bits=0x%016x observer=%s captured_at=%s",
		r0.ID, r0.ExitCode, exitSigned, r0.ExitTimeRawBits, r0.Observer, r0.CapturedAt)

	work7 := "w-cred-exit7-" + protocol.NewID()
	call7 := "call-" + protocol.NewID()
	res7 := st.dispatch(t, work7, call7, "exit 7")
	rep7, data7 := st.waitDone(t, res7.ItemID, 30*time.Second)
	if data7.ExitCode != 7 {
		t.Fatalf("report exit_code 应为 7，实际 %d（text=%q）", data7.ExitCode, rep7.Text)
	}
	if !strings.Contains(rep7.Text, "退出码 7") {
		t.Fatalf("退出码 7 的补报文案不符: %q", rep7.Text)
	}
	base7 := waitShellBaseline(t, db, res7.ItemID, 10*time.Second)
	if base7.JobMemberRecorded != 1 {
		t.Fatalf("exit 7 基线 job_member_recorded 应为 1，实际 %d", base7.JobMemberRecorded)
	}
	r7 := waitShellReading(t, db, base7.BaselineID, 10*time.Second)
	if r7.ExitCode != 7 || r7.ExitTimeRawBits == 0 {
		t.Fatalf("E03 退出码 7 的最终 L2 读数不符: %+v", r7)
	}
	t.Logf("E03 exit7: baseline=%s exit_code=%d exit_time_raw=0x%016x", base7.BaselineID, r7.ExitCode, r7.ExitTimeRawBits)

	work259 := "w-cred-exit259-" + protocol.NewID()
	call259 := "call-" + protocol.NewID()
	res259 := st.dispatch(t, work259, call259, "exit 259")
	rep259, data259 := st.waitDone(t, res259.ItemID, 30*time.Second)
	if data259.ExitCode != 259 {
		t.Fatalf("report exit_code 应为 259，实际 %d（text=%q）", data259.ExitCode, rep259.Text)
	}
	base259 := waitShellBaseline(t, db, res259.ItemID, 10*time.Second)
	if base259.JobMemberRecorded != 1 {
		t.Fatalf("exit 259 基线 job_member_recorded 应为 1，实际 %d", base259.JobMemberRecorded)
	}
	r259 := waitShellReading(t, db, base259.BaselineID, 10*time.Second)
	if r259.ExitCode != 259 || r259.ExitTimeRawBits == 0 {
		t.Fatalf("E03 真以 259 退出者的最终 L2 读数不符: %+v", r259)
	}
	t.Logf("E03 exit259: baseline=%s exit_code=%d exit_time_raw=0x%016x 补报文案=%q",
		base259.BaselineID, r259.ExitCode, r259.ExitTimeRawBits, strings.Split(rep259.Text, "\n")[0])
}
