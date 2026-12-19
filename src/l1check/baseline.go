package l1check

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	_ "modernc.org/sqlite"
)

// Baseline 是独立于 shell 模块的最小只读基线结构。
type Baseline struct {
	BaselineID          string
	PID                 uint32
	CreationFiletimeRaw uint64
	JobMemberRecorded   bool
}

func (b *Baseline) valid() bool {
	return b != nil &&
		strings.TrimSpace(b.BaselineID) != "" &&
		b.PID != 0 &&
		b.CreationFiletimeRaw != 0
}

// BaselineReader 只以只读方式读取 shell.db 的 spawn_baselines，不读取 L2 读数表，也不执行任何写语句。
type BaselineReader struct {
	db *sql.DB
}

func OpenBaselineReader(path string) (*BaselineReader, error) {
	if strings.TrimSpace(path) == "" {
		return nil, errors.New("shell 库路径为空")
	}
	dsn := "file:" + filepath.ToSlash(path) + "?mode=ro&_pragma=busy_timeout(5000)&_pragma=query_only(1)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("只读打开 shell 库失败: %w", err)
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	if err := db.Ping(); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("只读打开 shell 库失败: %w", err)
	}
	return &BaselineReader{db: db}, nil
}

func (r *BaselineReader) Close() error {
	if r == nil || r.db == nil {
		return nil
	}
	return r.db.Close()
}

func (r *BaselineReader) LookupBaseline(baselineID string) (Baseline, bool, error) {
	if r == nil || r.db == nil {
		return Baseline{}, false, errors.New("shell 基线库未打开")
	}
	if strings.TrimSpace(baselineID) == "" {
		return Baseline{}, false, errors.New("baseline_id 为空")
	}
	var b Baseline
	var pidRaw, creationRaw, jobMemberRaw int64
	err := r.db.QueryRowContext(context.Background(),
		`SELECT baseline_id, pid, creation_filetime_raw, job_member_recorded
		 FROM spawn_baselines WHERE baseline_id = ?`, baselineID).
		Scan(&b.BaselineID, &pidRaw, &creationRaw, &jobMemberRaw)
	if err == sql.ErrNoRows {
		return Baseline{}, false, nil
	}
	if err != nil {
		return Baseline{}, false, fmt.Errorf("读取 spawn_baselines 失败: %w", err)
	}
	if pidRaw > 0 && pidRaw <= int64(^uint32(0)) {
		b.PID = uint32(pidRaw)
	}
	b.CreationFiletimeRaw = uint64(creationRaw)
	b.JobMemberRecorded = jobMemberRaw == 1
	return b, true, nil
}
