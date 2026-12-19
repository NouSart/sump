package store

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/NouSart/sump/protocol/reportsig"
)

func seedJudgmentCall(t *testing.T, st *Store, work string) string {
	t.Helper()
	ctx := context.Background()
	callID, err := st.CreateCall(ctx, work, "shell", "run", CallModeOnce, false, 0, 1000)
	if err != nil {
		t.Fatalf("建 call: %v", err)
	}
	if err := st.SetCallState(ctx, callID, CallObserveWaiting, CallExecRunning, "", ""); err != nil {
		t.Fatalf("call 置 running: %v", err)
	}
	return callID
}

func baseJudgmentInput(work, callID string, now time.Time) JudgmentInput {
	return JudgmentInput{
		Work: work, CallID: callID, Kind: JudgmentKindWaitExpired,
		PolicyKey: "call.exec_timeout_ms", PolicyValue: "1000",
		Cause: "exec_timeout", Summary: "调用超过执行期限仍无终态，执行真相未知。",
		DeadlineAt: "created_at+1000ms", Uncertainty: "execution_outcome_unknown",
		RecommendedAction: "等待并查证：执行结果尚未确定，不要自动重试有副作用的操作。",
		Now:               now,
	}
}

func countJudgmentRows(t *testing.T, st *Store, table, where string, args ...any) int {
	t.Helper()
	var n int
	q := `SELECT COUNT(*) FROM ` + table
	if where != "" {
		q += ` WHERE ` + where
	}
	if err := st.DB().QueryRow(q, args...).Scan(&n); err != nil {
		t.Fatalf("统计 %s: %v", table, err)
	}
	return n
}

func readJudgmentRaw(t *testing.T, st *Store, id string) string {
	t.Helper()
	var line string
	if err := st.DB().QueryRow(
		`SELECT judgment_id||'|'||idempotency_key||'|'||work||'|'||COALESCE(call_id,'')||'|'||kind||'|'||producer||'|'||policy_key||'|'||policy_value||'|'||basis_json||'|'||uncertainty||'|'||recommended_action||'|'||COALESCE(revises_id,'')||'|'||created_at
		   FROM local_judgments WHERE judgment_id = ?`, id).Scan(&line); err != nil {
		t.Fatalf("读判断 %s: %v", id, err)
	}
	return line
}

func TestJudgmentAppendAtomicTriggerIdempotentAndRevises(t *testing.T) {
	const work = "w-judge-1"
	st, _, _, _ := newStepStore(t, work)
	ctx := context.Background()
	callID := seedJudgmentCall(t, st, work)
	now := time.Now().UTC()
	in := baseJudgmentInput(work, callID, now)

	beforeReceipts := countJudgmentRows(t, st, "report_receipts", "work = ?", work)
	beforeMessages := countJudgmentRows(t, st, "messages", "work_id = ?", work)

	res, err := st.AppendJudgmentWithTrigger(ctx, in)
	if err != nil || !res.Created {
		t.Fatalf("首次追加应成功: res=%+v err=%v", res, err)
	}
	j := res.Judgment
	if !strings.HasPrefix(j.JudgmentID, JudgmentIDPrefix) || len(j.JudgmentID) <= len(JudgmentIDPrefix) {
		t.Fatalf("judgment_id 命名空间不对: %q", j.JudgmentID)
	}
	if j.Producer != JudgmentProducerSession || j.RevisesID != "" || j.Kind != JudgmentKindWaitExpired {
		t.Fatalf("判断行字段不对: %+v", j)
	}
	if res.TriggerState != TriggerStatePending {
		t.Fatalf("新判断的触发应 pending: %q", res.TriggerState)
	}
	if countJudgmentRows(t, st, "trigger_states", "work=? AND trigger_kind='judgment' AND trigger_item=? AND state='pending'", work, j.JudgmentID) != 1 {
		t.Fatalf("同事务 judgment 触发不存在或非 pending")
	}
	if got := countJudgmentRows(t, st, "report_receipts", "work = ?", work); got != beforeReceipts {
		t.Fatalf("判断不得写 report_receipts: %d -> %d", beforeReceipts, got)
	}
	if got := countJudgmentRows(t, st, "messages", "work_id = ?", work); got != beforeMessages {
		t.Fatalf("判断不得写消息/工具终态: %d -> %d", beforeMessages, got)
	}
	call, err := st.GetCall(ctx, callID)
	if err != nil || call.Exec != CallExecRunning || call.Phase != "" || call.ResultRef != "" {
		t.Fatalf("判断不得改写 calls 行: %+v err=%v", call, err)
	}
	items, err := ParseJudgmentBasis(j.BasisJSON)
	if err != nil {
		t.Fatalf("basis_json 应可解析且每项带类别: %v", err)
	}
	cats := map[string]bool{}
	for _, it := range items {
		if strings.TrimSpace(it.Category) == "" {
			t.Fatalf("basis 项缺类别: %+v", it)
		}
		cats[it.Category] = true
	}
	for _, want := range []string{JudgmentBasisPolicy, JudgmentBasisCallState, JudgmentBasisUnknownAttempt, JudgmentBasisSessionStatement} {
		if !cats[want] {
			t.Fatalf("basis 缺类别 %q: %+v", want, items)
		}
	}
	if cats[JudgmentBasisSignedVerified] {
		t.Fatalf("无已签回执时不得出现 signed_verified 依据: %+v", items)
	}
	if !strings.Contains(j.Uncertainty, "unknown") || !strings.Contains(j.RecommendedAction, "查证") {
		t.Fatalf("uncertainty/recommended_action 不明确: %q / %q", j.Uncertainty, j.RecommendedAction)
	}
	raw1 := readJudgmentRaw(t, st, j.JudgmentID)

	// 同一事实重复追加：命中幂等键，不新增行/触发。
	again, err := st.AppendJudgmentWithTrigger(ctx, in)
	if err != nil || again.Created || again.Judgment.JudgmentID != j.JudgmentID {
		t.Fatalf("重复追加应幂等返回旧行: %+v err=%v", again, err)
	}
	if n := countJudgmentRows(t, st, "local_judgments", "work = ?", work); n != 1 {
		t.Fatalf("重复追加后应恰 1 行，实际 %d", n)
	}
	if n := countJudgmentRows(t, st, "trigger_states", "work=? AND trigger_kind='judgment'", work); n != 1 {
		t.Fatalf("重复追加后应恰 1 个 judgment 触发，实际 %d", n)
	}

	// 同一事实不改写却想追加「修订」：幂等键相同，不产生新行（无新证据不追加）。
	sameFactRev := in
	sameFactRev.RevisesID = j.JudgmentID
	sameFactRev.Cause = "no_new_evidence"
	if r, err := st.AppendJudgmentWithTrigger(ctx, sameFactRev); err != nil || r.Created || r.Judgment.JudgmentID != j.JudgmentID {
		t.Fatalf("同一事实不得追加新判断: %+v err=%v", r, err)
	}

	// 新证据到来（calls 状态元组进入水位）：修订新行指 revises_id；旧行原样；修订不登记新触发。
	if err := st.SetCallState(ctx, callID, CallObserveNotWaiting, CallExecUnknown, "", "owner_unreachable"); err != nil {
		t.Fatalf("模拟新证据改 calls 状态: %v", err)
	}
	revIn := in
	revIn.Now = now.Add(time.Second)
	revIn.RevisesID = j.JudgmentID
	revIn.Cause = "new_evidence"
	revIn.Summary = "新事实到来，追加修订判断。"
	revRes, err := st.AppendJudgmentWithTrigger(ctx, revIn)
	if err != nil || !revRes.Created {
		t.Fatalf("修订追加应成功: %+v err=%v", revRes, err)
	}
	if revRes.Judgment.RevisesID != j.JudgmentID || revRes.Judgment.JudgmentID == j.JudgmentID {
		t.Fatalf("修订行 revises_id 不对: %+v", revRes.Judgment)
	}
	if revRes.TriggerState != "" || countJudgmentRows(t, st, "trigger_states", "work=? AND trigger_kind='judgment'", work) != 1 {
		t.Fatalf("修订行不得登记新 judgment 触发: state=%q", revRes.TriggerState)
	}
	if got := readJudgmentRaw(t, st, j.JudgmentID); got != raw1 {
		t.Fatalf("旧判断行被改写:\n旧: %s\n今: %s", raw1, got)
	}
	if _, ok := cats[JudgmentBasisPriorJudgment]; ok {
		t.Fatalf("首次判断不应有 prior_judgment")
	}
	revCats, err := ParseJudgmentBasis(revRes.Judgment.BasisJSON)
	if err != nil {
		t.Fatal(err)
	}
	hasPrior := false
	for _, it := range revCats {
		if it.Category == JudgmentBasisPriorJudgment && it.Ref == j.JudgmentID {
			hasPrior = true
		}
	}
	if !hasPrior {
		t.Fatalf("修订依据应指向被修订旧判断: %s", revRes.Judgment.BasisJSON)
	}
	// 修订重放幂等。
	revAgain, err := st.AppendJudgmentWithTrigger(ctx, revIn)
	if err != nil || revAgain.Created || revAgain.Judgment.JudgmentID != revRes.Judgment.JudgmentID {
		t.Fatalf("修订重放应幂等: %+v err=%v", revAgain, err)
	}
	// 链：最新未取代与链头均为修订行。
	latest, found, err := st.LatestJudgmentForCall(ctx, work, callID)
	if err != nil || !found || latest.JudgmentID != revRes.Judgment.JudgmentID {
		t.Fatalf("LatestJudgmentForCall 应为修订行: %+v found=%v err=%v", latest, found, err)
	}
	head, found, err := st.LatestJudgmentInChain(ctx, work, j.JudgmentID)
	if err != nil || !found || head.JudgmentID != revRes.Judgment.JudgmentID {
		t.Fatalf("LatestJudgmentInChain 应到修订行: %+v found=%v err=%v", head, found, err)
	}
	// 再修订已被取代的行 → 冲突，零写入（先推进水位得到不同的幂等键）。
	if _, err := st.DB().Exec(`UPDATE calls SET updated_at = ? WHERE id = ?`, now.Add(3*time.Second).Format(time.RFC3339Nano), callID); err != nil {
		t.Fatal(err)
	}
	fork := in
	fork.Now = now.Add(2 * time.Second)
	fork.RevisesID = j.JudgmentID
	fork.Cause = "fork"
	if _, err := st.AppendJudgmentWithTrigger(ctx, fork); !errors.Is(err, ErrJudgmentConflict) {
		t.Fatalf("对已取代判断再修订应冲突: %v", err)
	}
	if n := countJudgmentRows(t, st, "local_judgments", "work = ?", work); n != 2 {
		t.Fatalf("冲突后不应新增判断: %d", n)
	}
	// 读权限按 (work, judgment_id) 精确匹配。
	if _, found, err := st.GetJudgment(ctx, work, j.JudgmentID); err != nil || !found {
		t.Fatalf("本 work 应可读: found=%v err=%v", found, err)
	}
	if _, found, err := st.GetJudgment(ctx, "other-work", j.JudgmentID); err != nil || found {
		t.Fatalf("别的 work 不得读到: found=%v err=%v", found, err)
	}
	if ok, err := st.JudgmentExists(ctx, work, j.JudgmentID); err != nil || !ok {
		t.Fatalf("JudgmentExists 本 work 应为 true: %v %v", ok, err)
	}
	if ok, err := st.JudgmentExists(ctx, work, " "); err != nil || ok {
		t.Fatalf("空白 judgment_id 应为 false: %v %v", ok, err)
	}
}

func TestJudgmentAppendRollbackLeavesNoRowOrTrigger(t *testing.T) {
	const work = "w-judge-rollback"
	st, _, _, _ := newStepStore(t, work)
	ctx := context.Background()
	callID := seedJudgmentCall(t, st, work)
	if _, err := st.DB().Exec(`CREATE TRIGGER inject_fail_trigger BEFORE INSERT ON trigger_states
		BEGIN SELECT RAISE(ABORT, 'inject judgment trigger failure'); END`); err != nil {
		t.Fatal(err)
	}
	_, err := st.AppendJudgmentWithTrigger(ctx, baseJudgmentInput(work, callID, time.Now()))
	if err == nil {
		t.Fatal("触发插入被注入失败时应返回错误")
	}
	if n := countJudgmentRows(t, st, "local_judgments", "work = ?", work); n != 0 {
		t.Fatalf("回滚后判断不得存在: %d", n)
	}
	if n := countJudgmentRows(t, st, "trigger_states", "work = ? AND trigger_kind='judgment'", work); n != 0 {
		t.Fatalf("回滚后触发不得存在: %d", n)
	}
	if _, err := st.DB().Exec(`DROP TRIGGER inject_fail_trigger`); err != nil {
		t.Fatal(err)
	}
	res, err := st.AppendJudgmentWithTrigger(ctx, baseJudgmentInput(work, callID, time.Now()))
	if err != nil || !res.Created {
		t.Fatalf("解除注入后应可追加: %+v err=%v", res, err)
	}
}

func TestEnsureTriggerPendingViaKeepsCompletedClosed(t *testing.T) {
	st, _, _, item := newStepStore(t, "w-judge-ensure")
	ctx := context.Background()
	now := time.Now().UTC()
	if err := st.SetTriggerState(ctx, "w-judge-ensure", "user", item, TriggerStateCompleted, ""); err != nil {
		t.Fatal(err)
	}
	tx, err := st.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	state, err := ensureTriggerPendingVia(ctx, tx, "w-judge-ensure", "user", item, now)
	if err != nil {
		_ = tx.Rollback()
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if state != TriggerStateCompleted {
		t.Fatalf("已 completed 的触发不得被重新打开: %q", state)
	}
	row := triggerRowForJudgment(t, st, "w-judge-ensure", "user", item)
	if row.State != TriggerStateCompleted {
		t.Fatalf("completed 状态被改写: %+v", row)
	}
}

func triggerRowForJudgment(t *testing.T, st *Store, work, kind, item string) TriggerStateRow {
	t.Helper()
	rows, err := st.ListTriggerStates(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rows {
		if r.Work == work && r.TriggerKind == kind && r.TriggerItem == item {
			return r
		}
	}
	t.Fatalf("触发行不存在: %s/%s/%s", work, kind, item)
	return TriggerStateRow{}
}

func signedFinalReportInput(work, callID, reportID, phase string, seq int64, final bool) V2RecordInput {
	content := "shell real final " + phase
	return V2RecordInput{
		ConversationID: "conv-" + work, Role: "tool", Kind: "tool_result", Content: content,
		Meta: `{"tool":"shell"}`, TaskID: "task-" + work, WorkID: work, Visibility: "work",
		ClientItemID: "report:shell:" + reportID, PayloadHash: strings.Repeat("b", 64),
		Report: &V2ReportInput{
			SourceService: "shell", ReportID: reportID, ReportSeq: seq, CallID: callID,
			Phase: phase, Final: final, RemoteItemID: "item-1",
			Provenance: ProvenanceSignedVerified, SourceKind: SourceKindOwnerTool,
			RawPhase: phase, RawItemID: "item-1", RawTextSHA256: reportsig.TextSHA256(content),
			SigAlg: SigAlgEd25519, Sig: bytes.Repeat([]byte{7}, 64), SignerKeyFP: strings.Repeat("a", 64),
			InboundWitnessJSON: `{"authMode":"strict","authenticated":true,"peerID":"shell","claimedID":"shell","method":"report_result","frameID":"f-1","workID":"` + work + `","callID":"` + callID + `"}`,
		},
	}
}

func TestRecordV2AtomicSignedFinalRevisesJudgmentSameTx(t *testing.T) {
	const work = "w-judge-f15"
	st, _, _, _ := newStepStore(t, work)
	ctx := context.Background()
	callID := seedJudgmentCall(t, st, work)
	res, err := st.AppendJudgmentWithTrigger(ctx, baseJudgmentInput(work, callID, time.Now().UTC()))
	if err != nil {
		t.Fatal(err)
	}
	old := res.Judgment
	oldRaw := readJudgmentRaw(t, st, old.JudgmentID)

	in := signedFinalReportInput(work, callID, "r-signed-1", "done", 1, true)
	got, err := st.RecordV2Atomic(ctx, in)
	if err != nil || got.Deduped {
		t.Fatalf("已签终态报告应新入账: %+v err=%v", got, err)
	}
	if n := countJudgmentRows(t, st, "local_judgments", "work = ?", work); n != 2 {
		t.Fatalf("迟到已签终态应追加 1 条修订判断（共 2 行），实际 %d", n)
	}
	if n := countJudgmentRows(t, st, "trigger_states", "work = ? AND trigger_kind='judgment'", work); n != 1 {
		t.Fatalf("修订不得登记新 judgment 触发，实际 %d", n)
	}
	if n := countJudgmentRows(t, st, "report_receipts", "work = ?", work); n != 1 {
		t.Fatalf("账本应恰一条已签回执: %d", n)
	}
	if n := countJudgmentRows(t, st, "messages", "work_id = ? AND kind = 'tool_result'", work); n != 1 {
		t.Fatalf("工具结果消息应恰一条: %d", n)
	}
	if raw := readJudgmentRaw(t, st, old.JudgmentID); raw != oldRaw {
		t.Fatalf("旧判断行不得被修改:\n旧: %s\n今: %s", oldRaw, raw)
	}
	latest, found, err := st.LatestJudgmentForCall(ctx, work, callID)
	if err != nil || !found {
		t.Fatalf("读最新判断: found=%v err=%v", found, err)
	}
	if latest.RevisesID != old.JudgmentID || latest.Kind != old.Kind || latest.JudgmentID == old.JudgmentID {
		t.Fatalf("修订行应指回旧判断且保持类别: %+v", latest)
	}
	if latest.RecommendedAction == "" || latest.Uncertainty == "" || latest.BasisJSON == "" {
		t.Fatalf("修订行缺 uncertainty/action/basis: %+v", latest)
	}
	items, err := ParseJudgmentBasis(latest.BasisJSON)
	if err != nil {
		t.Fatal(err)
	}
	signedRef := ""
	priorRef := ""
	for _, it := range items {
		if it.Category == JudgmentBasisSignedVerified {
			signedRef = it.Ref
		}
		if it.Category == JudgmentBasisPriorJudgment {
			priorRef = it.Ref
		}
	}
	if signedRef != "shell/r-signed-1" || priorRef != old.JudgmentID {
		t.Fatalf("修订依据应引用 signed_verified 回执并指回旧判断: signed=%q prior=%q basis=%s", signedRef, priorRef, latest.BasisJSON)
	}
	call, err := st.GetCall(ctx, callID)
	if err != nil {
		t.Fatal(err)
	}
	if call.Exec != CallExecDone || call.Phase != CallPhaseDone || call.ResultRef != got.ItemID {
		t.Fatalf("calls 应按真实已签报告推进: %+v", call)
	}
	// 同一报告重放：不重复入账、不新增判断。
	dup, err := st.RecordV2Atomic(ctx, in)
	if err != nil || !dup.Deduped {
		t.Fatalf("已签报告重放应命中既有回执: %+v err=%v", dup, err)
	}
	if n := countJudgmentRows(t, st, "local_judgments", "work = ?", work); n != 2 {
		t.Fatalf("重放不得新增判断: %d", n)
	}
}

func TestRecordV2AtomicSignedProgressDoesNotReviseJudgment(t *testing.T) {
	const work = "w-judge-progress"
	st, _, _, _ := newStepStore(t, work)
	ctx := context.Background()
	callID := seedJudgmentCall(t, st, work)
	if _, err := st.AppendJudgmentWithTrigger(ctx, baseJudgmentInput(work, callID, time.Now().UTC())); err != nil {
		t.Fatal(err)
	}
	in := signedFinalReportInput(work, callID, "r-signed-progress", "accepted", 1, false)
	if _, err := st.RecordV2Atomic(ctx, in); err != nil {
		t.Fatalf("非终态已签报告应可入账: %v", err)
	}
	if n := countJudgmentRows(t, st, "local_judgments", "work = ?", work); n != 1 {
		t.Fatalf("非 final 报告不得刷新修订行: %d", n)
	}
	// 进度类（SkipLedger）即使 final 也不修订。
	progress := signedFinalReportInput(work, callID, "r-signed-progress-2", "done", 2, true)
	progress.Report.SkipLedger = true
	if _, err := st.RecordV2Atomic(ctx, progress); err != nil {
		t.Fatalf("进度类已签报告应可入账: %v", err)
	}
	if n := countJudgmentRows(t, st, "local_judgments", "work = ?", work); n != 1 {
		t.Fatalf("SkipLedger 进度类报告不得刷新修订行: %d", n)
	}
}

func TestRecordV2AtomicRevisionFailureRollsBackWholeReport(t *testing.T) {
	const work = "w-judge-f15-rb"
	st, _, _, _ := newStepStore(t, work)
	ctx := context.Background()
	callID := seedJudgmentCall(t, st, work)
	if _, err := st.AppendJudgmentWithTrigger(ctx, baseJudgmentInput(work, callID, time.Now().UTC())); err != nil {
		t.Fatal(err)
	}
	if _, err := st.DB().Exec(`CREATE TRIGGER inject_fail_revision BEFORE INSERT ON local_judgments
		WHEN NEW.revises_id IS NOT NULL BEGIN SELECT RAISE(ABORT, 'inject revision failure'); END`); err != nil {
		t.Fatal(err)
	}
	_, err := st.RecordV2Atomic(ctx, signedFinalReportInput(work, callID, "r-signed-rb", "done", 1, true))
	if err == nil {
		t.Fatal("修订写入被注入失败时报告入账应整笔失败")
	}
	if n := countJudgmentRows(t, st, "report_receipts", "work = ?", work); n != 0 {
		t.Fatalf("修订失败必须回滚 report_receipts: %d", n)
	}
	if n := countJudgmentRows(t, st, "messages", "work_id = ? AND kind = 'tool_result'", work); n != 0 {
		t.Fatalf("修订失败必须回滚工具结果消息: %d", n)
	}
	if n := countJudgmentRows(t, st, "local_judgments", "work = ?", work); n != 1 {
		t.Fatalf("修订失败后只应剩旧判断: %d", n)
	}
	call, err := st.GetCall(ctx, callID)
	if err != nil {
		t.Fatal(err)
	}
	if call.Exec != CallExecRunning || call.Phase != "" || call.ResultRef != "" {
		t.Fatalf("修订失败必须回滚 calls 推进: %+v", call)
	}
	// 失败回滚后解除注入，同报告重试应成功并恰好产生一条回执、一条工具消息、一条修订。
	if _, err := st.DB().Exec(`DROP TRIGGER inject_fail_revision`); err != nil {
		t.Fatal(err)
	}
	if _, err := st.RecordV2Atomic(ctx, signedFinalReportInput(work, callID, "r-signed-rb", "done", 1, true)); err != nil {
		t.Fatalf("解除注入后同报告重试应成功: %v", err)
	}
	if n := countJudgmentRows(t, st, "report_receipts", "work = ?", work); n != 1 {
		t.Fatalf("重试成功后应恰 1 条回执: %d", n)
	}
	if n := countJudgmentRows(t, st, "messages", "work_id = ? AND kind = 'tool_result'", work); n != 1 {
		t.Fatalf("重试成功后应恰 1 条工具消息: %d", n)
	}
	if n := countJudgmentRows(t, st, "local_judgments", "work = ?", work); n != 2 {
		t.Fatalf("重试成功后应恰 2 条判断（旧＋修订）: %d", n)
	}
}

func TestJudgmentBasisNeverUpgradesLegacyOrUnsigned(t *testing.T) {
	const work = "w-judge-legacy"
	st, _, _, _ := newStepStore(t, work)
	ctx := context.Background()
	callID := seedJudgmentCall(t, st, work)
	// 直接种一条 legacy 回执（模拟旧历史行的分类读取，不经过新写入口）。
	if _, err := st.DB().Exec(
		`INSERT INTO report_receipts(work, source_service, report_id, payload_hash, item_id, call_id, report_seq, phase, final, created_at)
		 VALUES(?, 'shell', 'reconcile-timeout:'||?, 'oldhash', '91', ?, 1, 'timeout', 1, '2026-01-01T00:00:00Z')`,
		work, callID, callID); err != nil {
		t.Fatal(err)
	}
	res, err := st.AppendJudgmentWithTrigger(ctx, baseJudgmentInput(work, callID, time.Now().UTC()))
	if err != nil {
		t.Fatal(err)
	}
	items, err := ParseJudgmentBasis(res.Judgment.BasisJSON)
	if err != nil {
		t.Fatal(err)
	}
	var sawLegacy, sawSigned bool
	for _, it := range items {
		switch it.Category {
		case JudgmentBasisLegacyHistory:
			sawLegacy = true
		case JudgmentBasisSignedVerified:
			sawSigned = true
		}
	}
	if !sawLegacy || sawSigned {
		t.Fatalf("legacy 回执只能作 legacy_history 依据，不能升级成 signed_verified: %s", res.Judgment.BasisJSON)
	}
	var basis []JudgmentBasisItem
	if err := json.Unmarshal([]byte(res.Judgment.BasisJSON), &basis); err != nil || len(basis) == 0 {
		t.Fatalf("basis_json 必须是带类别的数组: %v", err)
	}
	if _, err := st.AppendJudgmentWithTrigger(ctx, JudgmentInput{Work: work, CallID: callID, Kind: JudgmentKindWaitExpired}); !errors.Is(err, ErrJudgmentInvalid) {
		t.Fatalf("缺字段判断应被拒: %v", err)
	}
}
