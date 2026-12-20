package store

import (
	"database/sql"
	"fmt"
	"math"
	"time"
)

const (
	ReportStateUnconfirmed     = "unconfirmed"
	ReportStateConfirmed       = "confirmed"
	ReportStateFailed          = "failed"
	ReportStateDeliveryUnknown = "delivery_unknown"
)

const reportSchema = `
CREATE TABLE IF NOT EXISTS report_outbox (
  report_id      TEXT PRIMARY KEY,
  job_item_id    TEXT NOT NULL,
  work           TEXT NOT NULL,
  source_service TEXT NOT NULL,
  call_id        TEXT NOT NULL,
  report_seq     INTEGER NOT NULL CHECK(report_seq > 0),
  body           BLOB NOT NULL,
  state          TEXT NOT NULL CHECK(state IN ('unconfirmed', 'confirmed', 'failed', 'delivery_unknown')),
  attempts       INTEGER NOT NULL DEFAULT 0 CHECK(attempts >= 0),
  created_at     INTEGER NOT NULL,
  updated_at     INTEGER NOT NULL,
  last_error     TEXT NOT NULL DEFAULT '',
  UNIQUE(job_item_id, report_seq)
);
CREATE INDEX IF NOT EXISTS idx_report_outbox_state ON report_outbox(state, job_item_id, report_seq);
CREATE TABLE IF NOT EXISTS report_watermarks (
  job_item_id TEXT PRIMARY KEY,
  call_id     TEXT NOT NULL,
  max_seq     INTEGER NOT NULL DEFAULT 0 CHECK(max_seq >= 0),
  established INTEGER NOT NULL DEFAULT 1 CHECK(established IN (0, 1))
);`

func (s *Store) ensureReportSchema() error {
	_, err := s.db.Exec(reportSchema)
	return err
}

// Report 是一条已签补报的固定编码字节、尝试次数与送达状态。
type Report struct {
	ReportID      string
	JobItemID     string
	Work          string
	SourceService string
	CallID        string
	ReportSeq     int64
	Body          []byte
	State         string
	Attempts      int
	CreatedAt     time.Time
	UpdatedAt     time.Time
	LastError     string
}

// Watermark 是任务的已分配补报序号高水位。
type Watermark struct {
	JobItemID   string
	CallID      string
	MaxSeq      int64
	Established bool
}

// ReportCandidate 是尚未落盘的完整补报候选；ReportSeq 必须等于事务内读到的水线下一号。
type ReportCandidate struct {
	ReportID      string
	JobItemID     string
	Work          string
	SourceService string
	CallID        string
	ReportSeq     int64
	Body          []byte
	At            time.Time
}

// ReportFinish 与终报候选同事务落盘的任务终态。
type ReportFinish struct {
	ItemID     string
	Phase      string
	OK         int
	Failed     int
	Skipped    int
	Summary    string
	FinishedAt time.Time
}

const reportSelect = `SELECT report_id, job_item_id, work, source_service, call_id, report_seq,
body, state, attempts, created_at, updated_at, last_error FROM report_outbox`

type rowScanner interface {
	Scan(dest ...any) error
}

func scanReport(row rowScanner) (Report, error) {
	var r Report
	var created, updated int64
	if err := row.Scan(&r.ReportID, &r.JobItemID, &r.Work, &r.SourceService, &r.CallID, &r.ReportSeq,
		&r.Body, &r.State, &r.Attempts, &created, &updated, &r.LastError); err != nil {
		return Report{}, err
	}
	r.Body = append([]byte(nil), r.Body...)
	r.CreatedAt = time.UnixMilli(created)
	r.UpdatedAt = time.UnixMilli(updated)
	return r, nil
}

func reportMillis(at time.Time) time.Time {
	if at.IsZero() {
		at = time.Now()
	}
	return time.UnixMilli(at.UnixMilli())
}

// ReportWatermark 读任务的补报水线；升级前旧任务没有行。
func (s *Store) ReportWatermark(jobItemID string) (Watermark, bool, error) {
	var w Watermark
	var established int
	err := s.db.QueryRow(`SELECT job_item_id, call_id, max_seq, established FROM report_watermarks WHERE job_item_id = ?`,
		jobItemID).Scan(&w.JobItemID, &w.CallID, &w.MaxSeq, &established)
	if err == sql.ErrNoRows {
		return Watermark{}, false, nil
	}
	if err != nil {
		return Watermark{}, false, err
	}
	w.Established = established != 0
	return w, true, nil
}

// UnestablishedReportWatermarks 返回旧任务前探尚未首次明确成功的已建水线，供启动续探。
func (s *Store) UnestablishedReportWatermarks() ([]Watermark, error) {
	rows, err := s.db.Query(`SELECT job_item_id, call_id, max_seq, established FROM report_watermarks
WHERE established = 0 ORDER BY job_item_id`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []Watermark
	for rows.Next() {
		var w Watermark
		var established int
		if err := rows.Scan(&w.JobItemID, &w.CallID, &w.MaxSeq, &established); err != nil {
			return nil, err
		}
		w.Established = established != 0
		out = append(out, w)
	}
	return out, rows.Err()
}

// AllocateReport 在一个事务内校验并推进水线、保存固定字节与未确认状态（初始尝试计 1）；
// 提供 finish 时任务终态也在同一事务提交。旧任务首次分配才创建水线，且 established=0。
func (s *Store) AllocateReport(c ReportCandidate, finish *ReportFinish) (Report, error) {
	if c.ReportID == "" || c.JobItemID == "" || c.Work == "" || c.SourceService == "" {
		return Report{}, fmt.Errorf("补报候选缺少 report_id/job_item_id/work/source_service")
	}
	if c.ReportSeq < 1 {
		return Report{}, fmt.Errorf("补报候选 report_seq 必须 >=1，收到 %d", c.ReportSeq)
	}
	if len(c.Body) == 0 {
		return Report{}, fmt.Errorf("补报候选 %s 的固定字节为空", c.ReportID)
	}
	if finish != nil && finish.ItemID != c.JobItemID {
		return Report{}, fmt.Errorf("终报候选 %s 与终态任务 %s 不匹配", c.JobItemID, finish.ItemID)
	}
	at := reportMillis(c.At)
	tx, err := s.db.Begin()
	if err != nil {
		return Report{}, err
	}
	defer func() { _ = tx.Rollback() }()

	var wm Watermark
	var established int
	err = tx.QueryRow(`SELECT job_item_id, call_id, max_seq, established FROM report_watermarks WHERE job_item_id = ?`,
		c.JobItemID).Scan(&wm.JobItemID, &wm.CallID, &wm.MaxSeq, &established)
	switch {
	case err == sql.ErrNoRows:
		if c.ReportSeq != 1 {
			return Report{}, fmt.Errorf("旧任务 %s 首次补报候选必须从 seq=1 开始，收到 %d", c.JobItemID, c.ReportSeq)
		}
		if _, err := tx.Exec(`INSERT INTO report_watermarks (job_item_id, call_id, max_seq, established) VALUES (?, ?, ?, 0)`,
			c.JobItemID, c.CallID, c.ReportSeq); err != nil {
			return Report{}, fmt.Errorf("创建旧任务 %s 的补报水线: %w", c.JobItemID, err)
		}
	case err != nil:
		return Report{}, err
	default:
		if wm.CallID != c.CallID {
			return Report{}, fmt.Errorf("任务 %s 的补报 call_id 与水线不一致: 候选 %q，水线 %q", c.JobItemID, c.CallID, wm.CallID)
		}
		if wm.MaxSeq == math.MaxInt64 {
			return Report{}, fmt.Errorf("任务 %s 的补报水线已溢出", c.JobItemID)
		}
		if c.ReportSeq != wm.MaxSeq+1 {
			return Report{}, fmt.Errorf("任务 %s 的补报序号必须为水线+1（%d），收到 %d", c.JobItemID, wm.MaxSeq+1, c.ReportSeq)
		}
		res, err := tx.Exec(`UPDATE report_watermarks SET max_seq = ? WHERE job_item_id = ? AND max_seq = ? AND established = ?`,
			c.ReportSeq, c.JobItemID, wm.MaxSeq, established)
		if err != nil {
			return Report{}, err
		}
		if n, err := res.RowsAffected(); err != nil || n != 1 {
			if err != nil {
				return Report{}, err
			}
			return Report{}, fmt.Errorf("任务 %s 的补报水线并发推进失败", c.JobItemID)
		}
	}

	body := append([]byte(nil), c.Body...)
	if _, err := tx.Exec(`INSERT INTO report_outbox
(report_id, job_item_id, work, source_service, call_id, report_seq, body, state, attempts, created_at, updated_at, last_error)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, 1, ?, ?, '')`,
		c.ReportID, c.JobItemID, c.Work, c.SourceService, c.CallID, c.ReportSeq, body,
		ReportStateUnconfirmed, at.UnixMilli(), at.UnixMilli()); err != nil {
		return Report{}, fmt.Errorf("保存补报 %s 到出站表: %w", c.ReportID, err)
	}
	if finish != nil {
		finished := reportMillis(finish.FinishedAt)
		if finish.FinishedAt.IsZero() {
			finished = at
		}
		res, err := tx.Exec(`UPDATE jobs SET phase = ?, ok = ?, failed = ?, skipped = ?, summary = ?, finished_at = ?
WHERE item_id = ?`, finish.Phase, finish.OK, finish.Failed, finish.Skipped, finish.Summary, finished.UnixMilli(), finish.ItemID)
		if err != nil {
			return Report{}, err
		}
		if n, err := res.RowsAffected(); err != nil || n != 1 {
			if err != nil {
				return Report{}, err
			}
			return Report{}, fmt.Errorf("终报 %s 落盘时任务 %s 不存在", c.ReportID, finish.ItemID)
		}
	}
	if err := tx.Commit(); err != nil {
		return Report{}, err
	}
	return Report{
		ReportID: c.ReportID, JobItemID: c.JobItemID, Work: c.Work, SourceService: c.SourceService,
		CallID: c.CallID, ReportSeq: c.ReportSeq, Body: body, State: ReportStateUnconfirmed,
		Attempts: 1, CreatedAt: at, UpdatedAt: at,
	}, nil
}

// Report 按 report_id 读一条补报。
func (s *Store) Report(reportID string) (Report, bool, error) {
	r, err := scanReport(s.db.QueryRow(reportSelect+` WHERE report_id = ?`, reportID))
	if err == sql.ErrNoRows {
		return Report{}, false, nil
	}
	if err != nil {
		return Report{}, false, err
	}
	return r, true, nil
}

// ReportsForJob 按序号升序返回任务的全部补报记录。
func (s *Store) ReportsForJob(jobItemID string) ([]Report, error) {
	rows, err := s.db.Query(reportSelect+` WHERE job_item_id = ? ORDER BY report_seq ASC`, jobItemID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []Report
	for rows.Next() {
		r, err := scanReport(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// UnconfirmedReports 按序号升序返回任务仍待确认的补报。
func (s *Store) UnconfirmedReports(jobItemID string) ([]Report, error) {
	rows, err := s.db.Query(reportSelect+` WHERE job_item_id = ? AND state = ? ORDER BY report_seq ASC`,
		jobItemID, ReportStateUnconfirmed)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []Report
	for rows.Next() {
		r, err := scanReport(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// UnconfirmedReportsAll 返回所有任务（含终态任务）仍未确认的补报，按任务和序号排序。
func (s *Store) UnconfirmedReportsAll() ([]Report, error) {
	rows, err := s.db.Query(reportSelect+` WHERE state = ? ORDER BY job_item_id ASC, report_seq ASC`, ReportStateUnconfirmed)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []Report
	for rows.Next() {
		r, err := scanReport(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// PrepareReportAttempt 在实际发送前持久递增尝试次数；已到上限则转 delivery_unknown 并停发。
func (s *Store) PrepareReportAttempt(reportID string, maxAttempts int, limitReason string, at time.Time) (Report, error) {
	if maxAttempts < 1 {
		return Report{}, fmt.Errorf("补报尝试上限必须 >=1，收到 %d", maxAttempts)
	}
	at = reportMillis(at)
	tx, err := s.db.Begin()
	if err != nil {
		return Report{}, err
	}
	defer func() { _ = tx.Rollback() }()
	r, err := scanReport(tx.QueryRow(reportSelect+` WHERE report_id = ?`, reportID))
	if err != nil {
		return Report{}, err
	}
	if r.State != ReportStateUnconfirmed {
		if err := tx.Commit(); err != nil {
			return Report{}, err
		}
		return r, nil
	}
	if r.Attempts >= maxAttempts {
		if _, err := tx.Exec(`UPDATE report_outbox SET state = ?, last_error = ?, updated_at = ? WHERE report_id = ? AND state = ?`,
			ReportStateDeliveryUnknown, limitReason, at.UnixMilli(), reportID, ReportStateUnconfirmed); err != nil {
			return Report{}, err
		}
		if err := tx.Commit(); err != nil {
			return Report{}, err
		}
		r.State = ReportStateDeliveryUnknown
		r.LastError = limitReason
		r.UpdatedAt = at
		return r, nil
	}
	res, err := tx.Exec(`UPDATE report_outbox SET attempts = attempts + 1, updated_at = ?
WHERE report_id = ? AND state = ? AND attempts = ?`, at.UnixMilli(), reportID, ReportStateUnconfirmed, r.Attempts)
	if err != nil {
		return Report{}, err
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		if err != nil {
			return Report{}, err
		}
		return Report{}, fmt.Errorf("补报 %s 的尝试计数并发更新失败", reportID)
	}
	if err := tx.Commit(); err != nil {
		return Report{}, err
	}
	r.Attempts++
	r.UpdatedAt = at
	return r, nil
}

// ConfirmReport 把明确成功（recorded/duplicate）的补报置 confirmed，并确认旧任务水线已建立。
func (s *Store) ConfirmReport(reportID string, at time.Time) (bool, error) {
	at = reportMillis(at)
	tx, err := s.db.Begin()
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	var jobItemID string
	if err := tx.QueryRow(`SELECT job_item_id FROM report_outbox WHERE report_id = ?`, reportID).Scan(&jobItemID); err != nil {
		if err == sql.ErrNoRows {
			return false, nil
		}
		return false, err
	}
	res, err := tx.Exec(`UPDATE report_outbox SET state = ?, last_error = '', updated_at = ? WHERE report_id = ? AND state = ?`,
		ReportStateConfirmed, at.UnixMilli(), reportID, ReportStateUnconfirmed)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	if n > 0 {
		if _, err := tx.Exec(`UPDATE report_watermarks SET established = 1 WHERE job_item_id = ?`, jobItemID); err != nil {
			return false, err
		}
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return n > 0, nil
}

// FailReport 把明确确定性拒绝的补布置 failed，保留水线与原字节。
func (s *Store) FailReport(reportID, reason string, at time.Time) (bool, error) {
	at = reportMillis(at)
	res, err := s.db.Exec(`UPDATE report_outbox SET state = ?, last_error = ?, updated_at = ? WHERE report_id = ? AND state = ?`,
		ReportStateFailed, reason, at.UnixMilli(), reportID, ReportStateUnconfirmed)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// MarkReportUnconfirmed 记录未确认原因；状态保持不变，供恢复重发。
func (s *Store) MarkReportUnconfirmed(reportID, lastError string, at time.Time) (bool, error) {
	at = reportMillis(at)
	res, err := s.db.Exec(`UPDATE report_outbox SET last_error = ?, updated_at = ? WHERE report_id = ? AND state = ?`,
		lastError, at.UnixMilli(), reportID, ReportStateUnconfirmed)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// MarkReportDeliveryUnknown 把尝试耗尽或停止自动重发的补布置 delivery_unknown，保留字节和水线。
func (s *Store) MarkReportDeliveryUnknown(reportID, reason string, at time.Time) (bool, error) {
	at = reportMillis(at)
	res, err := s.db.Exec(`UPDATE report_outbox SET state = ?, last_error = ?, updated_at = ? WHERE report_id = ? AND state = ?`,
		ReportStateDeliveryUnknown, reason, at.UnixMilli(), reportID, ReportStateUnconfirmed)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}
