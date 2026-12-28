package tests

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/spv2"
)

// 真实客户端只写出终态，不等待回执。测试端独立观察事务提交后，
// 用新连接、同一份报告重发，核实身份、原消息及唯一交付。
func (r *traceRun) lostReceipt(t *testing.T, req traceRequest) {
	t.Helper()
	p := protocol.AsyncResultPayload{ItemID: req.itemID, ReportID: spv2.NewID(), ReportSeq: 2, Phase: "done", Final: true, Text: "done"}
	p = b5SignResult(t, r.h.keySeed(t, traceTool), r.work, req.callID, traceTool, p)
	makeFrame := func() spv2.Frame {
		f, err := spv2.NewCall(r.work, spv2.ServiceRef(traceTool), spv2.ServiceRef("session"), "report_result", p)
		if err != nil {
			t.Fatal(err)
		}
		f.CallID = req.callID
		return f
	}
	first := makeFrame()
	c := r.h.DialAs(t, traceTool, r.session)
	if err := c.Send(first); err != nil {
		t.Fatal(err)
	}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}

	// 不把已发送当成已提交。只有观察到提交的请求，重放才应返回 duplicate。
	until := time.Now().Add(8 * time.Second)
	const lookup = `SELECT COUNT(*), COALESCE(MAX(rr.item_id),''), COALESCE(MAX(m.seq),0)
        FROM report_receipts rr
        JOIN messages m ON m.work_id=rr.work AND m.id=CAST(rr.item_id AS INTEGER)
        WHERE rr.work=? AND rr.call_id=? AND rr.source_service=? AND rr.report_id=?
        AND rr.report_seq=2 AND rr.phase='done' AND rr.final=1`
	var n int
	var item string
	var seq int64
	for {
		if err := r.db.QueryRow(lookup, r.work, req.callID, traceTool, p.ReportID).Scan(&n, &item, &seq); err != nil {
			t.Fatal(err)
		}
		if n == 1 && item != "" && seq > 0 {
			break
		}
		if time.Now().After(until) {
			t.Fatalf("断开后未观察到唯一的已提交记录，匹配 %d 条", n)
		}
		time.Sleep(15 * time.Millisecond)
	}
	retry := makeFrame()
	next := r.h.DialAs(t, traceTool, r.session)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	reply, err := next.Call(ctx, retry)
	if err != nil {
		t.Fatal(err)
	}
	var ack traceReceipt
	if err := reply.DecodeBody(&ack); err != nil {
		t.Fatal(err)
	}
	if retry.ID == first.ID || reply.Work != r.work || reply.ReplyTo != retry.ID || !ack.Ledgered || ack.Status != "duplicate" || ack.ItemID != item || ack.Seq != seq {
		t.Fatalf("断线补报未指向原消息 %s/%d: %+v", item, seq, ack)
	}
	_ = next.Close()
}

func (r *traceRun) reconnectRound(t *testing.T, agent string, requests <-chan traceRequest, round int, gap time.Duration) {
	t.Helper()
	// 同一模型替身按轮次接收新工作，每轮只允许初次派发和汇总各一次。
	if n := r.llm.calls.Swap(0); n != 2 && round > 1 {
		t.Fatalf("上轮结束后模型总调用数异常 %d", n)
	}
	r.work = fmt.Sprintf("trace-reconnect-%04d", round)
	s4SendMessage(t, r.h, agent, r.work, r.work+"-conv", "执行工具并汇报结果")
	long, short := r.takeTraceRequests(t, requests)
	c := r.h.DialAs(t, traceTool, r.session)
	r.report(t, c, long, "accepted", false)
	r.report(t, c, short, "accepted", false)
	_ = c.Close()
	r.lostReceipt(t, short)
	r.checkLedger(t, traceTool, long.itemID, short.itemID, false)
	if gap > 0 {
		time.Sleep(gap)
	}
	r.count(t, `SELECT COUNT(*) FROM trigger_states WHERE work=? AND trigger_kind='report'`, 0)
	r.count(t, `SELECT COUNT(*) FROM deliveries WHERE work=?`, 0)
	if r.portal.calls() != round-1 || r.llm.calls.Load() != 1 {
		t.Fatal("所有终态入账前已唤醒或交付")
	}
	r.lostReceipt(t, long)
	r.waitDelivered(t)
	r.checkLedger(t, traceTool, long.itemID, short.itemID, true)
	r.checkDeliveryCount(t, round)
	r.count(t, `SELECT COUNT(*) FROM report_receipts WHERE work=? AND final=1`, 2)
}

func startReconnectTrace(t *testing.T) (*traceRun, string, <-chan traceRequest) {
	t.Helper()
	r := newTraceRun(t, "trace-reconnect", traceTool)
	requests := r.startTraceClock(t)
	r.llm = startLedgerLLM(t, traceTool+"__sleep",
		fmt.Sprintf(`{"ms":%d}`, traceLongMS), fmt.Sprintf(`{"ms":%d}`, traceShortMS))
	agent, _ := s4StartReasoner(t, r.h, r.center, r.llm.URL(), "")
	r.h.WaitRosterHas(t, "reasoner", 30*time.Second)
	return r, agent, requests
}

func TestReportReconnect(t *testing.T) {
	r, agent, requests := startReconnectTrace(t)
	for i := 1; i <= 2; i++ {
		if !t.Run(fmt.Sprint(i), func(t *testing.T) { r.reconnectRound(t, agent, requests, i, 0) }) {
			return
		}
	}
	s4AssertNoMoreDeliver(t, r.portal, 150*time.Millisecond)
}
