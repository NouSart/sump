//go:build windows

package main

import (
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"
)

const (
	jobObjectBasicProcessIDListInformation = 3
	jobObjectExtendedLimitInformationClass = 9
	jobObjectLimitKillOnJobClose           = 0x00002000

	createSuspended        = 0x00000004
	createNoWindow         = 0x08000000
	createBreakawayFromJob = 0x01000000
	startfUseStdHandles    = 0x00000100
	handleFlagInherit      = 0x00000001

	processTerminate               = 0x0001
	processQueryLimitedInformation = 0x1000
	synchronize                    = 0x00100000

	waitObject0 = 0
	waitTimeout = 258
	waitFailed  = 0xffffffff

	maxJobPIDs         = 256
	terminationTimeout = 10 * time.Second
	toolTimeout        = 15 * time.Second
)

type jobObjectBasicLimitInformation struct {
	PerProcessUserTimeLimit int64
	PerJobUserTimeLimit     int64
	LimitFlags              uint32
	MinimumWorkingSetSize   uintptr
	MaximumWorkingSetSize   uintptr
	ActiveProcessLimit      uint32
	Affinity                uintptr
	PriorityClass           uint32
	SchedulingClass         uint32
}

type ioCounters struct {
	ReadOperationCount  uint64
	WriteOperationCount uint64
	OtherOperationCount uint64
	ReadTransferCount   uint64
	WriteTransferCount  uint64
	OtherTransferCount  uint64
}

type jobObjectExtendedLimitInformation struct {
	BasicLimitInformation jobObjectBasicLimitInformation
	IoInfo                ioCounters
	ProcessMemoryLimit    uintptr
	JobMemoryLimit        uintptr
	PeakProcessMemoryUsed uintptr
	PeakJobMemoryUsed     uintptr
}

type jobProcessIDList struct {
	NumberOfAssignedProcesses uint32
	NumberOfProcessIdsInList  uint32
	ProcessIDList             [maxJobPIDs]uintptr
}

var kernel32 = syscall.NewLazyDLL("kernel32.dll")

var (
	procAssignProcessToJobObject  = kernel32.NewProc("AssignProcessToJobObject")
	procCloseHandle               = kernel32.NewProc("CloseHandle")
	procCreateJobObjectW          = kernel32.NewProc("CreateJobObjectW")
	procCreateProcessW            = kernel32.NewProc("CreateProcessW")
	procGetCurrentProcess         = kernel32.NewProc("GetCurrentProcess")
	procGetExitCodeProcess        = kernel32.NewProc("GetExitCodeProcess")
	procIsProcessInJob            = kernel32.NewProc("IsProcessInJob")
	procOpenProcess               = kernel32.NewProc("OpenProcess")
	procQueryInformationJobObject = kernel32.NewProc("QueryInformationJobObject")
	procResumeThread              = kernel32.NewProc("ResumeThread")
	procSetLastError              = kernel32.NewProc("SetLastError")
	procSetHandleInformation      = kernel32.NewProc("SetHandleInformation")
	procSetInformationJobObject   = kernel32.NewProc("SetInformationJobObject")
	procTerminateProcess          = kernel32.NewProc("TerminateProcess")
	procWaitForSingleObject       = kernel32.NewProc("WaitForSingleObject")
)

func loadAPI() error {
	procs := []struct {
		name string
		proc *syscall.LazyProc
	}{
		{"AssignProcessToJobObject", procAssignProcessToJobObject},
		{"CloseHandle", procCloseHandle},
		{"CreateJobObjectW", procCreateJobObjectW},
		{"CreateProcessW", procCreateProcessW},
		{"GetCurrentProcess", procGetCurrentProcess},
		{"GetExitCodeProcess", procGetExitCodeProcess},
		{"IsProcessInJob", procIsProcessInJob},
		{"OpenProcess", procOpenProcess},
		{"QueryInformationJobObject", procQueryInformationJobObject},
		{"ResumeThread", procResumeThread},
		{"SetLastError", procSetLastError},
		{"SetHandleInformation", procSetHandleInformation},
		{"SetInformationJobObject", procSetInformationJobObject},
		{"TerminateProcess", procTerminateProcess},
		{"WaitForSingleObject", procWaitForSingleObject},
	}
	for _, item := range procs {
		if err := item.proc.Find(); err != nil {
			return fmt.Errorf("kernel32!%s: %w", item.name, err)
		}
	}
	return nil
}

func invoke(proc *syscall.LazyProc, args ...uintptr) (r1, r2 uintptr, code uint32) {
	_, _, _ = procSetLastError.Call(0)
	r1, r2, err := proc.Call(args...)
	if err != nil {
		if errno, ok := err.(syscall.Errno); ok {
			code = uint32(errno)
		}
	}
	return r1, r2, code
}

func lastErrorText(code uint32) string {
	if code == 0 {
		return "0 (ERROR_SUCCESS)"
	}
	names := map[uint32]string{
		5:    "ERROR_ACCESS_DENIED",
		6:    "ERROR_INVALID_HANDLE",
		8:    "ERROR_NOT_ENOUGH_MEMORY",
		87:   "ERROR_INVALID_PARAMETER",
		122:  "ERROR_INSUFFICIENT_BUFFER",
		258:  "WAIT_TIMEOUT",
		1460: "ERROR_TIMEOUT",
	}
	if name, ok := names[code]; ok {
		return fmt.Sprintf("%d (%s)", code, name)
	}
	return fmt.Sprintf("%d (%s)", code, syscall.Errno(code).Error())
}

func yesNo(value bool) string {
	if value {
		return "1"
	}
	return "0"
}

func elapsedMillis(duration time.Duration) float64 {
	return float64(duration.Microseconds()) / 1000
}

type probeLogger struct {
	mu      sync.Mutex
	role    string
	pid     int
	writers []io.Writer
	trace   *os.File
}

func newProbeLogger(role, dir string) *probeLogger {
	logger := &probeLogger{role: role, pid: os.Getpid(), writers: []io.Writer{os.Stdout}}
	trace, err := os.OpenFile(filepath.Join(dir, "trace.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		fmt.Fprintf(os.Stderr, "[%s] 打开 trace.log 失败: %v\n", role, err)
		return logger
	}
	logger.trace = trace
	logger.writers = append(logger.writers, trace)
	return logger
}

func (l *probeLogger) logf(format string, args ...any) {
	line := fmt.Sprintf("%s [%s pid=%d] %s\n", time.Now().UTC().Format("2006-01-02T15:04:05.000Z"), l.role, l.pid, fmt.Sprintf(format, args...))
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, writer := range l.writers {
		if _, err := io.WriteString(writer, line); err != nil && writer != os.Stdout {
			fmt.Fprintf(os.Stderr, "[%s] 写 trace.log 失败: %v\n", l.role, err)
		}
	}
}

func (l *probeLogger) close() {
	if l.trace == nil {
		return
	}
	if err := l.trace.Close(); err != nil {
		l.logf("CLOSE trace.log: FAIL error=%v", err)
	}
}

func appendText(l *probeLogger, path, text string) bool {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		l.logf("FILE_APPEND %s: FAIL error=%v GetLastError=N/A (Go file I/O)", path, err)
		return false
	}
	_, writeErr := file.WriteString(text)
	closeErr := file.Close()
	if writeErr != nil || closeErr != nil {
		l.logf("FILE_APPEND %s: FAIL write_error=%v close_error=%v GetLastError=N/A (Go file I/O)", path, writeErr, closeErr)
		return false
	}
	return true
}

func recordCheck(l *probeLogger, dir, key string, value any) {
	appendText(l, filepath.Join(dir, "checks.txt"), fmt.Sprintf("%s=%v\n", key, value))
}

func readKV(path string) (map[string]string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	values := make(map[string]string)
	for _, rawLine := range strings.Split(string(data), "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" {
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		values[strings.TrimSpace(key)] = strings.TrimSpace(value)
	}
	return values, nil
}

func readPIDLines(path string) ([]uint32, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	seen := make(map[uint32]bool)
	var pids []uint32
	for lineNumber, rawLine := range strings.Split(string(data), "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" {
			continue
		}
		value, err := strconv.ParseUint(line, 10, 32)
		if err != nil || value == 0 {
			return nil, fmt.Errorf("%s 第 %d 行不是有效 PID: %q", path, lineNumber+1, line)
		}
		pid := uint32(value)
		if !seen[pid] {
			seen[pid] = true
			pids = append(pids, pid)
		}
	}
	sort.Slice(pids, func(i, j int) bool { return pids[i] < pids[j] })
	return pids, nil
}

func parseUint32(text string) (uint32, bool) {
	value, err := strconv.ParseUint(strings.TrimSpace(text), 10, 32)
	if err != nil || value == 0 {
		return 0, false
	}
	return uint32(value), true
}

func writeInitialPIDs(path string, holderPID, childPID uint32) error {
	content := fmt.Sprintf("holder_pid=%d\n", holderPID)
	if childPID != 0 {
		content += fmt.Sprintf("child_pid=%d\n", childPID)
	}
	temporary := fmt.Sprintf("%s.%d.tmp", path, os.Getpid())
	if err := os.WriteFile(temporary, []byte(content), 0o644); err != nil {
		return err
	}
	if err := os.Rename(temporary, path); err != nil {
		_ = os.Remove(temporary)
		return err
	}
	return nil
}

func queryJobFlags(l *probeLogger, label string, job uintptr) (uint32, bool) {
	var info jobObjectExtendedLimitInformation
	var returned uint32
	r1, _, code := invoke(procQueryInformationJobObject, job, jobObjectExtendedLimitInformationClass, uintptr(unsafe.Pointer(&info)), unsafe.Sizeof(info), uintptr(unsafe.Pointer(&returned)))
	runtime.KeepAlive(&info)
	if r1 == 0 {
		l.logf("STEP QueryInformationJobObject(%s, ExtendedLimit): FAIL GetLastError=%s", label, lastErrorText(code))
		return 0, false
	}
	flags := info.BasicLimitInformation.LimitFlags
	l.logf("STEP QueryInformationJobObject(%s, ExtendedLimit): OK limit_flags=0x%X returned_bytes=%d struct_bytes=%d GetLastError=%s", label, flags, returned, unsafe.Sizeof(info), lastErrorText(code))
	return flags, true
}

func queryJobPIDs(l *probeLogger, label string, job uintptr) ([]uint32, bool) {
	var list jobProcessIDList
	var returned uint32
	r1, _, code := invoke(procQueryInformationJobObject, job, jobObjectBasicProcessIDListInformation, uintptr(unsafe.Pointer(&list)), unsafe.Sizeof(list), uintptr(unsafe.Pointer(&returned)))
	runtime.KeepAlive(&list)
	if r1 == 0 {
		l.logf("STEP QueryInformationJobObject(%s, BasicProcessIdList): FAIL GetLastError=%s", label, lastErrorText(code))
		return nil, false
	}
	count := int(list.NumberOfProcessIdsInList)
	if count > maxJobPIDs {
		count = maxJobPIDs
	}
	pids := make([]uint32, 0, count)
	for i := 0; i < count; i++ {
		pids = append(pids, uint32(list.ProcessIDList[i]))
	}
	sort.Slice(pids, func(i, j int) bool { return pids[i] < pids[j] })
	l.logf("STEP QueryInformationJobObject(%s, BasicProcessIdList): OK assigned=%d listed=%d pids=%v returned_bytes=%d GetLastError=%s", label, list.NumberOfAssignedProcesses, list.NumberOfProcessIdsInList, pids, returned, lastErrorText(code))
	return pids, true
}

func containsPID(pids []uint32, wanted uint32) bool {
	if wanted == 0 {
		return false
	}
	for _, pid := range pids {
		if pid == wanted {
			return true
		}
	}
	return false
}

func getCurrentProcessHandle() uintptr {
	handle, _, _ := invoke(procGetCurrentProcess)
	return handle
}

func setNonInheritable(l *probeLogger, label string, handle uintptr) bool {
	r1, _, code := invoke(procSetHandleInformation, handle, handleFlagInherit, 0)
	ok := r1 != 0
	l.logf("STEP SetHandleInformation(%s, HANDLE_FLAG_INHERIT -> 0): %s GetLastError=%s", label, map[bool]string{true: "OK", false: "FAIL"}[ok], lastErrorText(code))
	return ok
}

func buildCommandLine(application string, args ...string) string {
	parts := make([]string, 0, len(args)+1)
	parts = append(parts, syscall.EscapeArg(application))
	for _, arg := range args {
		parts = append(parts, syscall.EscapeArg(arg))
	}
	return strings.Join(parts, " ")
}

func inheritedStartup() syscall.StartupInfo {
	return syscall.StartupInfo{
		Flags:     startfUseStdHandles,
		StdInput:  syscall.Stdin,
		StdOutput: syscall.Stdout,
		StdErr:    syscall.Stderr,
	}
}

func createProcessRaw(application, commandLine string, flags uint32, inheritHandles bool, startup syscall.StartupInfo) (syscall.ProcessInformation, uint32) {
	var zero syscall.ProcessInformation
	applicationUTF16, err := syscall.UTF16PtrFromString(application)
	if err != nil {
		return zero, 87
	}
	commandLineUTF16, err := syscall.UTF16FromString(commandLine)
	if err != nil {
		return zero, 87
	}
	if startup.Cb == 0 {
		startup.Cb = uint32(unsafe.Sizeof(startup))
	}
	var inherit uintptr
	if inheritHandles {
		inherit = 1
	}
	var processInfo syscall.ProcessInformation
	r1, _, code := invoke(
		procCreateProcessW,
		uintptr(unsafe.Pointer(applicationUTF16)),
		uintptr(unsafe.Pointer(&commandLineUTF16[0])),
		0,
		0,
		inherit,
		uintptr(flags),
		0,
		0,
		uintptr(unsafe.Pointer(&startup)),
		uintptr(unsafe.Pointer(&processInfo)),
	)
	runtime.KeepAlive(applicationUTF16)
	runtime.KeepAlive(commandLineUTF16)
	runtime.KeepAlive(startup)
	if r1 == 0 {
		return zero, code
	}
	return processInfo, code
}

func closeHandle(l *probeLogger, label string, handle uintptr, verbose bool) bool {
	if handle == 0 {
		return false
	}
	r1, _, code := invoke(procCloseHandle, handle)
	ok := r1 != 0
	if verbose || !ok {
		l.logf("STEP CloseHandle(%s): %s GetLastError=%s", label, map[bool]string{true: "OK", false: "FAIL"}[ok], lastErrorText(code))
	}
	return ok
}

func runHolder(dir string) int {
	logger := newProbeLogger("holder", dir)
	defer logger.close()
	logger.logf("START role=holder dir=%q goos=%s goarch=%s extended_info_bytes=%d", dir, runtime.GOOS, runtime.GOARCH, unsafe.Sizeof(jobObjectExtendedLimitInformation{}))
	if err := loadAPI(); err != nil {
		logger.logf("STEP Load kernel32 APIs: FAIL error=%v GetLastError=N/A", err)
		return 1
	}

	holderPID := uint32(os.Getpid())
	currentProcess := getCurrentProcessHandle()
	inAnyJob := int32(0)
	r1, _, code := invoke(procIsProcessInJob, currentProcess, 0, uintptr(unsafe.Pointer(&inAnyJob)))
	runtime.KeepAlive(&inAnyJob)
	membershipCallOK := r1 != 0
	recordCheck(logger, dir, "holder_initial_membership_call_ok", yesNo(membershipCallOK))
	recordCheck(logger, dir, "holder_initial_in_any_job", yesNo(membershipCallOK && inAnyJob != 0))
	if membershipCallOK {
		logger.logf("STEP IsProcessInJob(self, NULL): OK in_any_job=%t GetLastError=%s", inAnyJob != 0, lastErrorText(code))
	} else {
		logger.logf("STEP IsProcessInJob(self, NULL): FAIL GetLastError=%s", lastErrorText(code))
	}

	var parentJob uintptr
	r1, _, code = invoke(procCreateJobObjectW, 0, 0)
	parentCreated := r1 != 0
	recordCheck(logger, dir, "holder_parent_created", yesNo(parentCreated))
	if parentCreated {
		parentJob = r1
		logger.logf("STEP CreateJobObjectW(parent): OK handle=0x%X GetLastError=%s", parentJob, lastErrorText(code))
	} else {
		logger.logf("STEP CreateJobObjectW(parent): FAIL GetLastError=%s", lastErrorText(code))
	}

	if parentJob != 0 {
		nonInheritable := setNonInheritable(logger, "parent_job", parentJob)
		recordCheck(logger, dir, "holder_parent_handle_noninheritable", yesNo(nonInheritable))

		extended := jobObjectExtendedLimitInformation{}
		extended.BasicLimitInformation.LimitFlags = jobObjectLimitKillOnJobClose
		r1, _, code = invoke(procSetInformationJobObject, parentJob, jobObjectExtendedLimitInformationClass, uintptr(unsafe.Pointer(&extended)), unsafe.Sizeof(extended))
		runtime.KeepAlive(&extended)
		setOK := r1 != 0
		recordCheck(logger, dir, "holder_parent_set_kill_on_close", yesNo(setOK))
		if setOK {
			logger.logf("STEP SetInformationJobObject(parent, ExtendedLimit, KILL_ON_JOB_CLOSE=0x%X): OK GetLastError=%s", jobObjectLimitKillOnJobClose, lastErrorText(code))
		} else {
			logger.logf("STEP SetInformationJobObject(parent, ExtendedLimit, KILL_ON_JOB_CLOSE=0x%X): FAIL GetLastError=%s", jobObjectLimitKillOnJobClose, lastErrorText(code))
		}
		flags, queryOK := queryJobFlags(logger, "parent_job", parentJob)
		recordCheck(logger, dir, "holder_parent_query_has_kill_on_close", yesNo(queryOK && flags&jobObjectLimitKillOnJobClose != 0))

		r1, _, code = invoke(procAssignProcessToJobObject, parentJob, currentProcess)
		assignOK := r1 != 0
		recordCheck(logger, dir, "holder_parent_assigned_self", yesNo(assignOK))
		if assignOK {
			logger.logf("STEP AssignProcessToJobObject(parent, self): OK GetLastError=%s", lastErrorText(code))
		} else {
			logger.logf("STEP AssignProcessToJobObject(parent, self): FAIL GetLastError=%s", lastErrorText(code))
		}
		inParent := int32(0)
		r1, _, code = invoke(procIsProcessInJob, currentProcess, parentJob, uintptr(unsafe.Pointer(&inParent)))
		runtime.KeepAlive(&inParent)
		containsSelf := r1 != 0 && inParent != 0
		recordCheck(logger, dir, "holder_parent_contains_self", yesNo(containsSelf))
		if r1 == 0 {
			logger.logf("STEP IsProcessInJob(self, parent): FAIL GetLastError=%s", lastErrorText(code))
		} else {
			logger.logf("STEP IsProcessInJob(self, parent): OK in_parent_job=%t GetLastError=%s", inParent != 0, lastErrorText(code))
		}
	}

	var childJob uintptr
	r1, _, code = invoke(procCreateJobObjectW, 0, 0)
	childJobCreated := r1 != 0
	recordCheck(logger, dir, "holder_child_job_created", yesNo(childJobCreated))
	if childJobCreated {
		childJob = r1
		logger.logf("STEP CreateJobObjectW(child): OK handle=0x%X GetLastError=%s", childJob, lastErrorText(code))
	} else {
		logger.logf("STEP CreateJobObjectW(child): FAIL GetLastError=%s", lastErrorText(code))
	}
	if childJob != 0 {
		nonInheritable := setNonInheritable(logger, "child_job", childJob)
		recordCheck(logger, dir, "holder_child_job_handle_noninheritable", yesNo(nonInheritable))
		flags, queryOK := queryJobFlags(logger, "child_job", childJob)
		recordCheck(logger, dir, "holder_child_job_query_without_kill_flag", yesNo(queryOK && flags&jobObjectLimitKillOnJobClose == 0))
		logger.logf("INFO child job intentionally has no KILL_ON_JOB_CLOSE; only the service-level parent job owns that guarantee")
	}

	var childPID uint32
	var childProcessInfo syscall.ProcessInformation
	executable, executableErr := os.Executable()
	childCreated := false
	if executableErr != nil {
		logger.logf("STEP locate probe executable for child: FAIL error=%v GetLastError=N/A", executableErr)
	} else {
		commandLine := buildCommandLine(executable, "child", "--dir", dir)
		childProcessInfo, code = createProcessRaw(executable, commandLine, createSuspended|createNoWindow, true, inheritedStartup())
		childCreated = childProcessInfo.Process != 0
		if childCreated {
			childPID = childProcessInfo.ProcessId
			logger.logf("STEP CreateProcessW(child, CREATE_SUSPENDED|CREATE_NO_WINDOW): OK pid=%d GetLastError=%s", childPID, lastErrorText(code))
		} else {
			logger.logf("STEP CreateProcessW(child, CREATE_SUSPENDED|CREATE_NO_WINDOW): FAIL exe=%q GetLastError=%s", executable, lastErrorText(code))
		}
	}
	recordCheck(logger, dir, "holder_child_suspended_created", yesNo(childCreated))

	if childCreated {
		inChildJobBeforeResume := int32(0)
		assignChildOK := false
		if childJob != 0 {
			r1, _, code = invoke(procAssignProcessToJobObject, childJob, uintptr(childProcessInfo.Process))
			assignChildOK = r1 != 0
			if assignChildOK {
				logger.logf("STEP AssignProcessToJobObject(child, suspended child pid=%d): OK GetLastError=%s", childPID, lastErrorText(code))
			} else {
				logger.logf("STEP AssignProcessToJobObject(child, suspended child pid=%d): FAIL GetLastError=%s", childPID, lastErrorText(code))
			}
			r1, _, code = invoke(procIsProcessInJob, uintptr(childProcessInfo.Process), childJob, uintptr(unsafe.Pointer(&inChildJobBeforeResume)))
			runtime.KeepAlive(&inChildJobBeforeResume)
			if r1 == 0 {
				logger.logf("STEP IsProcessInJob(suspended child, child_job): FAIL GetLastError=%s", lastErrorText(code))
			} else {
				logger.logf("STEP IsProcessInJob(suspended child, child_job) before ResumeThread: OK in_child_job=%t GetLastError=%s", inChildJobBeforeResume != 0, lastErrorText(code))
			}
		} else {
			logger.logf("STEP AssignProcessToJobObject(child, suspended child): SKIPPED child job creation failed GetLastError=N/A")
		}
		recordCheck(logger, dir, "holder_child_assigned_child_job", yesNo(assignChildOK))
		recordCheck(logger, dir, "holder_child_in_child_job_before_resume", yesNo(assignChildOK && inChildJobBeforeResume != 0))

		r1, _, code = invoke(procResumeThread, uintptr(childProcessInfo.Thread))
		previousSuspendCount := r1
		resumeCallOK := r1 != ^uintptr(0)
		resumed := resumeCallOK && previousSuspendCount == 1
		if resumeCallOK {
			logger.logf("STEP ResumeThread(child pid=%d): OK previous_suspend_count=%d GetLastError=%s", childPID, previousSuspendCount, lastErrorText(code))
		} else {
			logger.logf("STEP ResumeThread(child pid=%d): FAIL GetLastError=%s", childPID, lastErrorText(code))
		}
		recordCheck(logger, dir, "holder_child_resumed", yesNo(resumed))
		closeHandle(logger, "child_main_thread", uintptr(childProcessInfo.Thread), false)
	}

	pidPath := filepath.Join(dir, "pids.txt")
	writeErr := writeInitialPIDs(pidPath, holderPID, childPID)
	if writeErr != nil {
		logger.logf("STEP Write initial PID file: FAIL path=%q error=%v GetLastError=N/A (Go file I/O)", pidPath, writeErr)
	} else {
		logger.logf("STEP Write initial PID file: OK path=%q holder_pid=%d child_pid=%d GetLastError=N/A (Go file I/O)", pidPath, holderPID, childPID)
	}

	checksPath := filepath.Join(dir, "checks.txt")
	childFinished := false
	if childCreated {
		waitStart := time.Now()
		deadline := waitStart.Add(60 * time.Second)
		for {
			values, err := readKV(checksPath)
			if err == nil && values["child_finished"] == "1" {
				childFinished = true
				break
			}
			if time.Now().After(deadline) {
				break
			}
			time.Sleep(40 * time.Millisecond)
		}
		if childFinished {
			logger.logf("STEP Wait child handshake child_finished=1: OK waited_ms=%.3f GetLastError=N/A (Go polling)", elapsedMillis(time.Since(waitStart)))
		} else {
			logger.logf("STEP Wait child handshake child_finished=1: FAIL timeout_ms=60000 waited_ms=%.3f GetLastError=N/A (Go polling)", elapsedMillis(time.Since(waitStart)))
		}
	}

	values, readErr := readKV(pidPath)
	var grandchildPID uint32
	if readErr == nil {
		grandchildPID, _ = parseUint32(values["grandchild_pid"])
	}
	var parentMemberPIDs []uint32
	if parentJob != 0 {
		pids, ok := queryJobPIDs(logger, "parent_job", parentJob)
		if ok {
			parentMemberPIDs = pids
			recordCheck(logger, dir, "holder_parent_contains_holder", yesNo(containsPID(pids, holderPID)))
			recordCheck(logger, dir, "holder_parent_contains_child", yesNo(containsPID(pids, childPID)))
			recordCheck(logger, dir, "holder_parent_contains_grandchild", yesNo(containsPID(pids, grandchildPID)))
		}
	}
	if childJob != 0 {
		pids, ok := queryJobPIDs(logger, "child_job", childJob)
		if ok {
			recordCheck(logger, dir, "holder_child_job_contains_child", yesNo(containsPID(pids, childPID)))
			recordCheck(logger, dir, "holder_child_job_contains_grandchild", yesNo(containsPID(pids, grandchildPID)))
			recordCheck(logger, dir, "holder_child_job_excludes_holder", yesNo(!containsPID(pids, holderPID)))
		}
	}

	if len(parentMemberPIDs) > 0 {
		var members strings.Builder
		for _, pid := range parentMemberPIDs {
			fmt.Fprintf(&members, "%d\n", pid)
		}
		membersPath := filepath.Join(dir, "members.txt")
		if err := os.WriteFile(membersPath, []byte(members.String()), 0o644); err != nil {
			logger.logf("STEP Write parent job member PID snapshot: FAIL path=%q error=%v GetLastError=N/A (Go file I/O)", membersPath, err)
		} else {
			logger.logf("STEP Write parent job member PID snapshot: OK path=%q pids=%v GetLastError=N/A (Go file I/O)", membersPath, parentMemberPIDs)
		}
	}

	if appendText(logger, pidPath, "holder_ready=1\n") {
		logger.logf("STEP Append holder_ready=1 to PID file: OK GetLastError=N/A (Go file I/O)")
	}
	recordCheck(logger, dir, "holder_ready", 1)
	recordCheck(logger, dir, "holder_child_finished_observed", yesNo(childFinished))
	logger.logf("BLOCKING holder holds parent_job=0x%X child_job=0x%X child_pid=%d grandchild_pid=%d; awaiting external TerminateProcess", parentJob, childJob, childPID, grandchildPID)
	for {
		time.Sleep(time.Hour)
	}
}

func appendChildPIDs(l *probeLogger, dir string, selfPID, grandchildPID uint32) bool {
	text := fmt.Sprintf("child_running_pid=%d\n", selfPID)
	if grandchildPID != 0 {
		text += fmt.Sprintf("grandchild_pid=%d\n", grandchildPID)
	}
	if appendText(l, filepath.Join(dir, "pids.txt"), text) {
		l.logf("STEP Append child/grandchild PIDs to PID file: OK child_pid=%d grandchild_pid=%d GetLastError=N/A (Go file I/O)", selfPID, grandchildPID)
		return true
	}
	return false
}

func launchGrandchild(l *probeLogger) uint32 {
	pingPath, err := exec.LookPath("ping.exe")
	if err != nil {
		l.logf("STEP locate ping.exe: FAIL error=%v GetLastError=N/A", err)
		return 0
	}
	nul, err := os.OpenFile(os.DevNull, os.O_RDWR, 0)
	if err != nil {
		l.logf("STEP open NUL for grandchild stdio: FAIL error=%v GetLastError=N/A", err)
		return 0
	}
	nulHandle := uintptr(nul.Fd())
	r1, _, code := invoke(procSetHandleInformation, nulHandle, handleFlagInherit, handleFlagInherit)
	if r1 == 0 {
		l.logf("STEP SetHandleInformation(NUL, inherit): FAIL GetLastError=%s", lastErrorText(code))
		_ = nul.Close()
		return 0
	}
	startup := syscall.StartupInfo{
		Flags:     startfUseStdHandles,
		StdInput:  syscall.Handle(nulHandle),
		StdOutput: syscall.Handle(nulHandle),
		StdErr:    syscall.Handle(nulHandle),
	}
	commandLine := buildCommandLine(pingPath, "-n", "300", "127.0.0.1")
	processInfo, code := createProcessRaw(pingPath, commandLine, createNoWindow, true, startup)
	_ = nul.Close()
	if processInfo.Process == 0 {
		l.logf("STEP CreateProcessW(grandchild ping.exe -n 300 127.0.0.1, stdout=NUL): FAIL GetLastError=%s", lastErrorText(code))
		return 0
	}
	l.logf("STEP CreateProcessW(grandchild ping.exe -n 300 127.0.0.1, stdout=NUL): OK pid=%d GetLastError=%s", processInfo.ProcessId, lastErrorText(code))
	closeHandle(l, "grandchild_main_thread", uintptr(processInfo.Thread), false)
	return processInfo.ProcessId
}

type toolResult struct {
	ok       bool
	exitCode uint32
	lastCode uint32
}

func runTool(l *probeLogger, label, executable string, args []string) toolResult {
	commandLine := buildCommandLine(executable, args...)
	processInfo, code := createProcessRaw(executable, commandLine, createNoWindow, true, inheritedStartup())
	if processInfo.Process == 0 {
		l.logf("STEP Tool %s CreateProcessW: FAIL executable=%q GetLastError=%s", label, executable, lastErrorText(code))
		return toolResult{lastCode: code}
	}
	l.logf("STEP Tool %s CreateProcessW: OK pid=%d command=%q GetLastError=%s", label, processInfo.ProcessId, commandLine, lastErrorText(code))
	started := time.Now()
	waitResult, _, waitCode := invoke(procWaitForSingleObject, uintptr(processInfo.Process), uintptr(toolTimeout/time.Millisecond))
	if waitResult == waitTimeout {
		l.logf("STEP Tool %s WaitForSingleObject(15s): TIMEOUT GetLastError=%s", label, lastErrorText(waitCode))
		terminateResult, _, terminateCode := invoke(procTerminateProcess, uintptr(processInfo.Process), 124)
		l.logf("STEP Tool %s TerminateProcess(124) after timeout: %s GetLastError=%s", label, map[bool]string{true: "OK", false: "FAIL"}[terminateResult != 0], lastErrorText(terminateCode))
		closeHandle(l, "tool_"+label+"_thread", uintptr(processInfo.Thread), false)
		closeHandle(l, "tool_"+label+"_process", uintptr(processInfo.Process), false)
		return toolResult{lastCode: waitCode}
	}
	if waitResult != waitObject0 {
		l.logf("STEP Tool %s WaitForSingleObject: FAIL wait_result=0x%X GetLastError=%s", label, waitResult, lastErrorText(waitCode))
		closeHandle(l, "tool_"+label+"_thread", uintptr(processInfo.Thread), false)
		closeHandle(l, "tool_"+label+"_process", uintptr(processInfo.Process), false)
		return toolResult{lastCode: waitCode}
	}
	var exitCode uint32
	exitResult, _, exitCodeLast := invoke(procGetExitCodeProcess, uintptr(processInfo.Process), uintptr(unsafe.Pointer(&exitCode)))
	runtime.KeepAlive(&exitCode)
	if exitResult == 0 {
		l.logf("STEP Tool %s GetExitCodeProcess: FAIL GetLastError=%s", label, lastErrorText(exitCodeLast))
		closeHandle(l, "tool_"+label+"_thread", uintptr(processInfo.Thread), false)
		closeHandle(l, "tool_"+label+"_process", uintptr(processInfo.Process), false)
		return toolResult{lastCode: exitCodeLast}
	}
	ok := exitCode == 0
	l.logf("STEP Tool %s finished: exit_code=%d elapsed_ms=%.3f wait_result=%d GetLastError(wait)=%s GetLastError(exit_code)=%s", label, exitCode, elapsedMillis(time.Since(started)), waitResult, lastErrorText(waitCode), lastErrorText(exitCodeLast))
	closeHandle(l, "tool_"+label+"_thread", uintptr(processInfo.Thread), false)
	closeHandle(l, "tool_"+label+"_process", uintptr(processInfo.Process), false)
	return toolResult{ok: ok, exitCode: exitCode, lastCode: waitCode}
}

func findBash(l *probeLogger) string {
	if path, err := exec.LookPath("bash.exe"); err == nil {
		l.logf("INFO PATH lookup bash.exe=%q", path)
	}
	var candidates []string
	if programFiles := os.Getenv("ProgramFiles"); programFiles != "" {
		candidates = append(candidates, filepath.Join(programFiles, "Git", "bin", "bash.exe"))
	}
	candidates = append(candidates, `C:\Program Files\Git\bin\bash.exe`)
	if path, err := exec.LookPath("bash.exe"); err == nil {
		candidates = append(candidates, path)
	}
	seen := make(map[string]bool)
	for _, candidate := range candidates {
		cleaned := filepath.Clean(candidate)
		key := strings.ToLower(cleaned)
		if seen[key] {
			continue
		}
		seen[key] = true
		info, err := os.Stat(cleaned)
		if err == nil && !info.IsDir() {
			l.logf("INFO selected bash candidate=%q size=%d", cleaned, info.Size())
			return cleaned
		}
	}
	l.logf("STEP locate bash: FAIL candidates=%v error=no executable found GetLastError=N/A", candidates)
	return ""
}

func checkTools(l *probeLogger, dir string) {
	gitOK := false
	gitPath, err := exec.LookPath("git.exe")
	if err != nil {
		l.logf("STEP locate git.exe: FAIL error=%v GetLastError=N/A", err)
	} else {
		l.logf("STEP locate git.exe: OK path=%q", gitPath)
		result := runTool(l, "git", gitPath, []string{"--version"})
		gitOK = result.ok
	}
	recordCheck(l, dir, "child_tool_git_ok", yesNo(gitOK))

	bashOK := false
	bashPath := findBash(l)
	if bashPath != "" {
		script := "set -e; echo BASH_UNDER_JOB_OK; git --version"
		result := runTool(l, "bash", bashPath, []string{"--noprofile", "--norc", "-c", script})
		bashOK = result.ok
	}
	recordCheck(l, dir, "child_tool_bash_ok", yesNo(bashOK))
}

func checkBreakaway(l *probeLogger, dir string) {
	comspec := os.Getenv("ComSpec")
	if comspec == "" {
		comspec = `C:\Windows\System32\cmd.exe`
	}
	if _, err := os.Stat(comspec); err != nil {
		comspec = `C:\Windows\System32\cmd.exe`
	}
	commandLine := buildCommandLine(comspec, "/d", "/s", "/c", "exit 0")
	flags := uint32(createBreakawayFromJob | createSuspended | createNoWindow)
	l.logf("STEP CreateProcessW(child, CREATE_BREAKAWAY_FROM_JOB|CREATE_SUSPENDED|CREATE_NO_WINDOW, %q): attempting breakaway GetLastError=pending", commandLine)
	processInfo, code := createProcessRaw(comspec, commandLine, flags, true, inheritedStartup())
	if processInfo.Process == 0 {
		rejected := code == 5
		recordCheck(l, dir, "child_breakaway_rejected", yesNo(rejected))
		recordCheck(l, dir, "child_breakaway_error_code", code)
		l.logf("STEP CREATE_BREAKAWAY_FROM_JOB attempt: REJECTED expected_access_denied=%t pid=none GetLastError=%s", rejected, lastErrorText(code))
		return
	}
	l.logf("STEP CREATE_BREAKAWAY_FROM_JOB attempt: UNEXPECTED_SUCCESS pid=%d GetLastError=%s", processInfo.ProcessId, lastErrorText(code))
	recordCheck(l, dir, "child_breakaway_error_code", code)
	inAny := int32(0)
	r1, _, membershipCode := invoke(procIsProcessInJob, uintptr(processInfo.Process), 0, uintptr(unsafe.Pointer(&inAny)))
	runtime.KeepAlive(&inAny)
	if r1 == 0 {
		l.logf("STEP IsProcessInJob(breakaway process, NULL): FAIL GetLastError=%s", lastErrorText(membershipCode))
	} else {
		l.logf("STEP IsProcessInJob(breakaway process, NULL): OK in_any_job=%t GetLastError=%s", inAny != 0, lastErrorText(membershipCode))
	}
	r1, _, terminateCode := invoke(procTerminateProcess, uintptr(processInfo.Process), 1)
	l.logf("STEP TerminateProcess(unexpected breakaway process pid=%d): %s GetLastError=%s", processInfo.ProcessId, map[bool]string{true: "OK", false: "FAIL"}[r1 != 0], lastErrorText(terminateCode))
	waitResult, _, waitCode := invoke(procWaitForSingleObject, uintptr(processInfo.Process), 2000)
	l.logf("STEP WaitForSingleObject(unexpected breakaway process): wait_result=0x%X GetLastError=%s", waitResult, lastErrorText(waitCode))
	closeHandle(l, "breakaway_main_thread", uintptr(processInfo.Thread), false)
	closeHandle(l, "breakaway_process", uintptr(processInfo.Process), false)
}

func runChild(dir string) int {
	logger := newProbeLogger("child", dir)
	defer logger.close()
	logger.logf("START role=child dir=%q goarch=%s", dir, runtime.GOARCH)
	if err := loadAPI(); err != nil {
		logger.logf("STEP Load kernel32 APIs: FAIL error=%v GetLastError=N/A", err)
		return 1
	}
	selfPID := uint32(os.Getpid())
	currentProcess := getCurrentProcessHandle()
	inAnyJob := int32(0)
	r1, _, code := invoke(procIsProcessInJob, currentProcess, 0, uintptr(unsafe.Pointer(&inAnyJob)))
	runtime.KeepAlive(&inAnyJob)
	membershipOK := r1 != 0
	recordCheck(logger, dir, "child_initial_membership_call_ok", yesNo(membershipOK))
	recordCheck(logger, dir, "child_initial_in_any_job", yesNo(membershipOK && inAnyJob != 0))
	if membershipOK {
		logger.logf("STEP IsProcessInJob(child self, NULL) as first check: OK in_any_job=%t GetLastError=%s", inAnyJob != 0, lastErrorText(code))
	} else {
		logger.logf("STEP IsProcessInJob(child self, NULL) as first check: FAIL GetLastError=%s", lastErrorText(code))
	}

	pidPath := filepath.Join(dir, "pids.txt")
	handshake := false
	started := time.Now()
	deadline := started.Add(15 * time.Second)
	for {
		values, err := readKV(pidPath)
		if err == nil {
			childPID, childOK := parseUint32(values["child_pid"])
			_, holderOK := parseUint32(values["holder_pid"])
			if childOK && holderOK && childPID == selfPID {
				handshake = true
				break
			}
		}
		if time.Now().After(deadline) {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	recordCheck(logger, dir, "child_initial_pid_handshake", yesNo(handshake))
	if handshake {
		logger.logf("STEP Wait holder PID file with matching child_pid=%d: OK waited_ms=%.3f GetLastError=N/A (Go polling)", selfPID, elapsedMillis(time.Since(started)))
	} else {
		logger.logf("STEP Wait holder PID file with matching child_pid=%d: FAIL timeout_ms=15000 waited_ms=%.3f GetLastError=N/A (Go polling)", selfPID, elapsedMillis(time.Since(started)))
	}

	grandchildPID := launchGrandchild(logger)
	recordCheck(logger, dir, "child_grandchild_launched", yesNo(grandchildPID != 0))
	appendChildPIDs(logger, dir, selfPID, grandchildPID)
	checkTools(logger, dir)
	checkBreakaway(logger, dir)
	recordCheck(logger, dir, "child_finished", 1)
	logger.logf("BLOCKING child self_pid=%d grandchild_pid=%d remains alive for external hard-kill test", selfPID, grandchildPID)
	for {
		time.Sleep(time.Hour)
	}
}

type trackedProcess struct {
	role         string
	pid          uint32
	auxiliary    bool
	handle       uintptr
	opened       bool
	initialAlive bool
	gone         bool
	pollFailed   bool
	lastWait     uintptr
	lastWaitCode uint32
	elapsed      time.Duration
	hasExitCode  bool
	exitCode     uint32
	cleaned      bool
}

func runVerify(dir string) int {
	logger := newProbeLogger("verify", dir)
	defer logger.close()
	logger.logf("START role=verify dir=%q", dir)
	if err := loadAPI(); err != nil {
		logger.logf("STEP Load kernel32 APIs: FAIL error=%v GetLastError=N/A", err)
		return 1
	}
	pidPath := filepath.Join(dir, "pids.txt")
	checksPath := filepath.Join(dir, "checks.txt")
	ready := false
	waitStart := time.Now()
	readyDeadline := waitStart.Add(30 * time.Second)
	for {
		values, err := readKV(pidPath)
		if err == nil && values["holder_ready"] == "1" {
			ready = true
			break
		}
		if time.Now().After(readyDeadline) {
			break
		}
		time.Sleep(40 * time.Millisecond)
	}
	if ready {
		logger.logf("STEP Wait PID file holder_ready=1: OK waited_ms=%.3f GetLastError=N/A (Go polling)", elapsedMillis(time.Since(waitStart)))
	} else {
		logger.logf("STEP Wait PID file holder_ready=1: FAIL timeout_ms=30000 waited_ms=%.3f GetLastError=N/A (Go polling)", elapsedMillis(time.Since(waitStart)))
	}
	rawPIDs, readErr := os.ReadFile(pidPath)
	if readErr != nil {
		logger.logf("STEP Read PID file: FAIL path=%q error=%v GetLastError=N/A (Go file I/O)", pidPath, readErr)
		logger.logf("VERDICT overall=FAIL reason=PID file unavailable")
		return 1
	}
	logger.logf("PID_FILE_BEGIN path=%q", pidPath)
	for _, line := range strings.Split(strings.TrimRight(string(rawPIDs), "\r\n"), "\n") {
		logger.logf("PIDFILE | %s", line)
	}
	logger.logf("PID_FILE_END")
	pidValues, parseErr := readKV(pidPath)
	if parseErr != nil {
		logger.logf("STEP Parse PID file: FAIL error=%v GetLastError=N/A", parseErr)
		logger.logf("VERDICT overall=FAIL reason=PID file parse error")
		return 1
	}
	checks, checksErr := readKV(checksPath)
	if checksErr != nil {
		logger.logf("STEP Read checks file: FAIL path=%q error=%v GetLastError=N/A", checksPath, checksErr)
		checks = make(map[string]string)
	} else {
		rawChecks, rawChecksErr := os.ReadFile(checksPath)
		if rawChecksErr != nil {
			logger.logf("STEP Read raw checks file: FAIL path=%q error=%v GetLastError=N/A", checksPath, rawChecksErr)
		} else {
			logger.logf("CHECKS_BEGIN")
			lines := strings.Split(strings.TrimRight(string(rawChecks), "\r\n"), "\n")
			for _, line := range lines {
				logger.logf("CHECKFILE | %s", line)
			}
			logger.logf("CHECKS_END")
		}
	}

	holderPID, _ := parseUint32(pidValues["holder_pid"])
	childPID, childOK := parseUint32(pidValues["child_pid"])
	grandchildPID, _ := parseUint32(pidValues["grandchild_pid"])
	recordedChildPID, recordedChildOK := parseUint32(pidValues["child_running_pid"])
	childPIDMatches := childOK && recordedChildOK && childPID == recordedChildPID

	required := []struct {
		key  string
		desc string
	}{
		{"holder_initial_membership_call_ok", "Q1 IsProcessInJob 查询成功"},
		{"holder_parent_created", "Q2 父 job 创建成功"},
		{"holder_parent_handle_noninheritable", "Q2 父 job 句柄不可继承"},
		{"holder_parent_set_kill_on_close", "Q2 设置 KILL_ON_JOB_CLOSE 成功"},
		{"holder_parent_query_has_kill_on_close", "Q2 查询确认 KILL_ON_JOB_CLOSE"},
		{"holder_parent_assigned_self", "Q2 holder 自加入父 job 成功"},
		{"holder_parent_contains_self", "Q2 父 job 包含 holder"},
		{"holder_child_job_created", "Q3 子 job 创建成功"},
		{"holder_child_job_handle_noninheritable", "Q3 子 job 句柄不可继承"},
		{"holder_child_job_query_without_kill_flag", "Q3 子 job 未设置 KILL_ON_JOB_CLOSE"},
		{"holder_child_suspended_created", "Q3 child 挂起创建成功"},
		{"holder_child_assigned_child_job", "Q3 挂起的 child 加入子 job 成功"},
		{"holder_child_in_child_job_before_resume", "Q3 恢复前已确认 child 在子 job 内"},
		{"holder_child_resumed", "Q3 恢复 child 主线程成功"},
		{"holder_parent_contains_holder", "Q3 父 job PID 列表包含 holder"},
		{"holder_parent_contains_child", "Q3 父 job PID 列表包含 child"},
		{"holder_parent_contains_grandchild", "Q3 父 job PID 列表包含孙进程"},
		{"holder_child_job_contains_child", "Q3 子 job PID 列表包含 child"},
		{"holder_child_job_contains_grandchild", "Q3 子 job PID 列表包含孙进程"},
		{"holder_child_finished_observed", "Q3 holder 收到 child 完成握手"},
		{"holder_ready", "Q3 holder 已完成准备"},
		{"child_initial_membership_call_ok", "Q3 child 的 IsProcessInJob 查询成功"},
		{"child_initial_in_any_job", "Q3 child 恢复后首次检查已在 job 内"},
		{"child_initial_pid_handshake", "Q3 child 与 holder 完成 PID 握手"},
		{"child_grandchild_launched", "Q3 孙进程 ping 启动成功"},
		{"child_tool_git_ok", "Q5 git 在受管进程中退出码为 0"},
		{"child_tool_bash_ok", "Q5 Git Bash（含 git）在受管进程中退出码为 0"},
		{"child_breakaway_rejected", "Q5 CREATE_BREAKAWAY_FROM_JOB 被 ERROR_ACCESS_DENIED 拒绝"},
		{"child_finished", "Q3 child 完成全部检查"},
	}

	failedChecks := 0
	logger.logf("CHECK_EVALUATION_BEGIN")
	for _, item := range required {
		actual, present := checks[item.key]
		passed := present && actual == "1"
		status := "PASS"
		if !passed {
			status = "FAIL"
			failedChecks++
		}
		shown := actual
		if !present {
			shown = "<missing>"
		}
		logger.logf("CHECK key=%s status=%s actual=%q expected=\"1\" desc=%q", item.key, status, shown, item.desc)
	}
	if childPIDMatches {
		logger.logf("CHECK key=verify_child_pid_matches status=PASS child_pid=%d child_running_pid=%d", childPID, recordedChildPID)
	} else {
		logger.logf("CHECK key=verify_child_pid_matches status=FAIL child_pid=%d child_running_pid=%d recorded_pid_present=%t", childPID, recordedChildPID, recordedChildOK)
		failedChecks++
	}
	logger.logf("CHECK_EVALUATION_END failed=%d", failedChecks)

	tracked := []*trackedProcess{
		{role: "holder", pid: holderPID},
		{role: "child", pid: childPID},
		{role: "grandchild", pid: grandchildPID},
	}
	membersPath := filepath.Join(dir, "members.txt")
	memberPIDs, membersErr := readPIDLines(membersPath)
	membersAvailable := membersErr == nil
	if membersAvailable {
		logger.logf("STEP Read holder parent-job member PID snapshot: OK path=%q pids=%v GetLastError=N/A (Go file I/O)", membersPath, memberPIDs)
	} else {
		logger.logf("STEP Read holder parent-job member PID snapshot: FAIL path=%q error=%v GetLastError=N/A (Go file I/O)", membersPath, membersErr)
	}
	knownMembers := make(map[uint32]bool)
	for _, process := range tracked {
		knownMembers[process.pid] = true
	}
	for _, pid := range memberPIDs {
		if pid == 0 || knownMembers[pid] {
			continue
		}
		knownMembers[pid] = true
		tracked = append(tracked, &trackedProcess{role: fmt.Sprintf("job_member_%d", pid), pid: pid, auxiliary: true})
	}
	membersComplete := membersAvailable && containsPID(memberPIDs, holderPID) && containsPID(memberPIDs, childPID) && containsPID(memberPIDs, grandchildPID)
	if membersComplete {
		logger.logf("CHECK key=verify_all_job_members_tracked status=PASS snapshot_members=%d tracked_total=%d auxiliary=%d", len(memberPIDs), len(tracked), len(tracked)-3)
	} else {
		logger.logf("CHECK key=verify_all_job_members_tracked status=FAIL members_available=%t snapshot_pids=%v holder_pid=%d child_pid=%d grandchild_pid=%d", membersAvailable, memberPIDs, holderPID, childPID, grandchildPID)
		failedChecks++
	}
	for _, process := range tracked {
		if process.pid == 0 {
			logger.logf("STEP OpenProcess(%s): FAIL missing PID role=%s GetLastError=N/A", process.role, process.role)
			continue
		}
		access := uintptr(processTerminate | processQueryLimitedInformation | synchronize)
		r1, _, code := invoke(procOpenProcess, access, 0, uintptr(process.pid))
		if r1 == 0 {
			if process.auxiliary {
				logger.logf("STEP OpenProcess(%s pid=%d access=0x%X): AUXILIARY_ALREADY_GONE GetLastError=%s", process.role, process.pid, access, lastErrorText(code))
			} else {
				logger.logf("STEP OpenProcess(%s pid=%d access=0x%X): FAIL GetLastError=%s", process.role, process.pid, access, lastErrorText(code))
			}
			continue
		}
		process.handle = r1
		process.opened = true
		logger.logf("STEP OpenProcess(%s pid=%d access=0x%X): OK handle=0x%X GetLastError=%s", process.role, process.pid, access, process.handle, lastErrorText(code))
	}

	for _, process := range tracked {
		if !process.opened {
			continue
		}
		waitResult, _, waitCode := invoke(procWaitForSingleObject, process.handle, 0)
		process.lastWait = waitResult
		process.lastWaitCode = waitCode
		switch waitResult {
		case waitTimeout:
			process.initialAlive = true
			logger.logf("STEP Pre-kill WaitForSingleObject(%s pid=%d, 0ms): ALIVE wait_result=%d GetLastError=%s", process.role, process.pid, waitResult, lastErrorText(waitCode))
		case waitObject0:
			if process.auxiliary {
				logger.logf("STEP Pre-kill WaitForSingleObject(%s pid=%d, 0ms): AUXILIARY_ALREADY_EXITED_NATURALLY wait_result=%d GetLastError=%s", process.role, process.pid, waitResult, lastErrorText(waitCode))
			} else {
				logger.logf("STEP Pre-kill WaitForSingleObject(%s pid=%d, 0ms): ALREADY_EXITED wait_result=%d GetLastError=%s", process.role, process.pid, waitResult, lastErrorText(waitCode))
			}
		default:
			process.pollFailed = true
			logger.logf("STEP Pre-kill WaitForSingleObject(%s pid=%d, 0ms): FAIL wait_result=0x%X GetLastError=%s", process.role, process.pid, waitResult, lastErrorText(waitCode))
		}
	}

	holder := tracked[0]
	killIssued := false
	measureStart := time.Now()
	if holder.opened && holder.initialAlive {
		measureStart = time.Now()
		r1, _, code := invoke(procTerminateProcess, holder.handle, 1)
		callDuration := time.Since(measureStart)
		killIssued = r1 != 0
		if killIssued {
			logger.logf("STEP TerminateProcess(holder pid=%d, exit_code=1): OK call_ms=%.3f GetLastError=%s", holder.pid, elapsedMillis(callDuration), lastErrorText(code))
		} else {
			logger.logf("STEP TerminateProcess(holder pid=%d, exit_code=1): FAIL call_ms=%.3f GetLastError=%s", holder.pid, elapsedMillis(callDuration), lastErrorText(code))
		}
	} else {
		logger.logf("STEP TerminateProcess(holder): SKIPPED holder not open/alive; GetLastError=N/A")
	}

	pollDeadline := measureStart.Add(terminationTimeout)
	if !killIssued {
		pollDeadline = time.Now().Add(time.Second)
	}
	logger.logf("POLLING_BEGIN timeout_ms=%d interval_ms=25 start_reference=before_TerminateProcess_call", terminationTimeout.Milliseconds())
	for {
		allOpenedGone := true
		for _, process := range tracked {
			if !process.opened {
				if !process.auxiliary {
					allOpenedGone = false
				}
				continue
			}
			if process.gone || process.pollFailed || !process.initialAlive {
				continue
			}
			waitResult, _, waitCode := invoke(procWaitForSingleObject, process.handle, 0)
			process.lastWait = waitResult
			process.lastWaitCode = waitCode
			switch waitResult {
			case waitObject0:
				process.gone = true
				process.elapsed = time.Since(measureStart)
				var exitCode uint32
				exitOK, _, exitCodeLast := invoke(procGetExitCodeProcess, process.handle, uintptr(unsafe.Pointer(&exitCode)))
				runtime.KeepAlive(&exitCode)
				if exitOK != 0 {
					process.hasExitCode = true
					process.exitCode = exitCode
					logger.logf("POLL role=%s pid=%d state=GONE elapsed_ms=%.3f wait_result=%d exit_code=%d GetLastError(wait)=%s GetLastError(exit_code)=%s", process.role, process.pid, elapsedMillis(process.elapsed), waitResult, exitCode, lastErrorText(waitCode), lastErrorText(exitCodeLast))
				} else {
					logger.logf("POLL role=%s pid=%d state=GONE elapsed_ms=%.3f wait_result=%d exit_code=UNKNOWN GetLastError(wait)=%s GetLastError(exit_code)=%s", process.role, process.pid, elapsedMillis(process.elapsed), waitResult, lastErrorText(waitCode), lastErrorText(exitCodeLast))
				}
			case waitTimeout:
				allOpenedGone = false
			default:
				process.pollFailed = true
				allOpenedGone = false
				logger.logf("POLL role=%s pid=%d state=WAIT_FAILED elapsed_ms=%.3f wait_result=0x%X GetLastError=%s", process.role, process.pid, elapsedMillis(time.Since(measureStart)), waitResult, lastErrorText(waitCode))
			}
		}
		if allOpenedGone || time.Now().After(pollDeadline) {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	logger.logf("POLLING_END")

	descendantsGone := true
	auxiliaryMembers := 0
	auxiliaryAliveBeforeKill := 0
	auxiliaryGoneAfterKill := 0
	for _, process := range tracked {
		status := "GONE"
		passed := false
		switch {
		case process.auxiliary && !process.opened:
			status = "ALREADY_GONE_BEFORE_OPEN"
			passed = true
		case !process.opened:
			status = "OPEN_FAILED"
			descendantsGone = false
		case process.auxiliary && !process.initialAlive && !process.pollFailed:
			status = "ALREADY_EXITED_BEFORE_KILL"
			passed = true
		case !process.initialAlive:
			status = "NOT_ALIVE_BEFORE_KILL"
			descendantsGone = false
		case process.gone:
			passed = true
		case process.pollFailed:
			status = "WAIT_FAILED"
			descendantsGone = false
		default:
			status = "ALIVE_AFTER_TIMEOUT"
			descendantsGone = false
		}
		if process.auxiliary {
			auxiliaryMembers++
			if process.opened && process.initialAlive {
				auxiliaryAliveBeforeKill++
				if process.gone {
					auxiliaryGoneAfterKill++
				}
			}
		}
		elapsedText := "n/a"
		exitText := "n/a"
		if process.gone {
			elapsedText = fmt.Sprintf("%.3f", elapsedMillis(process.elapsed))
		}
		if process.hasExitCode {
			exitText = strconv.FormatUint(uint64(process.exitCode), 10)
		}
		verdict := "FAIL"
		if passed {
			verdict = "PASS"
		}
		logger.logf("RESULT role=%s pid=%d status=%s verdict=%s elapsed_ms=%s exit_code=%s last_wait_result=%d last_GetLastError=%s", process.role, process.pid, status, verdict, elapsedText, exitText, process.lastWait, lastErrorText(process.lastWaitCode))
	}

	for _, process := range tracked {
		if !process.opened || process.gone || !process.initialAlive {
			continue
		}
		r1, _, code := invoke(procTerminateProcess, process.handle, 99)
		if r1 != 0 {
			logger.logf("CLEANUP_DIRECT_AFTER_REPORT role=%s pid=%d exit_code=99: OK GetLastError=%s (not counted in kernel guarantee)", process.role, process.pid, lastErrorText(code))
		} else {
			logger.logf("CLEANUP_DIRECT_AFTER_REPORT role=%s pid=%d exit_code=99: FAIL GetLastError=%s", process.role, process.pid, lastErrorText(code))
		}
		waitResult, _, waitCode := invoke(procWaitForSingleObject, process.handle, 2000)
		if waitResult == waitObject0 {
			process.cleaned = true
			logger.logf("CLEANUP_DIRECT_AFTER_REPORT role=%s pid=%d wait_result=%d GetLastError=%s (not counted in kernel guarantee)", process.role, process.pid, waitResult, lastErrorText(waitCode))
		} else {
			logger.logf("CLEANUP_DIRECT_AFTER_REPORT role=%s pid=%d wait_result=0x%X GetLastError=%s", process.role, process.pid, waitResult, lastErrorText(waitCode))
		}
	}

	for _, process := range tracked {
		if process.opened {
			closeHandle(logger, process.role+"_process", process.handle, true)
		}
	}

	terminationPassed := killIssued && descendantsGone
	if terminationPassed {
		logger.logf("CHECK key=verify_kernel_terminates_all_tracked_descendants status=PASS holder_terminated=true all_tracked_alive_before_kill=true all_tracked_gone_by_deadline=true auxiliary_members=%d auxiliary_alive_before_kill=%d auxiliary_gone_after_kill=%d", auxiliaryMembers, auxiliaryAliveBeforeKill, auxiliaryGoneAfterKill)
	} else {
		logger.logf("CHECK key=verify_kernel_terminates_all_tracked_descendants status=FAIL holder_terminate_call_ok=%t all_tracked_descendants_gone=%t auxiliary_members=%d auxiliary_alive_before_kill=%d auxiliary_gone_after_kill=%d", killIssued, descendantsGone, auxiliaryMembers, auxiliaryAliveBeforeKill, auxiliaryGoneAfterKill)
		failedChecks++
	}
	logger.logf("SUMMARY observed_initial_holder_in_any_job=%q observed_initial_child_in_any_job=%q observed_breakaway_error=%q", checks["holder_initial_in_any_job"], checks["child_initial_in_any_job"], checks["child_breakaway_error_code"])
	if failedChecks == 0 {
		logger.logf("VERDICT overall=PASS failed_checks=0")
		return 0
	}
	logger.logf("VERDICT overall=FAIL failed_checks=%d", failedChecks)
	return 1
}

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintf(os.Stderr, "usage: %s <holder|child|verify> --dir <temp-dir>\n", os.Args[0])
		os.Exit(2)
	}
	role := os.Args[1]
	flags := flag.NewFlagSet(role, flag.ContinueOnError)
	flags.SetOutput(os.Stderr)
	dir := flags.String("dir", "", "directory for pids.txt, checks.txt and trace.log")
	if err := flags.Parse(os.Args[2:]); err != nil {
		os.Exit(2)
	}
	if *dir == "" || flags.NArg() != 0 {
		fmt.Fprintf(os.Stderr, "usage: %s <holder|child|verify> --dir <temp-dir>\n", os.Args[0])
		os.Exit(2)
	}
	absoluteDir, err := filepath.Abs(*dir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "解析 --dir 失败: %v\n", err)
		os.Exit(2)
	}
	if err := os.MkdirAll(absoluteDir, 0o755); err != nil {
		fmt.Fprintf(os.Stderr, "创建 --dir 失败: %v\n", err)
		os.Exit(2)
	}
	switch role {
	case "holder":
		os.Exit(runHolder(absoluteDir))
	case "child":
		os.Exit(runChild(absoluteDir))
	case "verify":
		os.Exit(runVerify(absoluteDir))
	default:
		fmt.Fprintf(os.Stderr, "未知角色 %q；可用角色：holder、child、verify\n", role)
		os.Exit(2)
	}
}
