package tests

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/spv2"
)

// 两个独立调用同时发回终态。核对唤醒、模型决策、答复处理三个层次。
func TestConcurrentBatchDelivery(t *testing.T) {
	r := newTraceRun(t, "trace-simultaneous", traceTool)
	long, short := r.controlledCalls(t)
	clients := []*spv2.Client{r.h.DialAs(t, traceTool, r.session), r.h.DialAs(t, traceTool, r.session)}
	r.report(t, clients[0], long, "accepted", false)
	r.report(t, clients[1], short, "accepted", false)
	s4WaitWorkStatus(t, r.db, r.work, spv2.WorkWaiting, 5*time.Second)
	r.checkQuiet(t, spv2.WorkWaiting)
	gate := make(chan struct{})
	done := make(chan error, 2)
	for i, req := range []traceRequest{long, short} {
		p := protocol.AsyncResultPayload{ItemID: req.itemID, ReportID: spv2.NewID(), ReportSeq: 2, Phase: "done", Final: true, Text: "done"}
		p = b5SignResult(t, r.h.keySeed(t, traceTool), r.work, req.callID, traceTool, p)
		f, err := spv2.NewCall(r.work, spv2.ServiceRef(traceTool), spv2.ServiceRef("session"), "report_result", p)
		if err != nil {
			t.Fatal(err)
		}
		f.CallID = req.callID
		go func() {
			<-gate
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			var ack traceReceipt
			err := clients[i].CallDecode(ctx, f, &ack)
			if err == nil && (!ack.Ledgered || ack.Status != "recorded") {
				err = fmt.Errorf("补报回执不符: %+v", ack)
			}
			done <- err
		}()
	}
	close(gate)
	for range clients {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	s4WaitDeliveryState(t, r.db, r.work, "sent", 10*time.Second)
	s4WaitWorkDone(t, r.db, r.work, 10*time.Second)
	r.count(t, `SELECT COUNT(*) FROM calls WHERE work=? AND exec_state='done' AND observe_state='closed' AND result_ref<>''`, 2)
	triggers := m1Count(t, r.db, `SELECT COUNT(*) FROM trigger_states WHERE work=? AND trigger_kind='report'`, r.work)
	intents := m1Count(t, r.db, `SELECT COUNT(*) FROM deliveries WHERE work=?`, r.work)
	t.Logf("TRACE work=%s event=concurrent_result closed_calls=2 report_triggers=%d model_calls=%d deliveries=%d portal_handlers=%d", r.work, triggers, r.llm.calls.Load(), intents, r.portal.calls())
	if triggers != 1 || intents != 1 || r.portal.calls() != 1 || r.llm.calls.Load() != 2 {
		t.Fatal("同一组并行调用应只触发一次汇总与交付")
	}
}
