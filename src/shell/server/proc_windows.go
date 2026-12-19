//go:build windows

package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf16"
	"unsafe"

	"github.com/NouSart/sump/protocol"
	shellstore "github.com/NouSart/sump/shell/store"
	"golang.org/x/sys/windows"
)

type platformState struct {
	parentJob         windows.Handle
	inOuterJobAtStart bool
}

var (
	procIsProcessInJob   = windows.NewLazySystemDLL("kernel32.dll").NewProc("IsProcessInJob")
	windowsWaitFailedEvt = uint32(0xffffffff)
)

// candidates 是自动探测的候选解释器（按优先级）：优先 bash（Git Bash），
// 其后再 pwsh / Windows PowerShell / cmd——与“bash 优先，必要时回退”的姿态一致。
//
// Git Bash 的绝对路径排在裸名 `bash` 之前：PATH 里的 `bash` 通常是
// `C:\Windows\System32\bash.exe`，那是 WSL 启动器——Linux 文件系统、另一套工具链，
// 拿它执行 Windows 工程目录里的命令会处处碰壁（路径、编码、可用程序全不同）。
func candidates() []string {
	gitBash := []string{
		`C:\Program Files\Git\bin\bash.exe`,
		`C:\Program Files (x86)\Git\bin\bash.exe`,
	}
	out := make([]string, 0, len(gitBash)+4)
	for _, p := range gitBash {
		if _, err := os.Stat(p); err == nil {
			out = append(out, p)
		}
	}
	return append(out, "bash", "pwsh", "powershell", "cmd")
}

// killTree 终止整棵进程树：taskkill /T /F；失败再退回只杀直接进程（尽力而为，不静默）。
func killTree(p *os.Process) error {
	if p == nil {
		return nil
	}
	kill := exec.Command("taskkill", "/T", "/F", "/PID", strconv.Itoa(p.Pid))
	if err := kill.Run(); err != nil {
		return p.Kill()
	}
	return nil
}

func isProcessInJob(process, job windows.Handle) (bool, error) {
	var result int32
	r1, _, e1 := procIsProcessInJob.Call(uintptr(process), uintptr(job), uintptr(unsafe.Pointer(&result)))
	if r1 == 0 {
		if e1 != nil {
			return false, fmt.Errorf("IsProcessInJob: %w", e1)
		}
		return false, errors.New("IsProcessInJob 调用失败")
	}
	return result != 0, nil
}

func filetimeBits(ft windows.Filetime) uint64 {
	return uint64(ft.HighDateTime)<<32 | uint64(ft.LowDateTime)
}

func createParentJob() (windows.Handle, error) {
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return 0, fmt.Errorf("创建父作业失败: %w", err)
	}
	var info windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
	info.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	if _, err := windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info))); err != nil {
		_ = windows.CloseHandle(job)
		return 0, fmt.Errorf("设置父作业 KILL_ON_JOB_CLOSE 失败: %w", err)
	}
	var check windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
	var retLen uint32
	if err := windows.QueryInformationJobObject(job, windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&check)), uint32(unsafe.Sizeof(check)), &retLen); err != nil {
		_ = windows.CloseHandle(job)
		return 0, fmt.Errorf("查询父作业限制失败: %w", err)
	}
	if check.BasicLimitInformation.LimitFlags&windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE == 0 {
		_ = windows.CloseHandle(job)
		return 0, errors.New("父作业缺少 KILL_ON_JOB_CLOSE 限制")
	}
	self, err := windows.GetCurrentProcess()
	if err != nil {
		_ = windows.CloseHandle(job)
		return 0, fmt.Errorf("取当前进程句柄失败: %w", err)
	}
	if err := windows.AssignProcessToJobObject(job, self); err != nil {
		_ = windows.CloseHandle(job)
		return 0, fmt.Errorf("shell 加入父作业失败: %w", err)
	}
	inJob, err := isProcessInJob(self, job)
	if err != nil || !inJob {
		_ = windows.CloseHandle(job)
		return 0, fmt.Errorf("确认 shell 已在父作业内失败: in_job=%v err=%v", inJob, err)
	}
	return job, nil
}

func (s *Server) initWindowsPlatform() error {
	st, err := shellstore.Open(s.dbPath)
	if err != nil {
		return fmt.Errorf("打开 shell 自有库失败: %w", err)
	}
	self, err := windows.GetCurrentProcess()
	if err != nil {
		_ = st.Close()
		return fmt.Errorf("取当前进程句柄失败: %w", err)
	}
	inOuter, _ := isProcessInJob(self, 0)
	parent, err := createParentJob()
	if err != nil {
		_ = st.Close()
		return err
	}
	s.store = st
	s.plat.parentJob = parent
	s.plat.inOuterJobAtStart = inOuter
	s.logger.Printf("Windows 作业持有者就绪: shell_instance_id=%s db=%s 外层作业=%v 父作业=KILL_ON_JOB_CLOSE",
		s.shellInstanceID, s.dbPath, inOuter)
	return nil
}

func (s *Server) ensurePlatform() error {
	s.platformOnce.Do(func() {
		s.platformErr = s.initWindowsPlatform()
	})
	return s.platformErr
}

type windowsExitError struct{ code uint32 }

func (e *windowsExitError) Error() string { return fmt.Sprintf("exit status %d", e.code) }

func (e *windowsExitError) ExitCode() int { return int(e.code) }

func resolveWindowsExe(exe, dir string) (string, error) {
	p := exe
	if !strings.ContainsAny(p, `\/:`) {
		lp, err := exec.LookPath(p)
		if err != nil {
			return "", err
		}
		p = lp
	}
	if !filepath.IsAbs(p) {
		if dir != "" {
			p = filepath.Join(dir, p)
		} else {
			abs, err := filepath.Abs(p)
			if err != nil {
				return "", err
			}
			p = abs
		}
	}
	return p, nil
}

func buildWindowsCommandLine(args []string) string {
	var b strings.Builder
	for i, a := range args {
		if i > 0 {
			b.WriteByte(' ')
		}
		b.WriteString(syscall.EscapeArg(a))
	}
	return b.String()
}

func makeEnvBlock(env []string) ([]uint16, error) {
	if len(env) == 0 {
		return []uint16{0, 0}, nil
	}
	sorted := append([]string(nil), env...)
	key := func(s string) string {
		if i := strings.IndexByte(s, '='); i >= 0 {
			return strings.ToUpper(s[:i])
		}
		return ""
	}
	sort.SliceStable(sorted, func(i, j int) bool { return key(sorted[i]) < key(sorted[j]) })
	out := make([]uint16, 0, len(sorted)*8)
	for _, s := range sorted {
		if strings.IndexByte(s, 0) >= 0 {
			return nil, errors.New("环境变量含 NUL 字符")
		}
		out = append(out, utf16.Encode([]rune(s))...)
		out = append(out, 0)
	}
	out = append(out, 0)
	return out, nil
}

func duplicateInheritable(source windows.Handle) (windows.Handle, error) {
	self, err := windows.GetCurrentProcess()
	if err != nil {
		return 0, err
	}
	var dup windows.Handle
	if err := windows.DuplicateHandle(self, source, self, &dup, 0, true, windows.DUPLICATE_SAME_ACCESS); err != nil {
		return 0, err
	}
	return dup, nil
}

func closeInheritedHandles(handles []windows.Handle) {
	for _, h := range handles {
		if h != 0 {
			_ = windows.CloseHandle(h)
		}
	}
}

type suspendedProc struct {
	pid        uint32
	process    windows.Handle
	thread     windows.Handle
	job        windows.Handle
	baselineID string
	stdoutR    *os.File
	stderrR    *os.File
}

func (sp *suspendedProc) terminateAndClose() {
	if sp == nil {
		return
	}
	if sp.process != 0 {
		_ = windows.TerminateProcess(sp.process, 1)
		_, _ = windows.WaitForSingleObject(sp.process, 5000)
		_ = windows.CloseHandle(sp.process)
		sp.process = 0
	}
	if sp.thread != 0 {
		_ = windows.CloseHandle(sp.thread)
		sp.thread = 0
	}
	if sp.job != 0 {
		_ = windows.CloseHandle(sp.job)
		sp.job = 0
	}
	if sp.stdoutR != nil {
		_ = sp.stdoutR.Close()
		sp.stdoutR = nil
	}
	if sp.stderrR != nil {
		_ = sp.stderrR.Close()
		sp.stderrR = nil
	}
}

func (sp *suspendedProc) resumeThread() error {
	if sp.thread == 0 {
		return errors.New("恢复挂起线程失败: 线程句柄已关闭")
	}
	prev, err := windows.ResumeThread(sp.thread)
	if err != nil {
		return fmt.Errorf("恢复挂起线程失败: %w", err)
	}
	if prev == 0xffffffff {
		return errors.New("恢复挂起线程失败: ResumeThread 返回 -1")
	}
	_ = windows.CloseHandle(sp.thread)
	sp.thread = 0
	return nil
}

func (s *Server) prepareSuspendedCommand(j *job, exe string, args []string) (*suspendedProc, error) {
	appPath, err := resolveWindowsExe(exe, j.workDir)
	if err != nil {
		return nil, err
	}
	if err := s.ensurePlatform(); err != nil {
		return nil, err
	}
	cmdline := buildWindowsCommandLine(append([]string{exe}, args...))
	appPtr, err := windows.UTF16PtrFromString(appPath)
	if err != nil {
		return nil, fmt.Errorf("解释器路径无效: %w", err)
	}
	cmdlinePtr, err := windows.UTF16PtrFromString(cmdline)
	if err != nil {
		return nil, fmt.Errorf("命令行无效: %w", err)
	}
	var dirPtr *uint16
	if j.workDir != "" {
		dirPtr, err = windows.UTF16PtrFromString(j.workDir)
		if err != nil {
			return nil, fmt.Errorf("工作目录无效: %w", err)
		}
	}
	env := os.Environ()
	if j.plan != nil {
		env = j.environment
	}
	envBlock, err := makeEnvBlock(env)
	if err != nil {
		return nil, fmt.Errorf("构造子进程环境失败: %w", err)
	}

	stdoutR, stdoutW, err := os.Pipe()
	if err != nil {
		return nil, fmt.Errorf("创建 stdout 管道失败: %w", err)
	}
	stderrR, stderrW, err := os.Pipe()
	if err != nil {
		_ = stdoutR.Close()
		_ = stdoutW.Close()
		return nil, fmt.Errorf("创建 stderr 管道失败: %w", err)
	}
	nul, err := os.OpenFile(os.DevNull, os.O_RDWR, 0)
	if err != nil {
		_ = stdoutR.Close()
		_ = stdoutW.Close()
		_ = stderrR.Close()
		_ = stderrW.Close()
		return nil, fmt.Errorf("打开空输入设备失败: %w", err)
	}

	closeReads := func() {
		_ = stdoutR.Close()
		_ = stderrR.Close()
	}
	var dupHandles [3]windows.Handle
	for i, f := range [3]*os.File{nul, stdoutW, stderrW} {
		h, dupErr := duplicateInheritable(windows.Handle(f.Fd()))
		if dupErr != nil {
			closeInheritedHandles(dupHandles[:])
			_ = stdoutW.Close()
			_ = stderrW.Close()
			_ = nul.Close()
			closeReads()
			return nil, fmt.Errorf("复制标准句柄失败: %w", dupErr)
		}
		dupHandles[i] = h
	}
	closeStd := func() {
		closeInheritedHandles(dupHandles[:])
		_ = stdoutW.Close()
		_ = stderrW.Close()
		_ = nul.Close()
	}

	attrList, err := windows.NewProcThreadAttributeList(1)
	if err != nil {
		closeStd()
		closeReads()
		return nil, fmt.Errorf("创建进程属性列表失败: %w", err)
	}
	defer attrList.Delete()
	if err := attrList.Update(windows.PROC_THREAD_ATTRIBUTE_HANDLE_LIST,
		unsafe.Pointer(&dupHandles[0]), uintptr(len(dupHandles))*unsafe.Sizeof(dupHandles[0])); err != nil {
		closeStd()
		closeReads()
		return nil, fmt.Errorf("设置标准句柄继承白名单失败: %w", err)
	}
	si := windows.StartupInfoEx{
		StartupInfo: windows.StartupInfo{
			Flags:     windows.STARTF_USESTDHANDLES,
			StdInput:  dupHandles[0],
			StdOutput: dupHandles[1],
			StdErr:    dupHandles[2],
		},
		ProcThreadAttributeList: attrList.List(),
	}
	si.Cb = uint32(unsafe.Sizeof(si))
	var pi windows.ProcessInformation
	err = windows.CreateProcess(appPtr, cmdlinePtr, nil, nil, true,
		windows.CREATE_SUSPENDED|windows.CREATE_UNICODE_ENVIRONMENT|windows.EXTENDED_STARTUPINFO_PRESENT,
		&envBlock[0], dirPtr, &si.StartupInfo, &pi)
	closeStd()
	if err != nil {
		closeReads()
		return nil, fmt.Errorf("挂起创建进程失败: %w", err)
	}

	proc, thread, pid := pi.Process, pi.Thread, pi.ProcessId
	var jobHandle windows.Handle
	fail := func(cause error) (*suspendedProc, error) {
		_ = windows.TerminateProcess(proc, 1)
		_, _ = windows.WaitForSingleObject(proc, 5000)
		_ = windows.CloseHandle(proc)
		_ = windows.CloseHandle(thread)
		if jobHandle != 0 {
			_ = windows.CloseHandle(jobHandle)
		}
		_ = stdoutR.Close()
		_ = stderrR.Close()
		return nil, cause
	}

	jobHandle, err = windows.CreateJobObject(nil, nil)
	if err != nil {
		return fail(fmt.Errorf("创建子作业失败: %w", err))
	}
	var limits windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
	if _, err := windows.SetInformationJobObject(jobHandle, windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&limits)), uint32(unsafe.Sizeof(limits))); err != nil {
		return fail(fmt.Errorf("设置子作业失败: %w", err))
	}
	if err := windows.AssignProcessToJobObject(jobHandle, proc); err != nil {
		return fail(fmt.Errorf("挂起进程入子作业失败: %w", err))
	}
	if ok, err := isProcessInJob(proc, jobHandle); err != nil || !ok {
		return fail(fmt.Errorf("确认子作业成员关系失败: in_job=%v err=%v", ok, err))
	}
	if ok, err := isProcessInJob(proc, s.plat.parentJob); err != nil || !ok {
		return fail(fmt.Errorf("确认父作业成员关系失败: in_job=%v err=%v", ok, err))
	}
	var creation, exitTime, kernelTime, userTime windows.Filetime
	if err := windows.GetProcessTimes(proc, &creation, &exitTime, &kernelTime, &userTime); err != nil {
		return fail(fmt.Errorf("读取进程创建时间失败: %w", err))
	}
	creationRaw := filetimeBits(creation)
	if creationRaw == 0 {
		return fail(errors.New("进程创建时间为 0，拒绝落基线"))
	}
	baselineID := protocol.NewID()
	if err := s.store.AppendSpawnBaseline(shellstore.SpawnBaseline{
		BaselineID:          baselineID,
		Work:                j.trace,
		CallID:              j.callID,
		JobID:               j.item,
		ShellInstanceID:     s.shellInstanceID,
		PID:                 pid,
		CreationFiletimeRaw: creationRaw,
		CapturedAt:          time.Now().UTC().Format(time.RFC3339Nano),
		JobMemberRecorded:   true,
	}); err != nil {
		return fail(fmt.Errorf("提交 spawn 基线失败: %w", err))
	}
	return &suspendedProc{
		pid:        pid,
		process:    proc,
		thread:     thread,
		job:        jobHandle,
		baselineID: baselineID,
		stdoutR:    stdoutR,
		stderrR:    stderrR,
	}, nil
}

func (s *Server) runProcess(ctx context.Context, j *job, exe string, args []string, stdout, stderr io.Writer) processRun {
	sp, err := s.prepareSuspendedCommand(j, exe, args)
	if err != nil {
		return processRun{startErr: err}
	}
	stdoutDone := make(chan error, 1)
	stderrDone := make(chan error, 1)
	go func() {
		_, err := io.Copy(stdout, sp.stdoutR)
		stdoutDone <- err
	}()
	go func() {
		_, err := io.Copy(stderr, sp.stderrR)
		stderrDone <- err
	}()
	if err := sp.resumeThread(); err != nil {
		sp.terminateAndClose()
		<-stdoutDone
		<-stderrDone
		return processRun{startErr: fmt.Errorf("%w（基线 %s 已保留）", err, sp.baselineID)}
	}
	return s.waitWindowsProcess(ctx, sp, stdoutDone, stderrDone)
}

func terminateWindowsProcess(process windows.Handle, pid uint32) error {
	p, err := os.FindProcess(int(pid))
	if err != nil || p == nil {
		return fmt.Errorf("终止进程 %d 失败: %v", pid, err)
	}
	defer func() { _ = p.Release() }()
	killErr := killProcessTree(p)
	if killErr != nil {
		if ev, waitErr := windows.WaitForSingleObject(process, 0); waitErr == nil && ev == windows.WAIT_OBJECT_0 {
			return os.ErrProcessDone
		}
	}
	return killErr
}

func (s *Server) waitWindowsProcess(ctx context.Context, sp *suspendedProc, stdoutDone, stderrDone <-chan error) processRun {
	signaledCh := make(chan uint32, 1)
	go func() {
		ev, err := windows.WaitForSingleObject(sp.process, windows.INFINITE)
		if err != nil {
			signaledCh <- windowsWaitFailedEvt
			return
		}
		signaledCh <- ev
	}()

	var killErr error
	var waitEvent uint32
	select {
	case waitEvent = <-signaledCh:
	case <-ctx.Done():
		if ev, waitErr := windows.WaitForSingleObject(sp.process, 0); waitErr == nil && ev == windows.WAIT_OBJECT_0 {
			waitEvent = windows.WAIT_OBJECT_0
			killErr = os.ErrProcessDone
		} else {
			killErr = terminateWindowsProcess(sp.process, sp.pid)
		}
		timer := time.NewTimer(waitDelay)
		select {
		case waitEvent = <-signaledCh:
			timer.Stop()
		case <-timer.C:
			if sp.job != 0 {
				_ = windows.TerminateJobObject(sp.job, 1)
			} else {
				_ = windows.TerminateProcess(sp.process, 1)
			}
			select {
			case waitEvent = <-signaledCh:
			case <-time.After(2 * time.Second):
			}
		}
	}

	exited := false
	var waitErr error
	if waitEvent == windows.WAIT_OBJECT_0 {
		exited = true
		var exitCode uint32
		codeErr := windows.GetExitCodeProcess(sp.process, &exitCode)
		var creation, exitTime, kernelTime, userTime windows.Filetime
		timesErr := windows.GetProcessTimes(sp.process, &creation, &exitTime, &kernelTime, &userTime)
		exitRaw := filetimeBits(exitTime)
		ev0, ev0Err := windows.WaitForSingleObject(sp.process, 0)
		confirmed := (ev0Err == nil && ev0 == windows.WAIT_OBJECT_0) || (timesErr == nil && exitRaw != 0)
		if codeErr == nil && timesErr == nil && confirmed {
			if _, err := s.store.AppendProcessReading(shellstore.ProcessReading{
				BaselineID:          sp.baselineID,
				ExitCode:            exitCode,
				ExitTimeFiletimeRaw: exitRaw,
				CapturedAt:          time.Now().UTC().Format(time.RFC3339Nano),
				Observer:            s.shellInstanceID,
			}); err != nil {
				s.logger.Printf("L2 缺口: 进程 %d（baseline=%s）退出读数持久化失败，不补造读数: %v", sp.pid, sp.baselineID, err)
			}
		} else {
			s.logger.Printf("L2 缺口: 进程 %d（baseline=%s）未能确认最终退出读数，不补造读数: codeErr=%v timesErr=%v confirmed=%v exitTime=0x%016x",
				sp.pid, sp.baselineID, codeErr, timesErr, confirmed, exitRaw)
		}
		if codeErr != nil {
			waitErr = fmt.Errorf("读取最终退出码失败: %w", codeErr)
		} else if exitCode != 0 {
			waitErr = &windowsExitError{code: exitCode}
		}
	} else {
		s.logger.Printf("L2 缺口: 进程 %d（baseline=%s）未能确认退出，不补造读数: wait=0x%x", sp.pid, sp.baselineID, waitEvent)
		waitErr = fmt.Errorf("等待进程 %d 退出失败（wait=0x%x）", sp.pid, waitEvent)
	}

	timer := time.NewTimer(waitDelay)
	for stdoutDone != nil || stderrDone != nil {
		select {
		case <-stdoutDone:
			stdoutDone = nil
		case <-stderrDone:
			stderrDone = nil
		case <-timer.C:
			_ = sp.stdoutR.Close()
			_ = sp.stderrR.Close()
			if stdoutDone != nil {
				<-stdoutDone
				stdoutDone = nil
			}
			if stderrDone != nil {
				<-stderrDone
				stderrDone = nil
			}
		}
	}
	timer.Stop()
	_ = sp.stdoutR.Close()
	_ = sp.stderrR.Close()
	if sp.process != 0 {
		_ = windows.CloseHandle(sp.process)
		sp.process = 0
	}
	if sp.job != 0 {
		_ = windows.CloseHandle(sp.job)
		sp.job = 0
	}
	return processRun{started: true, waitErr: waitErr, killErr: killErr, exited: exited}
}
