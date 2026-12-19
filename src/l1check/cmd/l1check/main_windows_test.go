//go:build windows

package main

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"unsafe"

	"github.com/NouSart/sump/l1check"
	_ "modernc.org/sqlite"
)

type winFiletime struct {
	low  uint32
	high uint32
}

func currentProcessCreationRaw(t *testing.T) uint64 {
	t.Helper()
	kernel32 := syscall.NewLazyDLL("kernel32.dll")
	getProcessTimes := kernel32.NewProc("GetProcessTimes")
	var creation, exit, kernel, user winFiletime
	r1, _, e := getProcessTimes.Call(^uintptr(0),
		uintptr(unsafe.Pointer(&creation)),
		uintptr(unsafe.Pointer(&exit)),
		uintptr(unsafe.Pointer(&kernel)),
		uintptr(unsafe.Pointer(&user)))
	if r1 == 0 {
		t.Fatalf("GetProcessTimes(当前进程) 失败: %v", e)
	}
	return uint64(creation.high)<<32 | uint64(creation.low)
}

func writeCLIFixtureDB(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "data", "shell.db")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("创建 CLI 夹具库失败: %v", err)
	}
	defer func() { _ = db.Close() }()
	schema := `CREATE TABLE spawn_baselines (
  baseline_id             TEXT PRIMARY KEY,
  work                    TEXT NOT NULL DEFAULT '',
  call_id                 TEXT NOT NULL DEFAULT '',
  job_id                  TEXT NOT NULL,
  shell_instance_id       TEXT NOT NULL,
  pid                     INTEGER NOT NULL CHECK (pid > 0 AND pid <= 4294967295),
  creation_filetime_raw   INTEGER NOT NULL CHECK (creation_filetime_raw <> 0),
  captured_at             TEXT NOT NULL,
  job_member_recorded     INTEGER NOT NULL CHECK (job_member_recorded = 1)
);`
	if _, err := db.Exec(schema); err != nil {
		t.Fatalf("创建 CLI 夹具表失败: %v", err)
	}
	actual := currentProcessCreationRaw(t)
	insert := `INSERT INTO spawn_baselines(baseline_id, work, call_id, job_id, shell_instance_id, pid,
		creation_filetime_raw, captured_at, job_member_recorded) VALUES(?,?,?,?,?,?,?,?,1)`
	if _, err := db.Exec(insert, "cli-alive", "w", "c", "j", "s", int64(os.Getpid()), int64(actual), "2026-12-19T00:00:00Z"); err != nil {
		t.Fatalf("写入存活基线失败: %v", err)
	}
	if _, err := db.Exec(insert, "cli-wrong-bits", "w", "c", "j", "s", int64(os.Getpid()), int64(actual^1), "2026-12-19T00:00:00Z"); err != nil {
		t.Fatalf("写入错位型基线失败: %v", err)
	}
	return path
}

func TestCLIWindowsQuery(t *testing.T) {
	path := writeCLIFixtureDB(t)
	actual := currentProcessCreationRaw(t)

	cases := []struct {
		name     string
		args     []string
		wantExit int
		check    func(t *testing.T, res l1check.Result, raw string)
	}{
		{
			name:     "current_process_alive",
			args:     []string{"-db", path, "-baseline", "cli-alive"},
			wantExit: 0,
			check: func(t *testing.T, res l1check.Result, raw string) {
				if res.Conclusion != l1check.ConclusionOriginalAliveAtQuery {
					t.Fatalf("结论=%s want original_alive_at_query", res.Conclusion)
				}
				if !res.SameAccountWindowsPrecondition {
					t.Fatal("前置标记应为 true")
				}
				if uint64(res.BaselineCreationFiletimeRaw) != actual || uint64(res.ObservedCreationFiletimeRaw) != actual {
					t.Fatalf("基线/观测创建位型不符: baseline=%s observed=%s actual=%s", res.BaselineCreationFiletimeRaw, res.ObservedCreationFiletimeRaw, l1check.FiletimeRaw(actual))
				}
				if res.ObservedExitTimeFiletimeRaw != 0 || res.WaitRaw != 0x102 || res.OpenLastErrorRaw != 0 || res.TimesLastErrorRaw != 0 {
					t.Fatalf("存活观测原始码/位型不符: %+v", res)
				}
				if res.QueriedAt.IsZero() {
					t.Fatal("应带查询时间")
				}
			},
		},
		{
			name:     "wrong_baseline_bits_not_original",
			args:     []string{"-db", path, "-baseline", "cli-wrong-bits"},
			wantExit: 0,
			check: func(t *testing.T, res l1check.Result, raw string) {
				if res.Conclusion != l1check.ConclusionNotOriginalProcessNow {
					t.Fatalf("结论=%s want not_original_process_now", res.Conclusion)
				}
				if uint64(res.BaselineCreationFiletimeRaw) != actual^1 || uint64(res.ObservedCreationFiletimeRaw) != actual {
					t.Fatalf("位型不符: %+v", res)
				}
				if !res.SameAccountWindowsPrecondition {
					t.Fatal("前置标记应为 true")
				}
			},
		},
		{
			name:     "missing_baseline_row",
			args:     []string{"-db", path, "-baseline", "no-such-baseline"},
			wantExit: 0,
			check: func(t *testing.T, res l1check.Result, raw string) {
				if res.Conclusion != l1check.ConclusionUnknownNoBaseline {
					t.Fatalf("结论=%s want unknown_no_baseline", res.Conclusion)
				}
				if res.SameAccountWindowsPrecondition {
					t.Fatal("无基线时前置标记应为 false")
				}
				if res.BaselineCreationFiletimeRaw != 0 || res.ObservedCreationFiletimeRaw != 0 {
					t.Fatalf("无基线不应带位型: %+v", res)
				}
			},
		},
		{
			name:     "empty_baseline_flag_no_db_access",
			args:     []string{"-db", filepath.Join(t.TempDir(), "missing.db"), "-baseline", ""},
			wantExit: 0,
			check: func(t *testing.T, res l1check.Result, raw string) {
				if res.Conclusion != l1check.ConclusionUnknownNoBaseline {
					t.Fatalf("结论=%s want unknown_no_baseline", res.Conclusion)
				}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			code := run(tc.args, &stdout, &stderr)
			if code != tc.wantExit {
				t.Fatalf("exit=%d want=%d stdout=%s stderr=%s", code, tc.wantExit, stdout.String(), stderr.String())
			}
			if stderr.Len() != 0 {
				t.Fatalf("不应有 stderr: %s", stderr.String())
			}
			var res l1check.Result
			if err := json.Unmarshal(stdout.Bytes(), &res); err != nil {
				t.Fatalf("CLI 输出不是合法 Result JSON: %v\n%s", err, stdout.String())
			}
			tc.check(t, res, stdout.String())
			t.Logf("CLI %s => %s", tc.name, strings.Join(strings.Fields(stdout.String()), " "))
		})
	}

	t.Run("missing_db_with_baseline_is_error", func(t *testing.T) {
		missing := filepath.Join(t.TempDir(), "missing", "shell.db")
		var stdout, stderr bytes.Buffer
		if code := run([]string{"-db", missing, "-baseline", "cli-alive"}, &stdout, &stderr); code != 1 {
			t.Fatalf("exit=%d want=1 stderr=%s", code, stderr.String())
		}
		if stdout.Len() != 0 || !strings.Contains(stderr.String(), "shell 库") {
			t.Fatalf("应报只读打开失败且无 stdout: stdout=%q stderr=%q", stdout.String(), stderr.String())
		}
		if _, err := os.Stat(missing); !os.IsNotExist(err) {
			t.Fatalf("CLI 不应创建缺失的库: %v", err)
		}
	})
	t.Run("missing_table_is_error", func(t *testing.T) {
		other := filepath.Join(t.TempDir(), "other.db")
		db, err := sql.Open("sqlite", other)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`CREATE TABLE unrelated (id INTEGER)`); err != nil {
			t.Fatal(err)
		}
		_ = db.Close()
		var stdout, stderr bytes.Buffer
		if code := run([]string{"-db", other, "-baseline", "x"}, &stdout, &stderr); code != 1 {
			t.Fatalf("exit=%d want=1 stderr=%s", code, stderr.String())
		}
		if stdout.Len() != 0 || !strings.Contains(stderr.String(), "spawn_baselines") {
			t.Fatalf("应报表缺失且无 stdout: stdout=%q stderr=%q", stdout.String(), stderr.String())
		}
	})
	t.Run("usage_errors", func(t *testing.T) {
		for _, args := range [][]string{{"-no-such-flag"}, {"extra-positional"}} {
			var stdout, stderr bytes.Buffer
			if code := run(args, &stdout, &stderr); code != 2 || stdout.Len() != 0 {
				t.Fatalf("args=%v exit=%d stdout=%q stderr=%q", args, code, stdout.String(), stderr.String())
			}
		}
		var stdout, stderr bytes.Buffer
		if code := run([]string{"-h"}, &stdout, &stderr); code != 0 {
			t.Fatalf("-h exit=%d want=0", code)
		}
	})
}

func TestCLIPOSIXUnsupportedNoGuarantee(t *testing.T) {
	t.Skip("不适用：POSIX 专属的无保证路径；本机为 Windows")
}
