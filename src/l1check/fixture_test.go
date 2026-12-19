package l1check

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"

	_ "modernc.org/sqlite"
)

const fixtureSchema = `
CREATE TABLE IF NOT EXISTS spawn_baselines (
  baseline_id             TEXT PRIMARY KEY,
  work                    TEXT NOT NULL DEFAULT '',
  call_id                 TEXT NOT NULL DEFAULT '',
  job_id                  TEXT NOT NULL,
  shell_instance_id       TEXT NOT NULL,
  pid                     INTEGER NOT NULL CHECK (pid > 0 AND pid <= 4294967295),
  creation_filetime_raw   INTEGER NOT NULL CHECK (creation_filetime_raw <> 0),
  captured_at             TEXT NOT NULL,
  job_member_recorded     INTEGER NOT NULL CHECK (job_member_recorded = 1)
);
CREATE INDEX IF NOT EXISTS idx_spawn_baselines_job ON spawn_baselines(job_id);
`

const fixtureReadingsSchema = `
CREATE TABLE IF NOT EXISTS process_readings (
  id                      INTEGER PRIMARY KEY AUTOINCREMENT,
  baseline_id             TEXT NOT NULL REFERENCES spawn_baselines(baseline_id),
  exit_code               INTEGER NOT NULL CHECK (exit_code >= 0 AND exit_code <= 4294967295),
  exit_time_filetime_raw  INTEGER NOT NULL CHECK (exit_time_filetime_raw <> 0),
  captured_at             TEXT NOT NULL,
  observer                TEXT NOT NULL
);
`

func newFixtureDBPath(t *testing.T) string {
	t.Helper()
	return filepath.Join(t.TempDir(), "data", "shell.db")
}

func writeFixtureDB(t *testing.T, path string, withReadings bool, baselines ...Baseline) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("创建夹具库目录失败: %v", err)
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("创建夹具库失败: %v", err)
	}
	defer func() { _ = db.Close() }()
	if _, err := db.Exec(fixtureSchema); err != nil {
		t.Fatalf("创建夹具基线表失败: %v", err)
	}
	if withReadings {
		if _, err := db.Exec(fixtureReadingsSchema); err != nil {
			t.Fatalf("创建夹具读数表失败: %v", err)
		}
	}
	for _, b := range baselines {
		member := 0
		if b.JobMemberRecorded {
			member = 1
		}
		if _, err := db.Exec(`INSERT INTO spawn_baselines(baseline_id, work, call_id, job_id, shell_instance_id,
			pid, creation_filetime_raw, captured_at, job_member_recorded) VALUES(?,?,?,?,?,?,?,?,?)`,
			b.BaselineID, "work-fixture", "call-fixture", "job-"+b.BaselineID, "shell-fixture",
			int64(b.PID), int64(b.CreationFiletimeRaw), "2026-12-19T00:00:00Z", member); err != nil {
			t.Fatalf("写入夹具基线 %s 失败: %v", b.BaselineID, err)
		}
	}
}

func insertFixtureReading(t *testing.T, path, baselineID string, exitCode uint32, exitTimeRaw uint64) {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("打开夹具库失败: %v", err)
	}
	defer func() { _ = db.Close() }()
	if _, err := db.Exec(`INSERT INTO process_readings(baseline_id, exit_code, exit_time_filetime_raw, captured_at, observer)
		VALUES(?,?,?,?,?)`, baselineID, int64(exitCode), int64(exitTimeRaw), "2026-12-19T00:00:01Z", "shell-fixture"); err != nil {
		t.Fatalf("写入夹具读数失败: %v", err)
	}
}

func storedFixtureBaseline(t *testing.T, baseline Baseline) *Baseline {
	t.Helper()
	path := newFixtureDBPath(t)
	writeFixtureDB(t, path, true, baseline)
	reader, err := OpenBaselineReader(path)
	if err != nil {
		t.Fatalf("只读打开夹具库失败: %v", err)
	}
	defer func() { _ = reader.Close() }()
	got, found, err := reader.LookupBaseline(baseline.BaselineID)
	if err != nil {
		t.Fatalf("读取夹具基线 %s 失败: %v", baseline.BaselineID, err)
	}
	if !found {
		t.Fatalf("夹具基线 %s 未找到", baseline.BaselineID)
	}
	return &got
}
