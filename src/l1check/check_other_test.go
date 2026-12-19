//go:build !windows

package l1check

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

const windowsOnlyNotApplicable = "不适用：Windows 专属的真实内核 L1 查询用例；POSIX 不提供 L1 保证"

func TestWindowsRealExitedClosedNotPresentNow(t *testing.T) {
	t.Skip(windowsOnlyNotApplicable)
}

func TestWindowsRealExitedReopenableAndAlive(t *testing.T) {
	t.Skip(windowsOnlyNotApplicable)
}

func TestWindowsRealWrongCreationBitsNotOriginal(t *testing.T) {
	t.Skip(windowsOnlyNotApplicable)
}

func TestWindowsRealExit259VsAlive259(t *testing.T) {
	t.Skip(windowsOnlyNotApplicable)
}

func TestPOSIXQueryUnsupportedNoGuarantee(t *testing.T) {
	if Supported() {
		t.Fatal("非 Windows 构建不应报告支持 L1")
	}
	baseline := &Baseline{
		BaselineID:          "posix-no-guarantee",
		PID:                 1,
		CreationFiletimeRaw: 0x01DC5B8C12345679,
		JobMemberRecorded:   true,
	}
	before := time.Now().UTC()
	res := Query(baseline)
	after := time.Now().UTC()
	if res.Conclusion != ConclusionUnsupportedNoGuarantee {
		t.Fatalf("POSIX 查询结论=%s want=%s", res.Conclusion, ConclusionUnsupportedNoGuarantee)
	}
	if res.SameAccountWindowsPrecondition {
		t.Fatal("POSIX 不应附同账号 Windows 前置或 L1 保证标识")
	}
	if res.BaselineCreationFiletimeRaw != 0 || res.ObservedCreationFiletimeRaw != 0 || res.ObservedExitTimeFiletimeRaw != 0 {
		t.Fatalf("POSIX 不应假装有基线/观测位型: %+v", res)
	}
	if res.OpenLastErrorRaw != 0 || res.TimesLastErrorRaw != 0 || res.WaitRaw != 0 || res.WaitLastErrorRaw != 0 {
		t.Fatalf("POSIX 不应假装有内核原始码: %+v", res)
	}
	if res.QueriedAt.IsZero() || res.QueriedAt.Location() != time.UTC {
		t.Fatalf("POSIX 查询时间应为非零 UTC: %v", res.QueriedAt)
	}
	if res.QueriedAt.Before(before.Add(-time.Second)) || res.QueriedAt.After(after.Add(time.Second)) {
		t.Fatalf("POSIX 查询时间超出范围: %v not in [%v,%v]", res.QueriedAt, before, after)
	}
	data, err := json.Marshal(res)
	if err != nil {
		t.Fatalf("序列化 POSIX 结果失败: %v", err)
	}
	if !strings.Contains(string(data), `"conclusion":"unsupported_no_guarantee"`) {
		t.Fatalf("POSIX JSON 应带不支持/无保证标识: %s", data)
	}
	t.Logf("E11 POSIX l1check 查询: %s", data)
}
