// Package l1check 是 shell 私有库 spawn_baselines 的独立只读 L1 事后核查器：
// 只做当前时刻的 Windows 内核读数与已存基线比对，不写库、不终止进程、不读取 L2 退出读数。
package l1check

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

const (
	processQueryAccess = 0x101000
	waitObject0        = 0x00000000
	waitTimeout        = 0x00000102
	waitFailed         = 0xFFFFFFFF
	errorInvalidParam  = 87
)

type kernelAPI interface {
	OpenProcess(access uint32, inheritHandle bool, pid uint32) (handle uintptr, lastError uint32)
	GetProcessTimes(handle uintptr) (creationRaw uint64, exitRaw uint64, ok bool, lastError uint32)
	WaitForSingleObject(handle uintptr, timeoutMillis uint32) (waitResult uint32, lastError uint32)
	CloseHandle(handle uintptr) (lastError uint32)
}

type FiletimeRaw uint64

func (f FiletimeRaw) String() string {
	return fmt.Sprintf("0x%016x", uint64(f))
}

func (f FiletimeRaw) MarshalJSON() ([]byte, error) {
	return []byte(`"` + f.String() + `"`), nil
}

func (f *FiletimeRaw) UnmarshalJSON(data []byte) error {
	s := strings.TrimSpace(string(data))
	if len(s) < 2 || s[0] != '"' || s[len(s)-1] != '"' {
		return fmt.Errorf("FILETIME 位型应为带引号的十六进制串: %s", s)
	}
	raw := s[1 : len(s)-1]
	raw = strings.TrimPrefix(strings.TrimPrefix(raw, "0x"), "0X")
	v, err := strconv.ParseUint(raw, 16, 64)
	if err != nil {
		return fmt.Errorf("FILETIME 位型无法解析: %s", s)
	}
	*f = FiletimeRaw(v)
	return nil
}

// Result 是 L1 查询的全部返回：只有结论、原始位型与原始错误码，没有退出码；
// ObservedExitTimeFiletimeRaw 仅是本次打开句柄时读到的时间位型，不是可独立引用的 L2 最终退出时间。
type Result struct {
	Conclusion                     Conclusion  `json:"conclusion"`
	BaselineCreationFiletimeRaw    FiletimeRaw `json:"baseline_creation_filetime_raw"`
	ObservedCreationFiletimeRaw    FiletimeRaw `json:"observed_creation_filetime_raw"`
	ObservedExitTimeFiletimeRaw    FiletimeRaw `json:"observed_exit_time_filetime_raw"`
	OpenLastErrorRaw               uint32      `json:"open_last_error_raw"`
	TimesLastErrorRaw              uint32      `json:"times_last_error_raw"`
	WaitRaw                        uint32      `json:"wait_raw"`
	WaitLastErrorRaw               uint32      `json:"wait_last_error_raw"`
	SameAccountWindowsPrecondition bool        `json:"same_account_windows_precondition"`
	QueriedAt                      time.Time   `json:"queried_at"`
}

func queryWith(k kernelAPI, baseline *Baseline, now time.Time) Result {
	r := Result{QueriedAt: now.UTC()}
	if !baseline.valid() {
		r.Conclusion = ConclusionUnknownNoBaseline
		return r
	}
	r.BaselineCreationFiletimeRaw = FiletimeRaw(baseline.CreationFiletimeRaw)
	r.SameAccountWindowsPrecondition = true

	handle, openErr := k.OpenProcess(processQueryAccess, false, baseline.PID)
	r.OpenLastErrorRaw = openErr
	if handle == 0 {
		if openErr == errorInvalidParam {
			r.Conclusion = ConclusionNotPresentNow
			return r
		}
		r.Conclusion = ConclusionUnknown
		return r
	}
	defer k.CloseHandle(handle)

	creationRaw, exitRaw, timesOK, timesErr := k.GetProcessTimes(handle)
	r.TimesLastErrorRaw = timesErr
	if !timesOK {
		r.Conclusion = ConclusionUnknown
		return r
	}
	r.ObservedCreationFiletimeRaw = FiletimeRaw(creationRaw)
	r.ObservedExitTimeFiletimeRaw = FiletimeRaw(exitRaw)
	if creationRaw != baseline.CreationFiletimeRaw {
		r.Conclusion = ConclusionNotOriginalProcessNow
		return r
	}

	wait, waitErr := k.WaitForSingleObject(handle, 0)
	r.WaitRaw = wait
	r.WaitLastErrorRaw = waitErr
	switch {
	case wait == waitFailed:
		r.Conclusion = ConclusionUnknown
	case exitRaw != 0 && wait == waitObject0:
		r.Conclusion = ConclusionOriginalExitedAtQuery
	case exitRaw == 0 && wait == waitTimeout:
		r.Conclusion = ConclusionOriginalAliveAtQuery
	default:
		r.Conclusion = ConclusionUnknown
	}
	return r
}
