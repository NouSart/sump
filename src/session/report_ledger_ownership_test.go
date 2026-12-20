package session

// F-1 回归（规格 §3.3 H12 第 1 / 9 项）：Report != nil 时 ConversationID / TaskID
// 一律取账本 calls 行投影，不得回落到 "default" 或 TaskIDOfWork；账本无会话归属时
// 硬拒零副作用。普通 store（Report == nil）的既有回落语义保持不变。

import (
	"context"
	"testing"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/protocol/reportsig"
	"github.com/NouSart/sump/session/store"
	"github.com/NouSart/sump/spv2"
)

func TestAdmissionReportRejectsCallWithoutLedgerConversation(t *testing.T) {
	const original = "账本无会话归属的有效签补报"
	for _, path := range []string{"store_report", "report_result"} {
		t.Run(path, func(t *testing.T) {
			env, fx := t9Fresh(t, t9ModeStrict, "adm-f1-"+path, "shell", "frontend")
			if _, err := env.st.DB().Exec(`UPDATE works SET task = '' WHERE id = ?`, fx.work); err != nil {
				t.Fatalf("解除 work 任务关联: %v", err)
			}
			row, err := env.st.GetCall(context.Background(), fx.call)
			if err != nil {
				t.Fatalf("读取 call 账本: %v", err)
			}
			if row.Task != "" || row.ConversationID != "" {
				t.Fatalf("夹具前提不成立：未挂任务的 work 的 call 账本应无 task/conversation，实际 task=%q conversation=%q", row.Task, row.ConversationID)
			}
			conn := env.conn(t, "shell")
			before := t9TakeSnapshot(t, env.st)
			switch path {
			case "store_report":
				p := t9CanonicalStoreReport(fx, "r-f1-store", original)
				_, err = admSendStore(t, conn, fx, "shell", reportsig.RoleOwnerTool, p)
			case "report_result":
				p := protocol.AsyncResultPayload{
					ItemID: "item-1", Phase: "done", Text: original, Final: true,
					ReportID: "r-f1-result", ReportSeq: 1,
				}
				_, err = admSendResult(t, env, conn, fx, "shell", reportsig.RoleOwnerTool, p)
			}
			if !admExpectReject(t, err, spv2.CodeInvalidArgument, reportReasonReportShapeInvalid, admBool(false)) {
				t.Fatalf("空会话归属的 call 必须硬拒: %v", err)
			}
			after := t9TakeSnapshot(t, env.st)
			t9RequireNoBusinessWrite(t, before, after)
			if n := t9OneRowCount(t, env.st, `SELECT COUNT(*) FROM messages`); n != 0 {
				t.Fatalf("不得写入 messages，实际 %d 行", n)
			}
			if n := t9OneRowCount(t, env.st, `SELECT COUNT(*) FROM report_receipts`); n != 0 {
				t.Fatalf("不得写入 report_receipts，实际 %d 行", n)
			}
			if n := t9OneRowCount(t, env.st, `SELECT COUNT(*) FROM store_receipts`); n != 0 {
				t.Fatalf("不得写入 store_receipts，实际 %d 行", n)
			}
			if n := t9OneRowCount(t, env.st, `SELECT COUNT(*) FROM messages WHERE conversation_id = 'default'`); n != 0 {
				t.Fatalf("不得回落到 default 会话，实际 %d 行", n)
			}
			if n := t9OneRowCount(t, env.st, `SELECT COUNT(*) FROM conversations WHERE id = 'default'`); n != 0 {
				t.Fatalf("不得创建 default 会话行，实际 %d 行", n)
			}
			if observe, exec, phase, resultRef := callState(t, env.st, fx.call); observe != store.CallObserveWaiting ||
				exec != store.CallExecCreated || phase != "" || resultRef != "" {
				t.Fatalf("拒绝不得推进 call 账本，实际 %s/%s/%s/%s", observe, exec, phase, resultRef)
			}
		})
	}
}

func TestRecordStoreV2ReportKeepsEmptyLedgerTaskWithoutFallback(t *testing.T) {
	env, fx := t9Fresh(t, t9ModeStrict, "adm-f1-task", "shell", "frontend")
	ctx := context.Background()
	row, err := env.st.GetCall(ctx, fx.call)
	if err != nil {
		t.Fatalf("读取 call 账本: %v", err)
	}
	if row.Task != fx.task || row.ConversationID != fx.conv {
		t.Fatalf("夹具前提不成立：call 账本应带任务与会话，实际 task=%q conversation=%q", row.Task, row.ConversationID)
	}
	row.Task = ""
	w, err := env.st.GetWork(ctx, fx.work)
	if err != nil {
		t.Fatalf("读取 work 账本: %v", err)
	}
	const rawText = "账本任务为空时补报不得回填 TaskIDOfWork"
	adm := &reportAdmission{
		Candidate: reportCandidate{
			Work: fx.work, CallID: fx.call, SourceService: "shell", SourceKind: reportsig.RoleOwnerTool,
			ReportID: "r-f1-task", ReportSeq: 1, RemoteItemID: "item-1", RawPhase: "done", Final: true,
			RawText: rawText, BodySHA256: reportsig.TextSHA256(rawText),
		},
		Work: w, Call: row, LedgerOK: true, Phase: "done",
		Provenance: store.ProvenanceUnsignedSelfReport,
	}
	if _, err := env.srv.recordStoreV2With(&protocol.StorePayload{Report: &protocol.StoreReport{}}, storeV2Options{report: adm}); err != nil {
		t.Fatalf("账本有会话、任务为空的补报应保留空 TaskID 入账: %v", err)
	}
	var msgConv, msgTask, msgRole, msgKind string
	if err := env.st.DB().QueryRow(`SELECT conversation_id, task_id, role, kind FROM messages WHERE work_id = ?`, fx.work).
		Scan(&msgConv, &msgTask, &msgRole, &msgKind); err != nil {
		t.Fatalf("读取补报消息: %v", err)
	}
	if msgConv != fx.conv {
		t.Fatalf("messages.conversation_id 应取账本会话 %q，实际 %q", fx.conv, msgConv)
	}
	if msgTask != "" {
		t.Fatalf("Report 路径应保留账本空 task_id，不得回落到 TaskIDOfWork=%q，实际 %q", fx.task, msgTask)
	}
	if msgRole != "tool" || msgKind != "tool_result" {
		t.Fatalf("Report 路径 role/kind 应锁死为 tool/tool_result，实际 %q/%q", msgRole, msgKind)
	}
}

func TestOrdinaryStoreKeepsDefaultAndWorkTaskFallback(t *testing.T) {
	s, st := newStoreV2TestServer(t)
	const work = "w-f1-ordinary"
	p := protocol.StorePayload{
		Work: work, Role: "user", Kind: "user", Content: "普通 store 缺省会话语任务",
		ClientItemID: "f1:ordinary",
	}
	if _, err := storeV2(t, s, storeV2Body(t, p)); err != nil {
		t.Fatalf("普通 store 应保持回落语义并成功入账: %v", err)
	}
	bound, err := st.TaskIDOfWork(context.Background(), work)
	if err != nil || bound == "" {
		t.Fatalf("夹具前提：普通 store 的 work 应挂在任务上，bound=%q err=%v", bound, err)
	}
	var conv, task, role, kind, content string
	if err := st.DB().QueryRow(`SELECT conversation_id, task_id, role, kind, content FROM messages WHERE work_id = ?`, work).
		Scan(&conv, &task, &role, &kind, &content); err != nil {
		t.Fatalf("读取普通 store 消息: %v", err)
	}
	if conv != "default" {
		t.Fatalf("普通 store 空 conversation_id 应回落到 default，实际 %q", conv)
	}
	if task != bound {
		t.Fatalf("普通 store 空 task_id 应回落到 TaskIDOfWork=%q，实际 %q", bound, task)
	}
	if role != "user" || kind != "user" || content != p.Content {
		t.Fatalf("普通 store 消息内容不符，实际 role=%q kind=%q content=%q", role, kind, content)
	}
}
