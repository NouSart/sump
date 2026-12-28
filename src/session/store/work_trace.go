package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/NouSart/sump/spv2"
)

// WorkTrace 只反映一次读取时的本地账本事实。别名仅在本次输出中有效。
type WorkTrace struct {
	Work       string          `json:"work"`
	Status     string          `json:"status"`
	Agent      string          `json:"agent,omitempty"`
	Entry      string          `json:"entry,omitempty"`
	Calls      []TraceCall     `json:"calls"`
	Reports    []TraceReport   `json:"reports"`
	Judgments  []TraceJudgment `json:"judgments"`
	Triggers   []TraceTrigger  `json:"triggers"`
	Deliveries []TraceDelivery `json:"deliveries"`
}

type TraceCall struct {
	ID          string `json:"id"`
	CallIndex   *int   `json:"call_index,omitempty"`
	Service     string `json:"service"`
	Method      string `json:"method,omitempty"`
	Trigger     string `json:"trigger,omitempty"`
	CreatedMS   int64  `json:"created_ms"`
	Exec        string `json:"exec"`
	Observe     string `json:"observe"`
	Result      string `json:"result,omitempty"`
	Awaiting    string `json:"awaiting,omitempty"`
	Remote      string `json:"remote,omitempty"`
	Wake        string `json:"wake"`
	Sync        bool   `json:"sync"`
	MayContinue bool   `json:"remote_may_continue"`
}

type TraceReport struct {
	Provenance string `json:"provenance"`
	ID         string `json:"id"`
	Call       string `json:"call"`
	Source     string `json:"source"`
	Remote     string `json:"remote,omitempty"`
	Seq        int64  `json:"seq"`
	Phase      string `json:"phase"`
	Final      bool   `json:"final"`
	Message    string `json:"message"`
	StoredMS   int64  `json:"stored_ms"`
}

// TraceJudgment 与真实回执分开展示。修订只引用旧判断，不能当成第二条可执行通知。
type TraceJudgment struct {
	ID        string `json:"id"`
	Call      string `json:"call,omitempty"`
	Kind      string `json:"kind"`
	Revises   string `json:"revises,omitempty"`
	CreatedMS int64  `json:"created_ms"`
}

type TraceTrigger struct {
	ID        string `json:"id"`
	Kind      string `json:"kind"`
	Item      string `json:"item"`
	State     string `json:"state"`
	CreatedMS int64  `json:"created_ms"`
}

type TraceDelivery struct {
	ID        string `json:"id"`
	Trigger   string `json:"trigger"`
	State     string `json:"state"`
	CreatedMS int64  `json:"created_ms"`
	UpdatedMS int64  `json:"updated_ms"`
}

const traceMaxRows = 10000

var ErrTraceTooLarge = errors.New("单项工作记录超过离线追踪上限")

type traceNames map[string]string

func (names traceNames) alias(prefix, raw string) string {
	if raw == "" {
		return ""
	}
	if v := names[raw]; v != "" {
		return v
	}
	name := prefix + strconv.Itoa(len(names)+1)
	names[raw] = name
	return name
}

func (names traceNames) scoped(prefix, group, raw string) string {
	if raw == "" {
		return ""
	}
	return names.alias(prefix, strconv.Itoa(len(group))+":"+group+raw)
}

func traceEnum(value string, known ...string) string {
	for _, k := range known {
		if value == k {
			return value
		}
	}
	return "other"
}

func tracePath(path string) string {
	return (&url.URL{Path: filepath.ToSlash(path)}).EscapedPath()
}

type traceReader struct {
	out                                                              WorkTrace
	begin                                                            time.Time
	services, methods, calls, messages, triggers, handles, judgments traceNames
}

func (r *traceReader) offset(value string) (int64, error) {
	t, err := time.Parse(time.RFC3339Nano, value)
	if err != nil {
		return 0, errors.New("时间记录无效")
	}
	return t.Sub(r.begin).Milliseconds(), nil
}

// ReadWorkTrace 不调用 Open，避免自动建表、迁移或打开网络服务。
// 会话私库由本模块自己读取，只查询指定 work 的编号、状态和时间。
func ReadWorkTrace(ctx context.Context, path, work string) (WorkTrace, error) {
	if err := ctx.Err(); err != nil {
		return WorkTrace{}, err
	}
	if strings.TrimSpace(work) == "" || strings.TrimSpace(path) == "" {
		return WorkTrace{}, errors.New("需要会话库路径和工作编号")
	}
	abs, err := filepath.Abs(path)
	if err != nil || strings.HasPrefix(filepath.ToSlash(abs), "//") {
		return WorkTrace{}, errors.New("会话库路径无效")
	}
	info, err := os.Stat(abs)
	if err != nil || !info.Mode().IsRegular() {
		return WorkTrace{}, errors.New("指定的会话库文件不可用")
	}
	db, err := openReadOnly(tracePath(abs))
	if err != nil {
		return WorkTrace{}, errors.New("无法只读打开会话库")
	}
	defer db.Close()
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return WorkTrace{}, errors.New("无法开始只读事务")
	}
	defer tx.Rollback()
	var version int
	if err := tx.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil || version != SchemaVersion {
		return WorkTrace{}, errors.New("会话库格式或版本不符")
	}
	var start, agent, entry, status string
	err = tx.QueryRowContext(ctx, `SELECT created_at,agent_id,entry_id,status FROM works WHERE id=?`, work).
		Scan(&start, &agent, &entry, &status)
	if errors.Is(err, sql.ErrNoRows) {
		return WorkTrace{}, ErrWorkNotFound
	}
	if err != nil {
		return WorkTrace{}, errors.New("读取工作记录失败")
	}
	begin, err := time.Parse(time.RFC3339Nano, start)
	if err != nil {
		return WorkTrace{}, errors.New("工作开始时间无效")
	}
	r := traceReader{
		begin:    begin,
		services: traceNames{}, methods: traceNames{}, calls: traceNames{},
		messages: traceNames{}, triggers: traceNames{}, handles: traceNames{}, judgments: traceNames{},
	}
	r.out = WorkTrace{
		Work: "W1",
		Status: traceEnum(status, spv2.WorkOpen, spv2.WorkRunning, spv2.WorkWaiting, spv2.WorkStalled,
			spv2.WorkDone, spv2.WorkFailed, spv2.WorkCancelled, spv2.WorkOrphaned),
		Agent: r.services.alias("S", agent),
		Entry: r.services.alias("S", entry),
		Calls: []TraceCall{}, Reports: []TraceReport{}, Triggers: []TraceTrigger{}, Deliveries: []TraceDelivery{},
		Judgments: []TraceJudgment{},
	}
	left := traceMaxRows
	for _, step := range []struct {
		query string
		scan  func(*sql.Rows) error
	}{
		{`SELECT trigger_kind,trigger_item,state,created_at FROM trigger_states
			WHERE work=? ORDER BY rowid`, r.trigger},
		{`SELECT c.id,c.service,c.action,c.created_at,c.exec_state,c.observe_state,c.result_ref,
			COALESCE(c.remote_item_id,''),c.wake,c.sync,COALESCE(s.trigger_kind,''),COALESCE(s.trigger_item,''),
			c.reason,c.remote_may_continue,s.call_index
			FROM calls c LEFT JOIN step_calls s ON s.work=c.work AND s.call_id=c.id
			WHERE c.work=? ORDER BY c.rowid`, r.call},
		{`SELECT source_service,call_id,report_seq,phase,final,item_id,created_at,provenance,remote_item_id FROM report_receipts
			WHERE work=? ORDER BY rowid`, r.report},
		{`SELECT judgment_id,COALESCE(call_id,''),kind,COALESCE(revises_id,''),created_at FROM local_judgments
			WHERE work=? ORDER BY rowid`, r.judgment},
		{`SELECT trigger_kind,trigger_item,state,created_at,updated_at FROM deliveries
			WHERE work=? ORDER BY rowid`, r.delivery},
	} {
		n, err := readTraceRows(ctx, tx, work, step.query, left, step.scan)
		if err != nil {
			return WorkTrace{}, err
		}
		left -= n
	}
	if err := ctx.Err(); err != nil {
		return WorkTrace{}, err
	}
	return r.out, nil
}

func readTraceRows(ctx context.Context, tx *sql.Tx, work, query string, limit int, scan func(*sql.Rows) error) (int, error) {
	rows, err := tx.QueryContext(ctx, query+" LIMIT ?", work, limit+1)
	if err != nil {
		return 0, errors.New("会话库结构不完整或不可读")
	}
	defer rows.Close()
	n := 0
	for rows.Next() {
		if n == limit {
			return 0, ErrTraceTooLarge
		}
		if err := scan(rows); err != nil {
			return 0, errors.New("账本字段或时间记录无效")
		}
		n++
	}
	if err := rows.Err(); err != nil {
		return 0, errors.New("未能完整读取工作记录")
	}
	return n, nil
}

func (r *traceReader) trigger(rows *sql.Rows) error {
	var kind, item, state, at string
	if err := rows.Scan(&kind, &item, &state, &at); err != nil {
		return err
	}
	ts, err := r.offset(at)
	if err != nil {
		return err
	}
	var alias string
	if kind == JudgmentTriggerKind {
		alias = r.judgments.alias("J", item)
	} else {
		alias = r.messages.alias("M", item)
	}
	r.out.Triggers = append(r.out.Triggers, TraceTrigger{
		ID: r.triggers.scoped("T", kind, item),
		Kind: traceEnum(kind, "user", "tool_result", "timer", "resume", "spawn", "report",
			"retry", "reflect", "reminder", "continue", "message", "spawn_return", "a2a", JudgmentTriggerKind),
		Item: alias,
		State: traceEnum(state, TriggerStatePending, TriggerStateAssembled, TriggerStateCompleted,
			TriggerStateExpired, TriggerStateRunning, TriggerStateCompleting),
		CreatedMS: ts,
	})
	return nil
}

func (r *traceReader) call(rows *sql.Rows) error {
	var id, service, method, at, exec, observe, result, handle, wake, kind, item, reason string
	var sync, mayContinue bool
	var index *int
	if err := rows.Scan(&id, &service, &method, &at, &exec, &observe, &result, &handle, &wake, &sync,
		&kind, &item, &reason, &mayContinue, &index); err != nil {
		return err
	}
	if id == "" || r.calls[id] != "" || (index != nil && *index < 0) {
		return errors.New("调用编号或步骤归属无效")
	}
	ts, err := r.offset(at)
	if err != nil {
		return err
	}
	c := TraceCall{
		ID:        r.calls.alias("C", id),
		CallIndex: index,
		Service:   r.services.alias("S", service),
		Method:    r.methods.scoped("A", service, method),
		Trigger:   r.triggers.scoped("T", kind, item),
		CreatedMS: ts,
		Exec: traceEnum(exec, CallExecCreated, CallExecRunning, CallExecPaused, CallExecDone,
			CallExecFailed, CallExecCancelled, CallExecUnknown),
		Observe:     traceEnum(observe, CallObserveWaiting, CallObserveNotWaiting, CallObserveClosed),
		Result:      r.messages.alias("M", result),
		Remote:      r.handles.scoped("H", service, handle),
		Wake:        traceEnum(wake, CallWakeBatch, CallWakeEach),
		Sync:        sync,
		MayContinue: mayContinue,
	}
	switch reason {
	case CallReasonReportPending:
		c.Awaiting = "pending"
	}
	r.out.Calls = append(r.out.Calls, c)
	return nil
}

func (r *traceReader) report(rows *sql.Rows) error {
	var source, id, phase, item, at, provenance, handle string
	var seq int64
	var final bool
	if err := rows.Scan(&source, &id, &seq, &phase, &final, &item, &at, &provenance, &handle); err != nil {
		return err
	}
	ts, err := r.offset(at)
	if err != nil {
		return err
	}
	r.out.Reports = append(r.out.Reports, TraceReport{
		Provenance: traceEnum(provenance, ProvenanceSignedVerified, ProvenanceUnsignedSelfReport, ProvenanceLegacy, ProvenanceUnsupported),
		ID:         fmt.Sprintf("R%d", len(r.out.Reports)+1),
		Call:       r.calls.alias("C", id),
		Source:     r.services.alias("S", source),
		Remote:     r.handles.scoped("H", source, handle),
		Seq:        seq,
		Phase: traceEnum(phase, "accepted", "approved", "rejected", "done", "completed", "failed", "timeout",
			"canceled", "cancelled", "unknown", "orphaned", "outcome_unknown", "progress"),
		Final:    final,
		Message:  r.messages.alias("M", item),
		StoredMS: ts,
	})
	return nil
}

func (r *traceReader) judgment(rows *sql.Rows) error {
	var id, call, kind, revises, at string
	if err := rows.Scan(&id, &call, &kind, &revises, &at); err != nil {
		return err
	}
	ts, err := r.offset(at)
	if err != nil {
		return err
	}
	r.out.Judgments = append(r.out.Judgments, TraceJudgment{
		ID:        r.judgments.alias("J", id),
		Call:      r.calls.alias("C", call),
		Kind:      traceEnum(kind, JudgmentKindWaitExpired, JudgmentKindExecutionUnknown),
		Revises:   r.judgments.alias("J", revises),
		CreatedMS: ts,
	})
	return nil
}

func (r *traceReader) delivery(rows *sql.Rows) error {
	var kind, item, state, created, updated string
	if err := rows.Scan(&kind, &item, &state, &created, &updated); err != nil {
		return err
	}
	start, err := r.offset(created)
	if err != nil {
		return err
	}
	end, err := r.offset(updated)
	if err != nil {
		return err
	}
	r.out.Deliveries = append(r.out.Deliveries, TraceDelivery{
		ID:        fmt.Sprintf("D%d", len(r.out.Deliveries)+1),
		Trigger:   r.triggers.scoped("T", kind, item),
		State:     traceEnum(state, DeliveryStatePending, DeliveryStateSent),
		CreatedMS: start,
		UpdatedMS: end,
	})
	return nil
}
