package tests

import (
	"context"
	"testing"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/spv2"
)

const traceTool = "traceclock"

type traceRequest struct {
	work, callID, itemID, requestID string
	ms                              int64
}

// 只控制工具补报的次序。开账、入账、唤醒、交付均走真实进程。
func (r *traceRun) controlledCalls(t *testing.T) (long, short traceRequest) {
	t.Helper()
	requests := r.startTraceClock(t)
	r.dispatch(t, traceTool)
	return r.takeTraceRequests(t, requests)
}

func (r *traceRun) startTraceClock(t *testing.T) <-chan traceRequest {
	t.Helper()
	return r.traceClock(t, 2)
}

func (r *traceRun) traceClock(t *testing.T, capacity int) <-chan traceRequest {
	t.Helper()
	requests := make(chan traceRequest, capacity)
	method := spv2.Method{
		Name: "sleep", Shape: spv2.ShapeCall, Tool: true, LongRunning: true,
		Idempotent: true, IdempotencyTTLMS: 3600000,
		Input: map[string]any{"type": "object", "properties": map[string]any{
			"ms": map[string]any{"type": "integer"},
		}},
	}
	srv := newStubServer(t, traceTool, "受控计时器", method)
	srv.Handle("sleep", func(_ context.Context, c *spv2.Call) error {
		f := c.Frame
		var in protocol.TimerSleepPayload
		if err := f.DecodeBody(&in); err != nil {
			return c.ReplyError(spv2.CodeInvalidArgument, err.Error(), false, nil)
		}
		if f.Work == "" || f.From.ID != "reasoner" || f.CallID == "" ||
			f.IdempotencyKey != f.CallID || f.ReportTo == nil || f.ReportTo.ID != "session" {
			return c.ReplyError(spv2.CodeInvalidArgument, "计时调用归属不明", false, nil)
		}
		req := traceRequest{work: f.Work, callID: f.CallID, itemID: spv2.NewID(), requestID: f.ID, ms: in.MS}
		select {
		case requests <- req:
		default:
			return c.ReplyError(spv2.CodeInvalidArgument, "多余的计时请求", false, nil)
		}
		return c.Reply(protocol.TimerSleepResult{ItemID: req.itemID, Phase: "queued"})
	})
	r.h.RegisterStub(t, srv, wsURL(serveStub(t, srv)))
	r.h.WaitRosterHas(t, traceTool, 30*time.Second)
	return requests
}

func (r *traceRun) takeTraceRequests(t *testing.T, requests <-chan traceRequest) (long, short traceRequest) {
	t.Helper()
	for i, slot := range []*traceRequest{&long, &short} {
		select {
		case *slot = <-requests:
		case <-time.After(5 * time.Second):
			t.Fatalf("未收到第 %d 次计时派发", i+1)
		}
	}
	// 并发派发允许任意先后。按计时器实际收到的时长识别长短，再逐条和
	// 模型开账顺序核对，避免把参数串线误判为正常乱序。
	if long.ms == traceShortMS {
		long, short = short, long
	}
	if long.work != r.work || short.work != r.work || long.ms != traceLongMS || short.ms != traceShortMS || long.callID == short.callID || long.itemID == short.itemID || long.requestID == short.requestID {
		t.Fatalf("计时器收到的请求不符: %+v / %+v", long, short)
	}
	for i, req := range []traceRequest{long, short} {
		var index int
		if err := r.db.QueryRow("SELECT call_index FROM step_calls WHERE work=? AND call_id=?", r.work, req.callID).Scan(&index); err != nil || index != i {
			t.Fatalf("计时器 %dms 对应 call_id=%s 的账本序号=%d，期望 %d: %v", req.ms, req.callID, index, i, err)
		}
		t.Logf("TRACE work=%s event=dispatch index=%d from=reasoner to=%s method=sleep "+
			"id=%s call_id=%s remote_item_id=%s phase=queued", r.work, i, traceTool, req.requestID, req.callID, req.itemID)
	}
	return long, short
}

type traceReceipt struct {
	Status   string `msgpack:"status"`
	ItemID   string `msgpack:"item_id"`
	Seq      int64  `msgpack:"seq"`
	Ledgered bool   `msgpack:"ledgered"`
}

func (r *traceRun) report(t *testing.T, c *spv2.Client, req traceRequest, phase string, replay bool) {
	t.Helper()
	r.reportText(t, c, req, phase, phase, replay)
}

func (r *traceRun) reportText(t *testing.T, c *spv2.Client, req traceRequest, phase, text string, replay bool) {
	t.Helper()
	p := protocol.AsyncResultPayload{ItemID: req.itemID, ReportID: spv2.NewID(), Phase: phase, Text: text, ReportSeq: 1}
	if phase == "done" {
		p.ReportSeq, p.Final = 2, true
	}
	// 严格模式下同一份补报只签一次。重连重试只换请求编号。
	p = b5SignResult(t, r.h.keySeed(t, traceTool), r.work, req.callID, traceTool, p)
	var first traceReceipt
	var firstID string
	for _, want := range []string{"recorded", "duplicate"} {
		f, err := spv2.NewCall(r.work, spv2.ServiceRef(traceTool), spv2.ServiceRef("session"), "report_result", p)
		if err != nil {
			t.Fatal(err)
		}
		f.CallID = req.callID
		ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
		reply, err := c.Call(ctx, f)
		cancel()
		if err != nil {
			t.Fatalf("补报 %s/%s 失败: %v", req.callID, phase, err)
		}
		var ack traceReceipt
		if err := reply.DecodeBody(&ack); err != nil {
			t.Fatal(err)
		}
		if reply.Work != r.work || reply.ReplyTo != f.ID || !ack.Ledgered || ack.Status != want || ack.ItemID == "" || ack.Seq <= 0 {
			t.Fatalf("补报回执错配: id=%s reply_to=%s want=%s ack=%+v", f.ID, reply.ReplyTo, want, ack)
		}
		t.Logf("TRACE work=%s event=report_result id=%s reply_to=%s call_id=%s remote_item_id=%s "+
			"report_id=%s report_seq=%d phase=%s status=%s message_id=%s seq=%d",
			r.work, f.ID, reply.ReplyTo, req.callID, req.itemID, p.ReportID, p.ReportSeq, phase, ack.Status, ack.ItemID, ack.Seq)
		var matches int
		err = r.db.QueryRow(`SELECT COUNT(*) FROM report_receipts rr
			JOIN messages m ON m.work_id=rr.work AND m.id=CAST(rr.item_id AS INTEGER)
			WHERE rr.work=? AND rr.call_id=? AND rr.report_id=? AND rr.report_seq=?
			  AND rr.phase=? AND rr.item_id=? AND m.seq=? AND rr.provenance='signed_verified'`,
			r.work, req.callID, p.ReportID, p.ReportSeq, phase, ack.ItemID, ack.Seq).Scan(&matches)
		if err != nil || matches != 1 {
			t.Fatalf("补报 %s 与入账消息 %s 不一致，匹配 %d 条: %v", p.ReportID, ack.ItemID, matches, err)
		}
		if !replay {
			return
		}
		if want == "duplicate" && (f.ID == firstID || ack.ItemID != first.ItemID || ack.Seq != first.Seq) {
			t.Fatalf("重发应更换帧编号并指向原消息: %+v / %+v", first, ack)
		}
		first, firstID = ack, f.ID
	}
}

func (r *traceRun) checkQuiet(t *testing.T, want string) {
	t.Helper()
	var status string
	if err := r.db.QueryRow(`SELECT status FROM works WHERE id=? AND entry_id='e2e-boss' AND agent_id='reasoner'`, r.work).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if status != want {
		t.Fatalf("work=%s 状态=%s，期望 %s", r.work, status, want)
	}
	r.count(t, `SELECT COUNT(*) FROM trigger_states WHERE work=? AND trigger_kind='report'`, 0)
	r.count(t, `SELECT COUNT(*) FROM deliveries WHERE work=?`, 0)
	if r.portal.calls() != 0 || r.llm.calls.Load() != 1 {
		t.Fatalf("不应唤醒或交付: 模型调用=%d 交付=%d", r.llm.calls.Load(), r.portal.calls())
	}
	t.Logf("TRACE work=%s event=checkpoint work_status=%s report_triggers=0 deliveries=0 model_calls=1", r.work, status)
}

// 短计时已完成，长计时的受理补报仍在途中。批次必须等到两项都完成才唤醒。
func TestInterleavedCallReports(t *testing.T) {
	r := newTraceRun(t, "trace-interleaved", traceTool)
	long, short := r.controlledCalls(t)
	tool := r.h.DialAs(t, traceTool, r.session)
	r.report(t, tool, short, "accepted", false)
	r.report(t, tool, short, "done", false)
	s4WaitWorkStatus(t, r.db, r.work, spv2.WorkWaiting, 5*time.Second)
	r.checkQuiet(t, spv2.WorkWaiting)

	r.report(t, tool, long, "accepted", false)
	r.checkLedger(t, traceTool, long.itemID, short.itemID, false)
	r.checkQuiet(t, spv2.WorkWaiting)
	r.report(t, tool, long, "done", false)
	r.waitDelivered(t)
	r.checkLedger(t, traceTool, long.itemID, short.itemID, true)
	r.checkDelivery(t)
	r.checkTraceExport(t, 2, 4, 2, 1)
}

func TestControlledCallTrace(t *testing.T) {
	for _, scenario := range []string{"duplicate", "missing", "late"} {
		t.Run(scenario, func(t *testing.T) {
			r := newTraceRun(t, "trace-"+scenario, traceTool)
			long, short := r.controlledCalls(t)
			tool := r.h.DialAs(t, traceTool, r.session)
			r.report(t, tool, long, "accepted", false)
			r.report(t, tool, short, "accepted", false)
			r.count(t, `SELECT COUNT(*) FROM calls WHERE work=? AND exec_state='running' AND observe_state='waiting' AND result_ref=''`, 2)
			// 受理补报直达 Session，Reasoner 的 work_update 可能稍后才到。
			s4WaitWorkStatus(t, r.db, r.work, spv2.WorkWaiting, 5*time.Second)
			r.checkQuiet(t, spv2.WorkWaiting)
			r.report(t, tool, short, "done", scenario == "duplicate")
			r.checkLedger(t, traceTool, long.itemID, short.itemID, false)
			r.checkQuiet(t, spv2.WorkWaiting)

			switch scenario {
			case "duplicate":
				r.report(t, tool, long, "done", true)
				r.waitDelivered(t)
				r.checkLedger(t, traceTool, long.itemID, short.itemID, true)
				r.checkDelivery(t)
				r.checkTraceExport(t, 2, 4, 2, 1)
			case "missing":
				r.checkTraceExport(t, 2, 3, 1, 0)
			case "late":
				if err := peerCall(t, r.h, r.session, "e2e-boss", "session", r.work, "work_cancel", map[string]any{"work": r.work}, nil); err != nil {
					t.Fatal(err)
				}
				r.checkQuiet(t, spv2.WorkCancelled)
				r.report(t, tool, long, "done", false)
				r.checkLedger(t, traceTool, long.itemID, short.itemID, true)
				r.checkQuiet(t, spv2.WorkCancelled)
				r.checkTraceExport(t, 2, 4, 2, 0)
			}
		})
	}
}
