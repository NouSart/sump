//go:build !windows

package main

import (
	"bytes"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/NouSart/sump/l1check"
)

func TestCLIWindowsQuery(t *testing.T) {
	t.Skip("不适用：Windows 专属的真实内核 L1 查询命令行用例；POSIX 不提供 L1 保证")
}

func TestCLIPOSIXUnsupportedNoGuarantee(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "no-such-dir", "shell.db")
	args := []string{"-db", missing, "-baseline", "posix-baseline"}
	var stdout, stderr bytes.Buffer
	started := time.Now().UTC()
	code := run(args, &stdout, &stderr)
	finished := time.Now().UTC()
	if code != 0 || stderr.Len() != 0 {
		t.Fatalf("POSIX CLI 应正常返回无保证 JSON: exit=%d stderr=%q", code, stderr.String())
	}
	var res l1check.Result
	if err := json.Unmarshal(stdout.Bytes(), &res); err != nil {
		t.Fatalf("POSIX CLI 输出不是合法 JSON: %v\n%s", err, stdout.String())
	}
	if res.Conclusion != l1check.ConclusionUnsupportedNoGuarantee {
		t.Fatalf("POSIX CLI 结论=%s want=unsupported_no_guarantee", res.Conclusion)
	}
	if res.SameAccountWindowsPrecondition {
		t.Fatal("POSIX CLI 不应附 L1 保证标识")
	}
	if res.BaselineCreationFiletimeRaw != 0 || res.ObservedCreationFiletimeRaw != 0 || res.ObservedExitTimeFiletimeRaw != 0 ||
		res.OpenLastErrorRaw != 0 || res.TimesLastErrorRaw != 0 || res.WaitRaw != 0 || res.WaitLastErrorRaw != 0 {
		t.Fatalf("POSIX CLI 不应假装有观测: %+v", res)
	}
	if res.QueriedAt.Before(started.Add(-time.Second)) || res.QueriedAt.After(finished.Add(time.Second)) {
		t.Fatalf("POSIX CLI 查询时间超出范围: %v", res.QueriedAt)
	}
	t.Logf("E11 POSIX CLI 输出: %s", strings.Join(strings.Fields(stdout.String()), " "))
}
