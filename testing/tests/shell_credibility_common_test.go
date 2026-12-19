package tests

import (
	"database/sql"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/spv2"
	_ "modernc.org/sqlite"
)

type shellCredStack struct {
	dir      string
	dbPath   string
	root     string
	probe    *reportProbe
	caller   *spv2.Client
	token    string
	shellCmd *exec.Cmd
}

func startShellCredStack(t *testing.T, interpreter string) *shellCredStack {
	t.Helper()
	h := newAuthHarness(t)
	h.Enroll("settings-center", "shell", "e2e-approval", "e2e-observer")
	h.Bootstrap(t)
	centerURL := m1StrictCenter(t, h)
	m1StrictApproval(t, h)
	probe := startStrictReportProbe(t, h)

	dir := t.TempDir()
	root := filepath.Join(dir, "work")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	bin := buildService(t, "github.com/NouSart/sump/shell")
	port := freePort(t)
	shellURL := spv2URL(port)
	cmd := exec.Command(bin, append(h.Args("shell"),
		"-addr", fmt.Sprintf("127.0.0.1:%d", port),
		"-center", centerURL,
		"-root", root,
		"-shell", interpreter,
		"-approval", "e2e-approval",
	)...)
	cmd.Dir = dir
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stdout
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_, _ = cmd.Process.Wait()
	})
	waitWSReady(t, shellURL, 60*time.Second)
	h.WaitRosterHas(t, "shell", 60*time.Second)
	caller := h.DialAs(t, "e2e-observer", shellURL)
	token := h.Cap(t, "e2e-observer", protocol.CapShell)
	return &shellCredStack{
		dir:      dir,
		dbPath:   filepath.Join(dir, "data", "shell.db"),
		root:     root,
		probe:    probe,
		caller:   caller,
		token:    token,
		shellCmd: cmd,
	}
}

func (s *shellCredStack) dispatch(t *testing.T, work, callID, command string) protocol.ShellRunResult {
	t.Helper()
	f := m1RunFrame(t, work, "e2e-observer", callID, nil, command, s.token)
	return m1Dispatch(t, s.caller, f)
}

type shellCredExit struct {
	ExitCode int    `msgpack:"exit_code"`
	Stdout   string `msgpack:"stdout"`
	Stderr   string `msgpack:"stderr"`
	Error    string `msgpack:"error"`
	TimedOut bool   `msgpack:"timed_out"`
}

func (s *shellCredStack) waitDone(t *testing.T, itemID string, timeout time.Duration) (protocol.AsyncResultPayload, shellCredExit) {
	t.Helper()
	deadline := time.After(timeout)
	for {
		select {
		case r := <-s.probe.reports:
			if r.ItemID != itemID {
				continue
			}
			switch r.Phase {
			case "done":
				var data shellCredExit
				if err := protocol.DecodeRaw(r.Data, &data); err != nil {
					t.Fatalf("解码 done 补报数据失败: %v", err)
				}
				return r, data
			case "failed", "rejected", "cancelled":
				t.Fatalf("命令 %s 未以 done 结束: phase=%s text=%q", itemID, r.Phase, r.Text)
			}
		case <-deadline:
			t.Fatalf("等待命令 %s 的 done 补报超时", itemID)
		}
	}
}

func (s *shellCredStack) run(t *testing.T, work, command string) (protocol.ShellRunResult, protocol.AsyncResultPayload, shellCredExit) {
	t.Helper()
	callID := "call-" + protocol.NewID()
	res := s.dispatch(t, work, callID, command)
	rep, data := s.waitDone(t, res.ItemID, 60*time.Second)
	return res, rep, data
}

func openShellDBReadOnly(t *testing.T, path string) *sql.DB {
	t.Helper()
	dsn := "file:" + filepath.ToSlash(path) + "?mode=ro&_pragma=busy_timeout(5000)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatalf("只读打开 shell 库失败: %v", err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })
	return db
}

type shellCredBaseline struct {
	BaselineID        string
	Work              string
	CallID            string
	JobID             string
	ShellInstanceID   string
	PID               int64
	CreationRawSigned int64
	CreationRawBits   uint64
	CapturedAt        string
	JobMemberRecorded int64
}

func queryShellBaseline(db *sql.DB, jobID string) (shellCredBaseline, bool, error) {
	var b shellCredBaseline
	err := db.QueryRow(`SELECT baseline_id, work, call_id, job_id, shell_instance_id, pid,
		creation_filetime_raw, captured_at, job_member_recorded
		FROM spawn_baselines WHERE job_id = ? ORDER BY rowid DESC LIMIT 1`, jobID).
		Scan(&b.BaselineID, &b.Work, &b.CallID, &b.JobID, &b.ShellInstanceID, &b.PID,
			&b.CreationRawSigned, &b.CapturedAt, &b.JobMemberRecorded)
	if err == sql.ErrNoRows {
		return shellCredBaseline{}, false, nil
	}
	if err != nil {
		return shellCredBaseline{}, false, err
	}
	b.CreationRawBits = uint64(b.CreationRawSigned)
	return b, true, nil
}

func waitShellBaseline(t *testing.T, db *sql.DB, jobID string, timeout time.Duration) shellCredBaseline {
	t.Helper()
	deadline := time.Now().Add(timeout)
	var lastErr error
	for time.Now().Before(deadline) {
		b, ok, err := queryShellBaseline(db, jobID)
		if err == nil && ok {
			return b
		}
		lastErr = err
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("等待 job_id=%s 的 spawn_baselines 行超时（最后错误: %v）", jobID, lastErr)
	return shellCredBaseline{}
}

type shellCredReading struct {
	ID                int64
	BaselineID        string
	ExitCode          int64
	ExitTimeRawSigned int64
	ExitTimeRawBits   uint64
	CapturedAt        string
	Observer          string
}

func queryShellReadings(db *sql.DB, baselineID string) ([]shellCredReading, error) {
	rows, err := db.Query(`SELECT id, baseline_id, exit_code, exit_time_filetime_raw, captured_at, observer
		FROM process_readings WHERE baseline_id = ? ORDER BY id`, baselineID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []shellCredReading
	for rows.Next() {
		var r shellCredReading
		if err := rows.Scan(&r.ID, &r.BaselineID, &r.ExitCode, &r.ExitTimeRawSigned, &r.CapturedAt, &r.Observer); err != nil {
			return nil, err
		}
		r.ExitTimeRawBits = uint64(r.ExitTimeRawSigned)
		out = append(out, r)
	}
	return out, rows.Err()
}

func waitShellReading(t *testing.T, db *sql.DB, baselineID string, timeout time.Duration) shellCredReading {
	t.Helper()
	deadline := time.Now().Add(timeout)
	var lastErr error
	for time.Now().Before(deadline) {
		rs, err := queryShellReadings(db, baselineID)
		if err == nil && len(rs) > 0 {
			return rs[0]
		}
		lastErr = err
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("等待 baseline_id=%s 的 process_readings 行超时（最后错误: %v）", baselineID, lastErr)
	return shellCredReading{}
}
