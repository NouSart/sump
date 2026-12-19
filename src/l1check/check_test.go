package l1check

import (
	"testing"
	"time"
)

type fakeKernel struct {
	openHandle  uintptr
	openErr     uint32
	creationRaw uint64
	exitRaw     uint64
	timesFail   bool
	timesErr    uint32
	waitRaw     uint32
	waitErr     uint32

	openCalls  int
	openAccess uint32
	inherit    bool
	openPID    uint32
	timesCalls int
	timesH     uintptr
	waitCalls  int
	waitH      uintptr
	waitMillis uint32
	closeCalls int
	closed     []uintptr
	order      []string
}

func (f *fakeKernel) OpenProcess(access uint32, inheritHandle bool, pid uint32) (uintptr, uint32) {
	f.openCalls++
	f.openAccess = access
	f.inherit = inheritHandle
	f.openPID = pid
	f.order = append(f.order, "open")
	return f.openHandle, f.openErr
}

func (f *fakeKernel) GetProcessTimes(handle uintptr) (uint64, uint64, bool, uint32) {
	f.timesCalls++
	f.timesH = handle
	f.order = append(f.order, "times")
	if f.timesFail {
		return 0, 0, false, f.timesErr
	}
	return f.creationRaw, f.exitRaw, true, f.timesErr
}

func (f *fakeKernel) WaitForSingleObject(handle uintptr, timeoutMillis uint32) (uint32, uint32) {
	f.waitCalls++
	f.waitH = handle
	f.waitMillis = timeoutMillis
	f.order = append(f.order, "wait")
	return f.waitRaw, f.waitErr
}

func (f *fakeKernel) CloseHandle(handle uintptr) uint32 {
	f.closeCalls++
	f.closed = append(f.closed, handle)
	f.order = append(f.order, "close")
	return 0
}

func fakeBaseline() *Baseline {
	return &Baseline{
		BaselineID:          "base-fake",
		PID:                 4321,
		CreationFiletimeRaw: 0x01DC5B8C12345679,
		JobMemberRecorded:   true,
	}
}

var fakeNow = time.Date(2026, 12, 19, 6, 30, 0, 123456789, time.FixedZone("UTC-8", -8*3600))

func checkOpenArgs(t *testing.T, f *fakeKernel, pid uint32) {
	t.Helper()
	if f.openCalls != 1 {
		t.Fatalf("OpenProcess 调用次数 = %d, want 1", f.openCalls)
	}
	if f.openAccess != 0x101000 {
		t.Fatalf("OpenProcess access = %#x, want 0x101000", f.openAccess)
	}
	if f.inherit {
		t.Fatal("OpenProcess inheritHandle 应为 false")
	}
	if f.openPID != pid {
		t.Fatalf("OpenProcess pid = %d, want %d", f.openPID, pid)
	}
}

func TestQueryOpenProcessErrorCodeTable(t *testing.T) {
	cases := []struct {
		name    string
		lastErr uint32
		want    Conclusion
	}{
		{"E04_87_with_baseline_not_present_now", 87, ConclusionNotPresentNow},
		{"E05_5_access_denied_unknown", 5, ConclusionUnknown},
		{"E05_other_1_unknown", 1, ConclusionUnknown},
		{"E05_other_2_unknown", 2, ConclusionUnknown},
		{"E05_other_6_unknown", 6, ConclusionUnknown},
		{"E05_other_50_unknown", 50, ConclusionUnknown},
		{"E05_other_122_unknown", 122, ConclusionUnknown},
		{"E05_other_1008_unknown", 1008, ConclusionUnknown},
		{"E05_other_65535_unknown", 65535, ConclusionUnknown},
		{"E05_other_4294967295_unknown", 0xFFFFFFFF, ConclusionUnknown},
		{"E05_zero_with_null_handle_unknown", 0, ConclusionUnknown},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			base := fakeBaseline()
			f := &fakeKernel{openHandle: 0, openErr: tc.lastErr, order: []string{}}
			res := queryWith(f, base, fakeNow)
			if res.Conclusion != tc.want {
				t.Fatalf("OpenProcess lastError=%d 结论=%s want=%s", tc.lastErr, res.Conclusion, tc.want)
			}
			checkOpenArgs(t, f, base.PID)
			if res.OpenLastErrorRaw != tc.lastErr {
				t.Fatalf("open_last_error_raw=%d want=%d", res.OpenLastErrorRaw, tc.lastErr)
			}
			if res.BaselineCreationFiletimeRaw != FiletimeRaw(base.CreationFiletimeRaw) {
				t.Fatalf("baseline 创建位型未原样保留: %s", res.BaselineCreationFiletimeRaw)
			}
			if !res.SameAccountWindowsPrecondition {
				t.Fatal("同账号 Windows 前置标记应为 true")
			}
			if res.ObservedCreationFiletimeRaw != 0 || res.ObservedExitTimeFiletimeRaw != 0 ||
				res.TimesLastErrorRaw != 0 || res.WaitRaw != 0 || res.WaitLastErrorRaw != 0 {
				t.Fatalf("OpenProcess 失败时不应有后续观测: %+v", res)
			}
			if f.timesCalls != 0 || f.waitCalls != 0 || f.closeCalls != 0 {
				t.Fatalf("OpenProcess 失败时不应调用 times/wait/close: %+v", f)
			}
			if !res.QueriedAt.Equal(fakeNow.UTC()) || res.QueriedAt.Location() != time.UTC {
				t.Fatalf("查询时间应为 UTC 当前时刻: %v want %v", res.QueriedAt, fakeNow.UTC())
			}
		})
	}
}

func TestQueryNoBaselineNeverOpensOrJudgesDead(t *testing.T) {
	cases := []struct {
		name string
		b    *Baseline
	}{
		{"nil_baseline", nil},
		{"zero_struct", &Baseline{}},
		{"empty_id", &Baseline{PID: 4321, CreationFiletimeRaw: 1}},
		{"blank_id", &Baseline{BaselineID: "   ", PID: 4321, CreationFiletimeRaw: 1}},
		{"pid_zero", &Baseline{BaselineID: "b", PID: 0, CreationFiletimeRaw: 1}},
		{"creation_zero", &Baseline{BaselineID: "b", PID: 4321, CreationFiletimeRaw: 0}},
	}
	for _, tc := range cases {
		for _, openErr := range []uint32{87, 5} {
			f := &fakeKernel{openHandle: 0, openErr: openErr}
			res := queryWith(f, tc.b, fakeNow)
			if res.Conclusion != ConclusionUnknownNoBaseline {
				t.Fatalf("%s OpenProcess=%d 结论=%s want=unknown_no_baseline", tc.name, openErr, res.Conclusion)
			}
			if res.SameAccountWindowsPrecondition {
				t.Fatalf("%s 不应声称同账号 Windows 前置成立", tc.name)
			}
			if res.BaselineCreationFiletimeRaw != 0 || res.ObservedCreationFiletimeRaw != 0 || res.ObservedExitTimeFiletimeRaw != 0 {
				t.Fatalf("%s 无基线不应带位型: %+v", tc.name, res)
			}
			if f.openCalls != 0 || f.timesCalls != 0 || f.waitCalls != 0 || f.closeCalls != 0 {
				t.Fatalf("%s 无基线不应触碰进程: %+v", tc.name, f)
			}
			if res.QueriedAt.IsZero() {
				t.Fatalf("%s 应带查询时间", tc.name)
			}
		}
	}
}

func TestQueryOpenSuccessCreationMismatchIsNotOriginal(t *testing.T) {
	base := fakeBaseline()
	diffs := []uint64{
		base.CreationFiletimeRaw ^ 1,
		base.CreationFiletimeRaw + 1,
		base.CreationFiletimeRaw ^ (uint64(1) << 63),
		0,
	}
	for _, observed := range diffs {
		for _, waitRaw := range []uint32{waitObject0, waitTimeout} {
			f := &fakeKernel{
				openHandle:  0x77,
				creationRaw: observed,
				exitRaw:     0x01DC5B8C99999999,
				waitRaw:     waitRaw,
				order:       []string{},
			}
			res := queryWith(f, base, fakeNow)
			if res.Conclusion != ConclusionNotOriginalProcessNow {
				t.Fatalf("observed=%#x wait=%#x 结论=%s want=not_original_process_now", observed, waitRaw, res.Conclusion)
			}
			if res.ObservedCreationFiletimeRaw != FiletimeRaw(observed) ||
				res.ObservedExitTimeFiletimeRaw != FiletimeRaw(0x01DC5B8C99999999) {
				t.Fatalf("本次观测位型未原样记录: %+v", res)
			}
			if res.BaselineCreationFiletimeRaw != FiletimeRaw(base.CreationFiletimeRaw) {
				t.Fatalf("基线位型被改动: %+v", res)
			}
			if f.timesCalls != 1 || f.waitCalls != 0 || f.closeCalls != 1 || f.closed[0] != 0x77 {
				t.Fatalf("CreationTime 不等时不应继续等待且必须关闭句柄: %+v", f)
			}
			if got := f.order; len(got) != 3 || got[0] != "open" || got[1] != "times" || got[2] != "close" {
				t.Fatalf("调用顺序不符: %v", got)
			}
		}
	}
}

func TestQueryOpenSuccessCreationEqualDecisionTable(t *testing.T) {
	base := fakeBaseline()
	cases := []struct {
		name    string
		exitRaw uint64
		waitRaw uint32
		waitErr uint32
		want    Conclusion
	}{
		{"E06_alive_exit0_wait_timeout", 0, waitTimeout, 0, ConclusionOriginalAliveAtQuery},
		{"E06_exited_exit_nonzero_wait_object0", 0x01DC5B8C99999999, waitObject0, 0, ConclusionOriginalExitedAtQuery},
		{"contradiction_exit_nonzero_wait_timeout", 0x01DC5B8C99999999, waitTimeout, 0, ConclusionUnknown},
		{"contradiction_exit0_wait_object0", 0, waitObject0, 0, ConclusionUnknown},
		{"wait_failed_exit0", 0, waitFailed, 5, ConclusionUnknown},
		{"wait_failed_exit_nonzero", 0x01DC5B8C99999999, waitFailed, 5, ConclusionUnknown},
		{"wait_abandoned_exit0", 0, 0x80, 0, ConclusionUnknown},
		{"wait_abandoned_exit_nonzero", 0x01DC5B8C99999999, 0x80, 0, ConclusionUnknown},
		{"wait_other_exit_nonzero", 0x01DC5B8C99999999, 12345, 0, ConclusionUnknown},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeKernel{
				openHandle:  0x99,
				creationRaw: base.CreationFiletimeRaw,
				exitRaw:     tc.exitRaw,
				waitRaw:     tc.waitRaw,
				waitErr:     tc.waitErr,
				order:       []string{},
			}
			res := queryWith(f, base, fakeNow)
			if res.Conclusion != tc.want {
				t.Fatalf("exit=%#x wait=%#x waitErr=%d 结论=%s want=%s", tc.exitRaw, tc.waitRaw, tc.waitErr, res.Conclusion, tc.want)
			}
			checkOpenArgs(t, f, base.PID)
			if f.timesCalls != 1 || f.timesH != 0x99 || f.waitCalls != 1 || f.waitH != 0x99 || f.waitMillis != 0 {
				t.Fatalf("应使用同一句柄做 GetProcessTimes 与零超时等待: %+v", f)
			}
			if f.closeCalls != 1 || len(f.closed) != 1 || f.closed[0] != 0x99 {
				t.Fatalf("核查器应关闭自己的句柄一次: %+v", f)
			}
			if got := f.order; len(got) != 4 || got[0] != "open" || got[1] != "times" || got[2] != "wait" || got[3] != "close" {
				t.Fatalf("调用顺序不符: %v", got)
			}
			if res.ObservedCreationFiletimeRaw != FiletimeRaw(base.CreationFiletimeRaw) ||
				res.ObservedExitTimeFiletimeRaw != FiletimeRaw(tc.exitRaw) {
				t.Fatalf("观测位型不符: %+v", res)
			}
			if res.WaitRaw != tc.waitRaw || res.WaitLastErrorRaw != tc.waitErr || res.TimesLastErrorRaw != 0 || res.OpenLastErrorRaw != 0 {
				t.Fatalf("原始码记录不符: %+v", res)
			}
			if res.BaselineCreationFiletimeRaw != FiletimeRaw(base.CreationFiletimeRaw) || !res.SameAccountWindowsPrecondition {
				t.Fatalf("基线位型或前置标记不符: %+v", res)
			}
		})
	}
}

func TestQueryGetProcessTimesFailureIsUnknown(t *testing.T) {
	base := fakeBaseline()
	for _, code := range []uint32{5, 6, 87, 1008, 0} {
		f := &fakeKernel{openHandle: 0x42, timesFail: true, timesErr: code, order: []string{}}
		res := queryWith(f, base, fakeNow)
		if res.Conclusion != ConclusionUnknown {
			t.Fatalf("GetProcessTimes 失败 lastError=%d 结论=%s want=unknown", code, res.Conclusion)
		}
		if res.TimesLastErrorRaw != code || res.OpenLastErrorRaw != 0 || res.WaitRaw != 0 || res.WaitLastErrorRaw != 0 {
			t.Fatalf("原始码不符: %+v", res)
		}
		if res.ObservedCreationFiletimeRaw != 0 || res.ObservedExitTimeFiletimeRaw != 0 {
			t.Fatalf("GetProcessTimes 失败不应带观测位型: %+v", res)
		}
		if res.BaselineCreationFiletimeRaw != FiletimeRaw(base.CreationFiletimeRaw) || !res.SameAccountWindowsPrecondition {
			t.Fatalf("基线位型或前置标记不符: %+v", res)
		}
		if f.timesCalls != 1 || f.waitCalls != 0 || f.closeCalls != 1 || f.closed[0] != 0x42 {
			t.Fatalf("GetProcessTimes 失败时应关闭句柄且不等待: %+v", f)
		}
		if got := f.order; len(got) != 3 || got[0] != "open" || got[1] != "times" || got[2] != "close" {
			t.Fatalf("调用顺序不符: %v", got)
		}
	}
}

func TestQuerySuccessWithStaleTimesLastErrorStillClassifiedByOK(t *testing.T) {
	base := fakeBaseline()
	f := &fakeKernel{
		openHandle:  0x66,
		creationRaw: base.CreationFiletimeRaw,
		exitRaw:     0x01DC5B8C99999999,
		timesErr:    6,
		waitRaw:     waitObject0,
		order:       []string{},
	}
	res := queryWith(f, base, fakeNow)
	if res.Conclusion != ConclusionOriginalExitedAtQuery {
		t.Fatalf("GetProcessTimes 成功时不应把陈旧的 lastError 当失败，结论=%s", res.Conclusion)
	}
	if res.TimesLastErrorRaw != 6 {
		t.Fatalf("times_last_error_raw 应原样记录 6，实际 %d", res.TimesLastErrorRaw)
	}
	if f.closeCalls != 1 || f.closed[0] != 0x66 {
		t.Fatalf("应关闭打开的句柄 0x66: %+v", f)
	}
}

func TestQuerySuccessWithStaleOpenLastErrorStillClassifiedByHandle(t *testing.T) {
	base := fakeBaseline()
	f := &fakeKernel{
		openHandle:  0x55,
		openErr:     5,
		creationRaw: base.CreationFiletimeRaw,
		exitRaw:     0x01DC5B8C99999999,
		waitRaw:     waitObject0,
		order:       []string{},
	}
	res := queryWith(f, base, fakeNow)
	if res.Conclusion != ConclusionOriginalExitedAtQuery {
		t.Fatalf("句柄非零时不应按 lastError 分类，结论=%s", res.Conclusion)
	}
	if res.OpenLastErrorRaw != 5 {
		t.Fatalf("open_last_error_raw 应原样记录 5，实际 %d", res.OpenLastErrorRaw)
	}
	if f.closeCalls != 1 || f.closed[0] != 0x55 {
		t.Fatalf("应关闭打开的句柄 0x55: %+v", f)
	}
}

func TestQueryUnknownOutcomesStillCloseHandle(t *testing.T) {
	base := fakeBaseline()
	f := &fakeKernel{
		openHandle:  0x1234,
		creationRaw: base.CreationFiletimeRaw,
		exitRaw:     0,
		waitRaw:     waitFailed,
		waitErr:     5,
		order:       []string{},
	}
	res := queryWith(f, base, fakeNow)
	if res.Conclusion != ConclusionUnknown {
		t.Fatalf("Wait 失败应得 unknown，实际 %s", res.Conclusion)
	}
	if f.closeCalls != 1 || f.closed[0] != 0x1234 {
		t.Fatalf("unknown 路径也必须关闭句柄: %+v", f)
	}
	if res.WaitRaw != waitFailed || res.WaitLastErrorRaw != 5 {
		t.Fatalf("wait 原始码不符: %+v", res)
	}
}
