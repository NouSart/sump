// Package store 是 shell 的自有持久库：spawn 基线与 L2 退出读数，仅 shell 独占写。
package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	_ "modernc.org/sqlite"
)

type Store struct {
	db *sql.DB
}

func Open(path string) (*Store, error) {
	if strings.TrimSpace(path) == "" {
		return nil, errors.New("shell 库路径为空")
	}
	if dir := filepath.Dir(path); dir != "" {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, fmt.Errorf("创建 shell 库目录失败: %w", err)
		}
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, fmt.Errorf("打开 shell 库失败: %w", err)
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	for _, pragma := range []string{"PRAGMA busy_timeout=5000;", "PRAGMA synchronous=FULL;", "PRAGMA foreign_keys=ON;"} {
		if _, err := db.Exec(pragma); err != nil {
			_ = db.Close()
			return nil, fmt.Errorf("初始化 shell 库失败: %w", err)
		}
	}
	s := &Store{db: db}
	if err := s.migrate(); err != nil {
		_ = db.Close()
		return nil, err
	}
	return s, nil
}

func (s *Store) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	return s.db.Close()
}

func (s *Store) migrate() error {
	_, err := s.db.Exec(`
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
CREATE TABLE IF NOT EXISTS process_readings (
  id                      INTEGER PRIMARY KEY AUTOINCREMENT,
  baseline_id             TEXT NOT NULL REFERENCES spawn_baselines(baseline_id),
  exit_code               INTEGER NOT NULL CHECK (exit_code >= 0 AND exit_code <= 4294967295),
  exit_time_filetime_raw  INTEGER NOT NULL CHECK (exit_time_filetime_raw <> 0),
  captured_at             TEXT NOT NULL,
  observer                TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_process_readings_baseline ON process_readings(baseline_id);
`)
	if err != nil {
		return fmt.Errorf("初始化 shell 库表失败: %w", err)
	}
	return nil
}

type SpawnBaseline struct {
	BaselineID          string
	Work                string
	CallID              string
	JobID               string
	ShellInstanceID     string
	PID                 uint32
	CreationFiletimeRaw uint64
	CapturedAt          string
	JobMemberRecorded   bool
}

func (s *Store) AppendSpawnBaseline(b SpawnBaseline) error {
	switch {
	case strings.TrimSpace(b.BaselineID) == "":
		return errors.New("写入 spawn_baselines 失败: baseline_id 为空")
	case strings.TrimSpace(b.JobID) == "":
		return errors.New("写入 spawn_baselines 失败: 命令/作业标识为空")
	case strings.TrimSpace(b.ShellInstanceID) == "":
		return errors.New("写入 spawn_baselines 失败: shell_instance_id 为空")
	case b.PID == 0:
		return errors.New("写入 spawn_baselines 失败: pid 无效")
	case b.CreationFiletimeRaw == 0:
		return errors.New("写入 spawn_baselines 失败: creation_filetime_raw 无效")
	case strings.TrimSpace(b.CapturedAt) == "":
		return errors.New("写入 spawn_baselines 失败: captured_at 为空")
	case !b.JobMemberRecorded:
		return errors.New("写入 spawn_baselines 失败: 未确认进程已入 Job")
	}
	// 原始 64 位位型按有符号 int64 绑定，读回时 uint64(int64) 无损还原。
	_, err := s.db.ExecContext(context.Background(),
		`INSERT INTO spawn_baselines(baseline_id, work, call_id, job_id, shell_instance_id, pid,
		   creation_filetime_raw, captured_at, job_member_recorded) VALUES(?,?,?,?,?,?,?,?,1)`,
		b.BaselineID, b.Work, b.CallID, b.JobID, b.ShellInstanceID, int64(b.PID),
		int64(b.CreationFiletimeRaw), b.CapturedAt)
	if err != nil {
		return fmt.Errorf("写入 spawn_baselines 失败: %w", err)
	}
	return nil
}

type ProcessReading struct {
	BaselineID          string
	ExitCode            uint32
	ExitTimeFiletimeRaw uint64
	CapturedAt          string
	Observer            string
}

func (s *Store) AppendProcessReading(r ProcessReading) (int64, error) {
	switch {
	case strings.TrimSpace(r.BaselineID) == "":
		return 0, errors.New("写入 process_readings 失败: baseline_id 为空")
	case r.ExitTimeFiletimeRaw == 0:
		return 0, errors.New("写入 process_readings 失败: 未确认退出（exit_time_filetime_raw 为 0）")
	case strings.TrimSpace(r.CapturedAt) == "":
		return 0, errors.New("写入 process_readings 失败: captured_at 为空")
	case strings.TrimSpace(r.Observer) == "":
		return 0, errors.New("写入 process_readings 失败: observer 为空")
	}
	// 与 creation_filetime_raw 相同：按有符号 int64 保留原始 64 位位型。
	res, err := s.db.ExecContext(context.Background(),
		`INSERT INTO process_readings(baseline_id, exit_code, exit_time_filetime_raw, captured_at, observer)
		 VALUES(?,?,?,?,?)`,
		r.BaselineID, int64(r.ExitCode), int64(r.ExitTimeFiletimeRaw), r.CapturedAt, r.Observer)
	if err != nil {
		return 0, fmt.Errorf("写入 process_readings 失败: %w", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, fmt.Errorf("读取 process_readings 主键失败: %w", err)
	}
	return id, nil
}
