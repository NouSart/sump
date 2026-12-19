//go:build windows

package server

import (
	"database/sql"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
	_ "modernc.org/sqlite"
)

func testBash(t *testing.T) string {
	t.Helper()
	for _, p := range []string{`C:\Program Files\Git\bin\bash.exe`, `C:\Program Files (x86)\Git\bin\bash.exe`} {
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	if p, err := exec.LookPath("bash"); err == nil {
		return p
	}
	t.Skip("找不到 Git Bash，跳过 Windows 真实进程用例")
	return ""
}

func openShellDBTCP(t *testing.T, path string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+filepath.ToSlash(path)+"?mode=ro&_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatalf("只读打开 shell 库失败: %v", err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func queryJobLimitFlags(t *testing.T, job windows.Handle) uint32 {
	t.Helper()
	var info windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
	var retLen uint32
	if err := windows.QueryInformationJobObject(job, windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info)), &retLen); err != nil {
		t.Fatalf("查询作业限制失败: %v", err)
	}
	return info.BasicLimitInformation.LimitFlags
}

func waitFileExists(t *testing.T, path string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(path); err == nil {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("等待文件出现超时: %s", path)
}

func childProcessesOf(ppid uint32) map[uint32]string {
	out := map[uint32]string{}
	snap, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return out
	}
	defer func() { _ = windows.CloseHandle(snap) }()
	var entry windows.ProcessEntry32
	entry.Size = uint32(unsafe.Sizeof(entry))
	for err = windows.Process32First(snap, &entry); err == nil; err = windows.Process32Next(snap, &entry) {
		if entry.ParentProcessID == ppid {
			out[entry.ProcessID] = windows.UTF16ToString(entry.ExeFile[:])
		}
	}
	return out
}

func TestWindowsSpawnBaselineCommittedWhileSuspended(t *testing.T) {
	bash := testBash(t)
	dbPath := filepath.Join(t.TempDir(), "data", "shell.db")
	workDir := t.TempDir()
	s := New(Config{Name: "shell", Root: workDir, DBPath: dbPath}, log.New(io.Discard, "", 0))
	t.Cleanup(s.Shutdown)

	marker := filepath.Join(workDir, "resume-marker.txt")
	command := fmt.Sprintf("printf resumed > '%s'", filepath.ToSlash(marker))
	j := &job{item: "job-e01-suspended", trace: "work-e01", callID: "call-e01", command: command, workDir: workDir}
	sp, err := s.prepareSuspendedCommand(j, bash, []string{"-c", command})
	if err != nil {
		t.Fatalf("挂起创建并提交基线失败: %v", err)
	}
	if sp.pid == 0 {
		t.Fatal("应得到真实 Windows PID")
	}

	if got := queryJobLimitFlags(t, s.plat.parentJob); got&windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE == 0 {
		t.Fatalf("父作业应带 KILL_ON_JOB_CLOSE，实际 limit_flags=0x%x", got)
	}
	if got := queryJobLimitFlags(t, sp.job); got != 0 {
		t.Fatalf("子作业不应带终止限制标志，实际 limit_flags=0x%x", got)
	}
	inChild, err := isProcessInJob(sp.process, sp.job)
	if err != nil || !inChild {
		t.Fatalf("恢复前挂起进程应在子作业内: in_child=%v err=%v", inChild, err)
	}
	inParent, err := isProcessInJob(sp.process, s.plat.parentJob)
	if err != nil || !inParent {
		t.Fatalf("恢复前挂起进程应在父作业内: in_parent=%v err=%v", inParent, err)
	}

	db := openShellDBTCP(t, dbPath)
	var baselineID, work, callID, jobID, inst, captured string
	var pid, rawSigned int64
	var member int
	err = db.QueryRow(`SELECT baseline_id, work, call_id, job_id, shell_instance_id, pid,
		creation_filetime_raw, captured_at, job_member_recorded FROM spawn_baselines WHERE job_id = ?`, j.item).
		Scan(&baselineID, &work, &callID, &jobID, &inst, &pid, &rawSigned, &captured, &member)
	if err != nil {
		t.Fatalf("恢复线程前应能从 shell 库读到已提交基线: %v", err)
	}
	if baselineID != sp.baselineID || int64(sp.pid) != pid || work != j.trace || callID != j.callID || jobID != j.item ||
		inst != s.shellInstanceID || member != 1 || captured == "" {
		t.Fatalf("基线字段不符: id=%s pid=%d work=%s call=%s job=%s inst=%s member=%d captured=%s",
			baselineID, pid, work, callID, jobID, inst, member, captured)
	}

	proc, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION|windows.SYNCHRONIZE, false, sp.pid)
	if err != nil {
		t.Fatalf("打开挂起进程失败: %v", err)
	}
	var creation, exitTime, kernelTime, userTime windows.Filetime
	if err := windows.GetProcessTimes(proc, &creation, &exitTime, &kernelTime, &userTime); err != nil {
		_ = windows.CloseHandle(proc)
		t.Fatalf("读取挂起进程时间失败: %v", err)
	}
	ev, err := windows.WaitForSingleObject(proc, 0)
	if err != nil || ev != uint32(windows.WAIT_TIMEOUT) {
		_ = windows.CloseHandle(proc)
		t.Fatalf("恢复前线程应仍挂起（WAIT_TIMEOUT），实际 wait=0x%x err=%v", ev, err)
	}
	var code uint32
	if err := windows.GetExitCodeProcess(proc, &code); err != nil || code != 259 {
		_ = windows.CloseHandle(proc)
		t.Fatalf("挂起进程 GetExitCodeProcess 应为 STILL_ACTIVE=259，实际 code=%d err=%v", code, err)
	}
	_ = windows.CloseHandle(proc)
	rawBits := uint64(rawSigned)
	if rawBits != filetimeBits(creation) {
		t.Fatalf("库中 Creation FILETIME 与内核原始位型不符: db=0x%016x kernel=0x%016x", rawBits, filetimeBits(creation))
	}

	time.Sleep(300 * time.Millisecond)
	if _, statErr := os.Stat(marker); !os.IsNotExist(statErr) {
		t.Fatalf("恢复线程前命令不应执行（marker 已存在 statErr=%v）", statErr)
	}
	t.Logf("E01 提交在恢复前可见: baseline_id=%s pid=%d creation_raw(int64)=%d bits=0x%016x kernel_bits=0x%016x job_member_recorded=%d; 挂起状态 wait=0x%x exitcode=%d marker_absent=true",
		baselineID, pid, rawSigned, rawBits, filetimeBits(creation), member, ev, code)

	if err := sp.resumeThread(); err != nil {
		sp.terminateAndClose()
		t.Fatalf("恢复线程失败: %v", err)
	}
	waitFileExists(t, marker, 5*time.Second)
	ev, err = windows.WaitForSingleObject(sp.process, 5000)
	if err != nil || ev != windows.WAIT_OBJECT_0 {
		sp.terminateAndClose()
		t.Fatalf("恢复后命令应退出并 signaled: wait=0x%x err=%v", ev, err)
	}
	sp.terminateAndClose()
}

func TestWindowsSpawnNotResumedWhenBaselineCommitFails(t *testing.T) {
	bash := testBash(t)
	dbPath := filepath.Join(t.TempDir(), "data", "shell.db")
	workDir := t.TempDir()
	s := New(Config{Name: "shell", Root: workDir, DBPath: dbPath}, log.New(io.Discard, "", 0))
	t.Cleanup(s.Shutdown)
	if err := s.ensurePlatform(); err != nil {
		t.Fatalf("初始化 shell 平台失败: %v", err)
	}
	if s.store == nil {
		t.Fatal("初始化后 store 不应为空")
	}
	if err := s.store.Close(); err != nil {
		t.Fatalf("关闭 store 失败: %v", err)
	}

	marker := filepath.Join(workDir, "must-not-run.txt")
	command := fmt.Sprintf("printf bad > '%s'", filepath.ToSlash(marker))
	j := &job{item: "job-e01-fail", trace: "work-fail", callID: "call-fail", command: command, workDir: workDir}
	before := childProcessesOf(uint32(os.Getpid()))
	sp, err := s.prepareSuspendedCommand(j, bash, []string{"-c", command})
	if err == nil {
		sp.terminateAndClose()
		t.Fatal("基线未能提交时 prepareSuspendedCommand 必须返回启动失败，不得恢复执行")
	}
	t.Logf("E01 提交失败返回错误（未恢复）: %v", err)
	if sp != nil {
		t.Fatalf("提交失败不应返回可恢复的进程句柄: %+v", sp)
	}
	time.Sleep(300 * time.Millisecond)
	if _, statErr := os.Stat(marker); !os.IsNotExist(statErr) {
		t.Fatalf("未提交基线的命令不得执行（marker 已存在 statErr=%v）", statErr)
	}
	after := childProcessesOf(uint32(os.Getpid()))
	deadline := time.Now().Add(2 * time.Second)
	for {
		var leftovers []uint32
		for pid, exe := range after {
			if _, existed := before[pid]; existed {
				continue
			}
			if _, still := childProcessesOf(uint32(os.Getpid()))[pid]; still {
				leftovers = append(leftovers, pid)
				t.Logf("残留子进程 pid=%d exe=%s", pid, exe)
			}
		}
		if len(leftovers) == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("提交失败后挂起进程未被终止，仍残留子进程: %v", leftovers)
		}
		time.Sleep(50 * time.Millisecond)
		after = childProcessesOf(uint32(os.Getpid()))
	}

	db := openShellDBTCP(t, dbPath)
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM spawn_baselines WHERE job_id = ?`, j.item).Scan(&n); err != nil {
		t.Fatalf("读基线表失败: %v", err)
	}
	if n != 0 {
		t.Fatalf("提交失败不应留下基线行，实际 %d 行", n)
	}
	var readings int
	if err := db.QueryRow(`SELECT COUNT(*) FROM process_readings`).Scan(&readings); err != nil {
		t.Fatalf("读读数表失败: %v", err)
	}
	if readings != 0 {
		t.Fatalf("未启动的命令不应有退出读数，实际 %d 行", readings)
	}
}
