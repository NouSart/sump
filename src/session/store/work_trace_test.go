package store

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/NouSart/sump/spv2"
)

func TestReadWorkTrace(t *testing.T) {
	path := filepath.Join(t.TempDir(), "测试 #1 %20 + 库.db")
	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := t.Context()
	const work = "work-private"
	ensureCallsWork(t, st, work, "owner-private")
	ensureCallsWork(t, st, "other", "another-owner")
	if err := st.SetWorkCapToken(ctx, work, "cap-private"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateCall(ctx, "other", "service-private", "read", CallModeOnce, false, 0, 0); err != nil {
		t.Fatal(err)
	}
	claim, err := st.ClaimTrigger(ctx, work, "user", "input-private", time.Minute, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	in := stepCommitInput(work, "input-private", claim.ClaimID, "c1", "", time.Now())
	in.OutcomeKind = "calls"
	for range 2 {
		in.Calls = append(in.Calls, StepCallInput{Service: "service-private", Action: "action-private", Name: "tool-private", Arguments: "{}", Wake: CallWakeBatch, Input: []byte("input-private")})
	}
	receipt, err := st.CommitStepAtomic(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	record := func(idx int, phase string, seq int64, id string, final bool) V2RecordResult {
		t.Helper()
		row := recReport("", recHashA, "service-private", id, receipt.Calls[idx].CallID, phase, seq, final)
		row.WorkID, row.Kind, row.Role = work, "tool_result", "tool"
		row.Report.RemoteItemID = "handle-private-" + receipt.Calls[idx].CallID
		row.Report.WakePolicy = CallWakeBatch
		res, err := st.RecordV2Atomic(ctx, row)
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	record(0, "accepted", 1, "ack-private-0", false)
	record(1, "accepted", 1, "ack-private-1", false)
	record(1, "done", 2, "short-private", true)
	if !record(1, "done", 2, "short-private", true).Deduped {
		t.Fatal("相同补报重放应复用原记录")
	}
	mid, err := ReadWorkTrace(ctx, path, work)
	if err != nil {
		t.Fatal(err)
	}
	if len(mid.Calls) != 2 || len(mid.Reports) != 3 || len(mid.Triggers) != 1 || len(mid.Deliveries) != 0 ||
		mid.Calls[0].Exec != "running" || mid.Calls[0].Result != "" || mid.Calls[1].Exec != "done" || mid.Calls[1].Result != mid.Reports[2].Message {
		t.Fatalf("未区分已受理与已完成: %+v", mid)
	}
	dataMid, err := json.Marshal(mid)
	if err != nil || !bytes.Contains(dataMid, []byte(`"call_index":0`)) || !bytes.Contains(dataMid, []byte(`"call_index":1`)) {
		t.Fatal("无法从同一批的追踪快照还原两项调用的原始序号")
	}
	for i, c := range mid.Calls {
		if c.CallIndex == nil || *c.CallIndex != i || c.Remote == "" || c.Remote != mid.Reports[i].Remote {
			t.Fatal("受理补报的句柄不能关联到对应调用")
		}
	}
	long := record(0, "done", 2, "long-private", true)
	claim, err = st.ClaimTrigger(ctx, work, "report", long.ItemID, time.Minute, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	out := stepCommitInput(work, long.ItemID, claim.ClaimID, "c1", "", time.Now())
	out.TriggerKind, out.OutcomeKind, out.Text, out.DeliverPayload = "report", "final", "answer-private", []byte("answer-private")
	if _, err = st.CommitStepAtomic(ctx, out); err != nil {
		t.Fatal(err)
	}
	pending, err := ReadWorkTrace(ctx, path, work)
	if err != nil || len(pending.Deliveries) != 1 || pending.Deliveries[0].State != "pending" {
		t.Fatalf("交付未确认: %+v %v", pending, err)
	}
	if err := st.CompleteTrigger(ctx, work, "report", long.ItemID); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	got, err := ReadWorkTrace(ctx, path, work)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != spv2.WorkDone || len(got.Calls) != 2 || len(got.Reports) != 4 || len(got.Triggers) != 2 || len(got.Deliveries) != 1 {
		t.Fatalf("追踪不完整或混入其他工作: %+v", got)
	}
	a, b, trigger, delivery := got.Calls[0], got.Calls[1], got.Triggers[1], got.Deliveries[0]
	if a.ID == b.ID || a.Service != b.Service || a.Method != b.Method || a.Trigger != b.Trigger || a.Trigger != got.Triggers[0].ID ||
		a.Remote == b.Remote || a.Remote == "" || b.Remote == "" || got.Reports[3].Call != a.ID || got.Reports[2].Call != b.ID ||
		a.Service != got.Reports[3].Source || a.Result != got.Reports[3].Message || b.Result != got.Reports[2].Message ||
		trigger.Item != a.Result || trigger.ID != delivery.Trigger || delivery.State != "sent" || trigger.State != "completed" {
		t.Fatalf("两次调用、补报和交付的关联不一致: %+v", got)
	}
	if again, err := ReadWorkTrace(ctx, path, work); err != nil || !reflect.DeepEqual(again, got) {
		t.Fatal("相同数据两次读取不一致")
	}
	data, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	for _, raw := range []string{"private", "owner 的结构化补充", "reasoner", "frontend", claim.ClaimID, receipt.Calls[0].CallID, receipt.Calls[1].CallID, path} {
		if bytes.Contains(data, []byte(raw)) {
			t.Fatal("追踪含原始标识或业务数据")
		}
	}
	after, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatal("只读追踪改变了数据库文件")
	}
}

func TestWorkTraceKeepsRecordedStepOrder(t *testing.T) {
	path := filepath.Join(t.TempDir(), "order.db")
	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := t.Context()
	ensureCallsWork(t, st, "w", "owner")
	var ids []string
	for range 2 {
		id, err := st.CreateCall(ctx, "w", "svc", "read", CallModeOnce, false, 0, 0)
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	add := func(index int, id string) {
		t.Helper()
		if _, err := st.DB().Exec(`INSERT INTO step_calls(work,trigger_kind,trigger_item,call_index,call_id,created_at)
			SELECT work,'user','private-trigger',?,id,created_at FROM calls WHERE id=?`, index, id); err != nil {
			t.Fatal(err)
		}
	}
	add(0, ids[1])
	add(1, ids[0])
	got, err := ReadWorkTrace(ctx, path, "w")
	if err != nil || len(got.Calls) != 2 || got.Calls[0].CallIndex == nil || *got.Calls[0].CallIndex != 1 ||
		got.Calls[1].CallIndex == nil || *got.Calls[1].CallIndex != 0 {
		t.Fatalf("批内序号不能从插入顺序推断: %+v %v", got, err)
	}
	add(2, ids[0])
	got, err = ReadWorkTrace(ctx, path, "w")
	if err == nil || strings.Contains(err.Error(), ids[0]) || !reflect.DeepEqual(got, WorkTrace{}) {
		t.Fatal("同一调用对应多个步骤时应拒绝输出歧义快照")
	}
}

func TestWorkTraceRequiresExistingWork(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "missing.db")
	if _, err := ReadWorkTrace(ctx, path, "w"); err == nil {
		t.Fatal("缺失的库不应成功")
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("不应创建新库")
	}
	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ensureCallsWork(t, st, "w", "owner")
	if _, err := ReadWorkTrace(ctx, path, "other"); !errors.Is(err, ErrWorkNotFound) {
		t.Fatalf("未知工作: %v", err)
	}
	if _, err := ReadWorkTrace(ctx, path, " "); err == nil {
		t.Fatal("空编号不应成功")
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := ReadWorkTrace(cancelled, path, "w"); err == nil {
		t.Fatal("已取消请求不应返回数据")
	}
	if _, err = st.DB().Exec("PRAGMA user_version=999"); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadWorkTrace(ctx, path, "w"); err == nil || strings.Contains(err.Error(), path) {
		t.Fatal("应拒绝不匹配的会话库且不返回路径")
	}
}

func TestWorkTracePartialAndUnknownFacts(t *testing.T) {
	path := filepath.Join(t.TempDir(), "partial.db")
	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := t.Context()
	ensureCallsWork(t, st, "w1", "owner")
	id, err := st.CreateCall(ctx, "w1", "svc", "op", CallModeOnce, false, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	for i, phase := range []string{"accepted", "private-phase", "outcome_unknown"} {
		row := recReport("", recHashA, "svc", phase, id, phase, int64(i+1), i == 2)
		row.Report.SkipLedger = i != 0
		if _, err := st.RecordV2Atomic(ctx, row); err != nil {
			t.Fatal(err)
		}
	}
	got, err := ReadWorkTrace(ctx, path, "w1")
	if err != nil {
		t.Fatal(err)
	}
	if data, err := json.Marshal(got); err != nil || bytes.Contains(data, []byte(`"call_index"`)) {
		t.Fatal("没有步骤归属的调用不能默认是批内第一项")
	}
	if len(got.Calls) != 1 || got.Calls[0].Result != "" || got.Calls[0].Remote != "" || got.Calls[0].Trigger != "" ||
		len(got.Reports) != 3 || got.Reports[1].Phase != "other" || got.Reports[2].Phase != "outcome_unknown" || !got.Reports[2].Final {
		t.Fatalf("未知终止观察不能推断成功，也不应有虚构句柄: %+v", got)
	}
	if _, err = st.DB().Exec("UPDATE report_receipts SET created_at='private-time' WHERE report_seq=2"); err != nil {
		t.Fatal(err)
	}
	got, err = ReadWorkTrace(ctx, path, "w1")
	if err == nil || strings.Contains(err.Error(), "private-time") || !reflect.DeepEqual(got, WorkTrace{}) {
		t.Fatal("错误记录不得泄露原值或输出残缺快照")
	}
}

func TestWorkTracePreservesResultUncertainty(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "awaiting.db")
	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ensureCallsWork(t, st, "w", "owner")
	id, err := st.CreateCall(ctx, "w", "one", "read", CallModeOnce, false, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SetCallRemote(ctx, id, "remote"); err != nil {
		t.Fatal(err)
	}
	if err := st.SetCallState(ctx, id, CallObserveWaiting, CallExecRunning, "", ""); err != nil {
		t.Fatal(err)
	}
	if err := st.SetCallState(ctx, id, CallObserveClosed, CallExecDone, CallPhaseDone, CallReasonReportPending); err != nil {
		t.Fatal(err)
	}
	second, err := st.CreateCall(ctx, "w", "two", "read", CallModeOnce, false, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SetCallRemote(ctx, second, "remote"); err != nil {
		t.Fatal(err)
	}
	if err := st.SetCallRemoteMayContinue(ctx, second, true); err != nil {
		t.Fatal(err)
	}
	check := func(want string) {
		t.Helper()
		got, err := ReadWorkTrace(ctx, path, "w")
		if err != nil || len(got.Calls) != 2 || len(got.Reports) != 0 {
			t.Fatalf("未知结果不应伪造工具回执: %+v %v", got, err)
		}
		a, b := got.Calls[0], got.Calls[1]
		if a.Exec != CallExecDone || a.Result != "" || a.Awaiting != want || a.MayContinue ||
			b.Awaiting != "" || !b.MayContinue || a.Service == b.Service || a.Method == b.Method || a.Remote == b.Remote {
			t.Fatalf("未区分服务作用域或对账状态: %+v %+v", a, b)
		}
	}
	check("pending")
	if _, err = st.AppendJudgmentWithTrigger(ctx, baseJudgmentInput("w", id, time.Now())); err != nil {
		t.Fatal(err)
	}
	check("pending") // 有等待判断仍未收到实际补报。
}

func TestWorkTraceAgentSyncReport(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "sync.db")
	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ensureCallsWork(t, st, "w", "owner")
	id, err := st.CreateCallWithOptions(ctx, "w", "one", "read", CallModeOnce, false, 0, 0, CallOptions{Sync: true})
	if err != nil {
		t.Fatal(err)
	}
	for i, phase := range []string{"accepted", "done"} {
		row := recReport("", recHashA, "reasoner", phase, id, phase, int64(i+1), i == 1)
		row.WorkID = "w"
		if _, err = st.RecordV2Atomic(ctx, row); err != nil {
			t.Fatal(err)
		}
	}
	got, err := ReadWorkTrace(ctx, path, "w")
	if err != nil || len(got.Calls) != 1 || len(got.Reports) != 2 || !got.Calls[0].Sync ||
		got.Reports[1].Source != got.Agent || got.Agent == got.Calls[0].Service ||
		got.Reports[1].Message != got.Calls[0].Result {
		t.Fatalf("同步代报的来源或结果引用丢失: %+v %v", got, err)
	}
}

func TestWorkTraceSeparatesJudgmentAndLateReport(t *testing.T) {
	path := filepath.Join(t.TempDir(), "judgment.db")
	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	const work = "work-private"
	ctx := t.Context()
	ensureCallsWork(t, st, work, "owner")
	id := seedJudgmentCall(t, st, work)
	in := baseJudgmentInput(work, id, time.Now().UTC())
	in.Summary = "summary-private"
	local, err := st.AppendJudgmentWithTrigger(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	initial, err := ReadWorkTrace(ctx, path, work)
	if err != nil || len(initial.Judgments) != 1 || len(initial.Reports) != 0 || len(initial.Triggers) != 1 ||
		initial.Triggers[0].Kind != JudgmentTriggerKind || initial.Triggers[0].Item != "J1" ||
		initial.Judgments[0].ID != "J1" || initial.Judgments[0].Call != "C1" || initial.Judgments[0].Revises != "" {
		t.Fatalf("本地判断与真实回执混淆: %+v %v", initial, err)
	}
	report := signedFinalReportInput(work, id, "receipt-private", "done", 1, true)
	if _, err := st.RecordV2Atomic(ctx, report); err != nil {
		t.Fatal(err)
	}
	got, err := ReadWorkTrace(ctx, path, work)
	if err != nil || len(got.Judgments) != 2 || len(got.Reports) != 1 || len(got.Triggers) != 1 ||
		got.Judgments[1].Revises != "J1" || got.Judgments[1].ID != "J2" || got.Judgments[1].Call != got.Reports[0].Call ||
		got.Reports[0].Provenance != ProvenanceSignedVerified || got.Reports[0].Message != "M1" {
		t.Fatalf("迟到回执、修订与触发的关联错误: %+v %v", got, err)
	}
	data, err := json.Marshal(got)
	if err != nil || bytes.Contains(data, []byte("private")) || bytes.Contains(data, []byte(local.Judgment.JudgmentID)) ||
		bytes.Contains(data, []byte(report.Report.SignerKeyFP)) {
		t.Fatal("追踪不应导出判断正文、原始编号或签名者指纹")
	}
}

func TestWorkTraceRowLimit(t *testing.T) {
	path := filepath.Join(t.TempDir(), "many.db")
	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ensureCallsWork(t, st, "w", "owner")
	if _, err = st.DB().Exec(`WITH RECURSIVE ids(n) AS (VALUES(1) UNION ALL SELECT n+1 FROM ids WHERE n<?)
		INSERT INTO trigger_states(work,trigger_kind,trigger_item,state,created_at,updated_at)
		SELECT 'w','user',CAST(n AS TEXT),'completed',created_at,updated_at FROM ids,works`, traceMaxRows); err != nil {
		t.Fatal(err)
	}
	if got, err := ReadWorkTrace(t.Context(), path, "w"); err != nil || len(got.Triggers) != traceMaxRows {
		t.Fatalf("上限内应完整输出，得到 %d: %v", len(got.Triggers), err)
	}
	if _, err = st.CreateCall(t.Context(), "w", "svc", "op", CallModeOnce, false, 0, 0); err != nil {
		t.Fatal(err)
	}
	if got, err := ReadWorkTrace(t.Context(), path, "w"); !errors.Is(err, ErrTraceTooLarge) || !reflect.DeepEqual(got, WorkTrace{}) {
		t.Fatalf("跨表超限时必须拒绝整份快照: %v", err)
	}
}
