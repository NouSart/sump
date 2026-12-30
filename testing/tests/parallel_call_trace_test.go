package tests

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"
	"time"
)

const (
	traceLongMS  = 1800
	traceShortMS = 300
	tracePrompt  = "执行工具并汇报结果"
)

type traceRun struct {
	h                     *authHarness
	center, session, work string
	path                  string
	db                    *sql.DB
	portal                *s4Portal
	llm                   *ledgerLLM
}

func newTraceRun(t *testing.T, work string, services ...string) *traceRun {
	t.Helper()
	return newTraceRunWithSettings(t, work, nil, services...)
}

func newTraceRunWithSettings(t *testing.T, work string, settings map[string]string, services ...string) *traceRun {
	t.Helper()
	h := newAuthHarness(t)
	h.Enroll(append([]string{"settings-center", "session", "experience", "reasoner", "e2e-boss"}, services...)...)
	if len(settings) > 0 {
		h.Enroll("e2e-observer")
	}
	h.Bootstrap(t)
	center := s4StrictCenter(t, h, settings)
	var rec *settingsRecorder
	if len(settings) > 0 {
		_, rec = s4StrictObserver(t, h)
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "session.db")
	sess, _ := startStrictSessionStackAt(t, h, center, path, filepath.Join(dir, "experience.db"))
	for key := range settings {
		s4WaitSettingApplied(t, rec, "session", key, 30*time.Second)
	}
	return &traceRun{h: h, center: center, session: sess, work: work, path: path, db: openLedgerDB(t, path), portal: s4StartPortal(t, h)}
}

func (r *traceRun) dispatch(t *testing.T, tool string) {
	t.Helper()
	r.h.WaitRosterHas(t, tool, 30*time.Second)
	r.llm = startLedgerLLM(t, tool+"__sleep",
		fmt.Sprintf(`{"ms":%d}`, traceLongMS), fmt.Sprintf(`{"ms":%d}`, traceShortMS))
	r.send(t)
}

func (r *traceRun) send(t *testing.T) {
	t.Helper()
	agent, _ := s4StartReasoner(t, r.h, r.center, r.llm.URL(), "")
	r.h.WaitRosterHas(t, "reasoner", 30*time.Second)
	id, replyTo := s4SendMessage(t, r.h, agent, r.work, r.work+"-conv", tracePrompt)
	t.Logf("TRACE work=%s event=message from=e2e-boss to=reasoner id=%s reply_to=%s", r.work, id, replyTo)
}

// 独立证据来自 timer 主动推送的在计时快照，不从待核验的会话账本推断哪个计时更长。
func TestParallelTimerTrace(t *testing.T) {
	r := newTraceRun(t, "trace-timer", "timer", "e2e-portal")
	observer := startE2EPortal(t, r.h, "e2e-portal")
	bin := buildServiceNamed(t, "github.com/NouSart/sump/timer", "sump-timer")
	startProc(t, bin, append(r.h.Args("timer"), "-addr", fmt.Sprintf("127.0.0.1:%d", freePort(t)),
		"-center", r.center, "-portal", "e2e-portal")...)
	r.dispatch(t, "timer")
	active := observer.waitTimers(t, func(s timerStatePayloadMini) bool { return len(s.Timers) == 2 }, 10*time.Second, "两个计时同时在途")
	byMS := map[int64]string{}
	for _, item := range active.Timers {
		byMS[item.MS] = item.ItemID
	}
	long, short := byMS[traceLongMS], byMS[traceShortMS]
	if long == "" || short == "" || long == short {
		t.Fatalf("在计时快照无法区分长、短调用: %+v", active)
	}
	after := observer.waitTimers(t, func(s timerStatePayloadMini) bool {
		return s.Seq > active.Seq && len(s.Timers) == 1 && s.Timers[0].ItemID == long
	}, 10*time.Second, "短计时结束，仅剩长计时")
	t.Logf("TRACE work=%s event=timer_state seq=%d long=%s short=%s remaining_seq=%d remaining=%s", r.work, active.Seq, long, short, after.Seq, long)
	r.waitDelivered(t)
	r.checkLedger(t, "timer", long, short, true)
	r.checkDelivery(t)
	r.checkTraceExport(t, 2, 4, 2, 1)
}

func (r *traceRun) waitDelivered(t *testing.T) {
	t.Helper()
	s4WaitDeliver(t, r.portal, 20*time.Second, "工具完成后交付答复")
	s4WaitDeliveryState(t, r.db, r.work, "sent", 10*time.Second)
	s4WaitTriggerState(t, r.db, r.work, "report", "completed", 10*time.Second)
	s4WaitWorkDone(t, r.db, r.work, 10*time.Second)
}

func (r *traceRun) count(t *testing.T, query string, want int) {
	t.Helper()
	if got := m1Count(t, r.db, query, r.work); got != want {
		t.Fatalf("work=%s 数量=%d，期望 %d（%s）", r.work, got, want, query)
	}
}

// report_receipts.item_id 是本地消息编号，messages.meta.item_id 才是工具受理句柄。
func (r *traceRun) checkLedger(t *testing.T, service, long, short string, complete bool) {
	t.Helper()
	// report_seq 只在同一调用内递增。短计时的终态可能早于长计时的受理补报。
	finished := []string{short}
	if complete {
		finished = append(finished, long)
	}
	n := 2 + len(finished)
	r.count(t, `SELECT COUNT(*) FROM calls WHERE work=?`, 2)
	r.count(t, `SELECT COUNT(*) FROM step_calls WHERE work=?`, 2)
	r.count(t, `SELECT COUNT(*) FROM report_receipts WHERE work=?`, n)
	r.count(t, `SELECT COUNT(*) FROM messages WHERE work_id=? AND kind='tool_result'`, n)
	rows, err := r.db.Query(`
		SELECT sc.call_index, c.id, c.remote_item_id, c.exec_state, c.observe_state, c.result_ref,
		       rr.report_id, rr.report_seq, rr.phase, rr.final, rr.item_id, m.seq, rr.created_at
		FROM step_calls sc
		JOIN calls c ON c.work=sc.work AND c.id=sc.call_id
		JOIN report_receipts rr ON rr.work=c.work AND rr.call_id=c.id AND rr.source_service=c.service
		JOIN messages m ON m.work_id=c.work AND m.id=CAST(rr.item_id AS INTEGER)
		  AND json_extract(m.meta,'$.item_id')=c.remote_item_id AND json_extract(m.meta,'$.call_id')=c.id
		WHERE sc.work=? AND c.service=? AND c.action='sleep' AND c.wake='batch'
		ORDER BY m.seq`, r.work, service)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var calls [2]string
	var lastSeq int64
	var total, done int
	for rows.Next() {
		var index, seq int
		var id, remote, exec, observe, result, report, phase, item, at string
		var final bool
		var msgSeq int64
		if err := rows.Scan(&index, &id, &remote, &exec, &observe, &result, &report, &seq, &phase, &final, &item, &msgSeq, &at); err != nil {
			t.Fatal(err)
		}
		total++
		if index < 0 || index > 1 || remote != [2]string{long, short}[index] || id == "" || report == "" || msgSeq <= lastSeq {
			t.Fatalf("第 %d 条消息错配: index=%d call=%s remote=%s report=%s seq=%d", total, index, id, remote, report, msgSeq)
		}
		lastSeq = msgSeq
		if calls[index] == "" {
			if phase != "accepted" || seq != 1 || final {
				t.Fatalf("调用的首条补报应为受理: index=%d phase=%s seq=%d final=%v", index, phase, seq, final)
			}
			calls[index] = id
		} else {
			if done >= len(finished) || remote != finished[done] || calls[index] != id ||
				phase != "done" || seq != 2 || !final || result != item {
				t.Fatalf("终态顺序或归属错误: 第 %d 条 index=%d call=%s phase=%s seq=%d result=%s item=%s", total, index, id, phase, seq, result, item)
			}
			done++
		}
		if index == 0 && !complete {
			if exec != "running" || observe != "waiting" || result != "" {
				t.Fatalf("长计时缺失结果时被提前关闭: %s/%s result=%s", exec, observe, result)
			}
		} else if exec != "done" || observe != "closed" {
			t.Fatalf("已完成调用 %s 状态=%s/%s", id, exec, observe)
		}
		t.Logf("TRACE work=%s event=report service=%s method=sleep index=%d call_id=%s remote_item_id=%s "+
			"report_id=%s report_seq=%d phase=%s final=%v message_id=%s seq=%d at=%s snapshot_size=%d",
			r.work, service, index, id, remote, report, seq, phase, final, item, msgSeq, at, n)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if total != n || done != len(finished) || calls[0] == calls[1] {
		t.Fatalf("调用链不完整: 关联 %d/%d 条，调用=%v", total, n, calls)
	}
}

func (r *traceRun) checkDelivery(t *testing.T) {
	t.Helper()
	r.checkDeliveryCount(t, 1)
}

func (r *traceRun) checkDeliveryCount(t *testing.T, total int) {
	t.Helper()
	var deliver, item string
	err := r.db.QueryRow(`
		SELECT d.deliver_id, d.trigger_item FROM deliveries d
		JOIN works w ON w.id=d.work AND w.entry_id='e2e-boss' AND w.agent_id='reasoner' AND w.status='done'
		JOIN trigger_states t ON t.work=d.work AND t.trigger_kind=d.trigger_kind AND t.trigger_item=d.trigger_item
		JOIN report_receipts rr ON rr.work=d.work AND rr.item_id=d.trigger_item
		JOIN step_calls sc ON sc.work=d.work AND sc.call_id=rr.call_id
		WHERE d.work=? AND d.trigger_kind='report' AND d.state='sent' AND t.state='completed'
		  AND sc.call_index=0 AND rr.final=1`, r.work).Scan(&deliver, &item)
	if err != nil {
		t.Fatalf("未能从第一项调用的终态追溯到答复: %v", err)
	}
	r.count(t, `SELECT COUNT(*) FROM trigger_states WHERE work=? AND trigger_kind='report'`, 1)
	r.count(t, `SELECT COUNT(*) FROM deliveries WHERE work=?`, 1)
	r.portal.mu.Lock()
	defer r.portal.mu.Unlock()
	if deliver == "" || deliver != r.portal.deliverID || r.portal.deliverWork != r.work || r.portal.handlerCalls != total || r.llm.calls.Load() != 2 {
		t.Fatalf("交付不一致: 账本=%s 入口=%s/%s 次数=%d 模型调用=%d", deliver, r.portal.deliverWork, r.portal.deliverID, r.portal.handlerCalls, r.llm.calls.Load())
	}
	t.Logf("TRACE work=%s event=deliver trigger_item=%s deliver_id=%s portal_key=%s state=sent work_status=done "+
		"from=reasoner to=e2e-boss handler_calls=%d model_calls=%d", r.work, item, deliver,
		r.portal.deliverID, r.portal.handlerCalls, r.llm.calls.Load())
}
