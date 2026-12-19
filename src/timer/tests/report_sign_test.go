package tests

import (
	"context"
	"encoding/base64"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/protocol/reportsig"
	"github.com/NouSart/sump/spv2"
	"github.com/NouSart/sump/timer/server"
	"github.com/vmihailenco/msgpack/v5"
)

type signedWireArrival struct {
	frame   spv2.Frame
	body    []byte
	payload protocol.AsyncResultPayload
}

type timerSignedReportSink struct {
	http *httptest.Server
	got  chan signedWireArrival
	seen []signedWireArrival
}

func startTimerSignedReportSink(t *testing.T, sc *stubCenter, name string) *timerSignedReportSink {
	t.Helper()
	card := spv2.Card{
		Protocol: spv2.ProtocolVersion, Name: name, Actor: spv2.ServiceRef(name),
		Version: "stub/1", Methods: []spv2.Method{{Name: "report_result", Shape: spv2.ShapeCall}},
		Limits: spv2.Limits{MaxBody: 1 << 20},
	}
	srv, err := spv2.NewServer(card)
	if err != nil {
		t.Fatal(err)
	}
	sink := &timerSignedReportSink{got: make(chan signedWireArrival, 16)}
	srv.Handle("report_result", func(_ context.Context, call *spv2.Call) error {
		body := append([]byte(nil), call.Frame.Body...)
		var payload protocol.AsyncResultPayload
		if err := protocol.DecodeRaw(body, &payload); err != nil {
			return call.ReplyError(spv2.CodeInvalidArgument, err.Error(), false, nil)
		}
		sink.got <- signedWireArrival{frame: call.Frame, body: body, payload: payload}
		return call.Reply(map[string]any{"received": true})
	})
	sink.http = httptest.NewServer(srv.Handler())
	t.Cleanup(sink.http.Close)
	registerService(t, sc, name, "ws"+strings.TrimPrefix(sink.http.URL, "http")+"/spv2")
	return sink
}

func (s *timerSignedReportSink) take(t *testing.T, phase, itemID string) signedWireArrival {
	t.Helper()
	deadline := time.After(15 * time.Second)
	for {
		for i, arrival := range s.seen {
			if arrival.payload.Phase == phase && arrival.payload.ItemID == itemID {
				s.seen = append(s.seen[:i], s.seen[i+1:]...)
				return arrival
			}
		}
		select {
		case arrival := <-s.got:
			s.seen = append(s.seen, arrival)
		case <-deadline:
			t.Fatalf("等待签名补报超时: phase=%s item=%q；已收 %v", phase, itemID, s.phases())
		}
	}
}

func (s *timerSignedReportSink) assertEmpty(t *testing.T, window time.Duration) {
	t.Helper()
	if len(s.seen) > 0 {
		t.Fatalf("不该收到补报，却已有 %v", s.phases())
	}
	deadline := time.After(window)
	for {
		select {
		case arrival := <-s.got:
			t.Fatalf("不该收到补报，却收到 phase=%s item=%s", arrival.payload.Phase, arrival.payload.ItemID)
		case <-deadline:
			return
		}
	}
}

func (s *timerSignedReportSink) phases() []string {
	out := make([]string, 0, len(s.seen))
	for _, arrival := range s.seen {
		out = append(out, arrival.payload.Phase+"/"+arrival.payload.ItemID)
	}
	return out
}

func timerServicePublicKey(t *testing.T, s *server.Server) []byte {
	t.Helper()
	encoded := s.PublicKey()
	if encoded == "" {
		t.Fatal("timer 公钥为空")
	}
	pub, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil || len(pub) != 32 {
		t.Fatalf("timer 公钥格式错误: len=%d err=%v", len(pub), err)
	}
	return pub
}

func timerWireRawFields(arrival signedWireArrival) reportsig.RawFields {
	return reportsig.RawFields{
		Work: arrival.frame.Work, CallID: arrival.frame.CallID, SourceService: arrival.frame.From.ID,
		ReportID: arrival.payload.ReportID, ReportSeq: int64(arrival.payload.ReportSeq),
		RemoteItemID: arrival.payload.ItemID, RawPhase: arrival.payload.Phase, Final: arrival.payload.Final,
		Text: arrival.payload.Text, Data: arrival.payload.Data,
	}
}

func TestTimerLedgerReportsSignedAndMatchWire(t *testing.T) {
	sc := startStubCenter(t)
	origin := startCaller(t, sc, "origin")
	sink := startTimerSignedReportSink(t, sc, "ledger-sink")
	timerSrv := startTimer(t, sc, server.Config{})
	cl := sc.dialAs(t, "origin", "ws://"+listenAddr(t, sc))

	reportTo := spv2.ServiceRef("ledger-sink")
	res := dispatchSleep(t, cl, sleepFrame(t, "work-B08", "origin", "call-B08", "", &reportTo,
		protocol.TimerSleepPayload{MS: 200, Note: "账本签名"}))
	accepted := sink.take(t, "accepted", res.ItemID)
	done := sink.take(t, "done", res.ItemID)

	pub := timerServicePublicKey(t, timerSrv)
	fingerprint, err := reportsig.KeyFingerprint(pub)
	if err != nil {
		t.Fatal(err)
	}
	for i, arrival := range []signedWireArrival{accepted, done} {
		wantPhase := []string{"accepted", "done"}[i]
		wantSeq := []int{1, 2}[i]
		wantFinal := []bool{false, true}[i]
		payload := arrival.payload
		if arrival.frame.From.ID != "timer" || arrival.frame.To.ID != "ledger-sink" ||
			arrival.frame.Work != "work-B08" || arrival.frame.CallID != "call-B08" {
			t.Fatalf("%s 补报帧头不符: %+v", wantPhase, arrival.frame)
		}
		if payload.ItemID != res.ItemID || payload.Phase != wantPhase || payload.Final != wantFinal {
			t.Fatalf("%s 补报字段不符: %+v", wantPhase, payload)
		}
		if payload.ReportID == "" || payload.ReportSeq != wantSeq {
			t.Fatalf("%s 账本标识不符: report_id=%q seq=%d", wantPhase, payload.ReportID, payload.ReportSeq)
		}
		if payload.SigAlg != reportsig.AlgEd25519 || payload.SignerKeyFP != fingerprint || len(payload.Sig) != 64 {
			t.Fatalf("%s 签名字段形状不符: alg=%q fp=%q siglen=%d", wantPhase, payload.SigAlg, payload.SignerKeyFP, len(payload.Sig))
		}
		env := reportsig.Envelope{SigAlg: payload.SigAlg, SignerKeyFP: payload.SignerKeyFP, Sig: payload.Sig}
		if err := reportsig.Verify(pub, timerWireRawFields(arrival), reportsig.RoleOwnerTool, env); err != nil {
			t.Fatalf("%s 线上补报验签失败: %v", wantPhase, err)
		}
		var wireMap map[string]any
		if err := msgpack.Unmarshal(arrival.body, &wireMap); err != nil {
			t.Fatal(err)
		}
		for _, key := range []string{"sig_alg", "signer_key_fp", "sig", "report_id", "report_seq"} {
			if _, ok := wireMap[key]; !ok {
				t.Fatalf("%s 线上载荷缺少 %q: %#v", wantPhase, key, wireMap)
			}
		}
		if wireMap["sig_alg"] != payload.SigAlg || wireMap["signer_key_fp"] != payload.SignerKeyFP ||
			wireMap["report_id"] != payload.ReportID {
			t.Fatalf("%s 线上载荷与签发字段不一致: %#v", wantPhase, wireMap)
		}
	}
	if accepted.payload.ReportID == done.payload.ReportID {
		t.Fatalf("accepted 与 done 不应共用 report_id: %q", accepted.payload.ReportID)
	}
	if !strings.Contains(accepted.payload.Text, "已受理") || !strings.Contains(accepted.payload.Text, "账本签名") {
		t.Fatalf("accepted 正文不符: %q", accepted.payload.Text)
	}
	if !strings.Contains(done.payload.Text, "到点了") || !strings.Contains(done.payload.Text, "账本签名") {
		t.Fatalf("done 正文不符: %q", done.payload.Text)
	}
	if len(accepted.payload.Data) != 0 || len(done.payload.Data) != 0 {
		t.Fatal("timer 不携带 Data，线上 Data 应保持缺失")
	}
	assertNoReports(t, origin, 400*time.Millisecond)
}

func TestTimerNonLedgerReportsStayUnsigned(t *testing.T) {
	sc := startStubCenter(t)
	origin := startCaller(t, sc, "session")
	startTimer(t, sc, server.Config{})
	cl := sc.dialAs(t, "session", "ws://"+listenAddr(t, sc))

	res := dispatchSleep(t, cl, sleepFrame(t, "work-B15", "session", "call-B15", "", nil,
		protocol.TimerSleepPayload{MS: 200, Note: "非账本"}))
	done := takeReport(t, origin, "done", res.ItemID)
	if done.callID != "" {
		t.Fatalf("非账本补报不应携带 call_id 帧头: %q", done.callID)
	}
	p := done.p
	if p.ReportID != "" || p.ReportSeq != 0 || p.SigAlg != "" || p.SignerKeyFP != "" || len(p.Sig) != 0 {
		t.Fatalf("非账本补报不得带账本标识或签名字段: %+v", p)
	}
	if !p.Final || p.Phase != "done" || p.ItemID != res.ItemID || !strings.Contains(p.Text, "非账本") {
		t.Fatalf("非账本终态补报内容不符: %+v", p)
	}
	assertNoReports(t, origin, 350*time.Millisecond)
}
