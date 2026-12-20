package server

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"log"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/protocol/reportsig"
	"github.com/NouSart/sump/service"
	"github.com/NouSart/sump/spv2"
	"github.com/vmihailenco/msgpack/v5"
)

type lockedLogBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedLogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedLogBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

type timerSigningCenter struct {
	http  *httptest.Server
	mu    sync.Mutex
	cards map[string]protocol.ServiceCard
}

func startTimerSigningCenter(t *testing.T, seeded ...protocol.ServiceCard) *timerSigningCenter {
	t.Helper()
	card := spv2.Card{
		Protocol: spv2.ProtocolVersion, Name: "settings-center", Actor: spv2.ServiceRef("settings-center"),
		Version: "stub/1", Methods: []spv2.Method{
			{Name: "register", Shape: spv2.ShapeCall},
			{Name: "list_settings", Shape: spv2.ShapeCall},
		},
		Limits: spv2.Limits{MaxBody: 1 << 20},
	}
	srv, err := spv2.NewServer(card)
	if err != nil {
		t.Fatal(err)
	}
	c := &timerSigningCenter{cards: map[string]protocol.ServiceCard{}}
	for _, item := range seeded {
		c.cards[item.Name] = item
	}
	srv.Handle("register", func(_ context.Context, call *spv2.Call) error {
		var reg protocol.RegisterPayload
		if err := call.Frame.DecodeBody(&reg); err != nil {
			return call.ReplyError(spv2.CodeInvalidArgument, err.Error(), false, nil)
		}
		c.mu.Lock()
		c.cards[reg.Name] = reg.Card()
		roster := c.rosterLocked()
		c.mu.Unlock()
		return call.Reply(roster)
	})
	srv.Handle("list_settings", func(_ context.Context, call *spv2.Call) error {
		return call.Reply(protocol.SettingsResult{})
	})
	c.http = httptest.NewServer(srv.Handler())
	t.Cleanup(c.http.Close)
	c.mu.Lock()
	c.cards["settings-center"] = protocol.ServiceCard{
		Name: "settings-center", Addr: c.httpURL(),
		Methods: []spv2.Method{
			{Name: "list_settings", Shape: spv2.ShapeCall},
			{Name: "roster", Shape: spv2.ShapeCall},
		},
	}
	c.mu.Unlock()
	return c
}

func (c *timerSigningCenter) httpURL() string {
	return "ws" + strings.TrimPrefix(c.http.URL, "http") + "/spv2"
}

func (c *timerSigningCenter) rosterLocked() protocol.RosterPayload {
	names := make([]string, 0, len(c.cards))
	for name := range c.cards {
		names = append(names, name)
	}
	sort.Strings(names)
	services := make([]protocol.ServiceCard, 0, len(names))
	for _, name := range names {
		services = append(services, c.cards[name])
	}
	return protocol.RosterPayload{Services: services, Revision: 1}
}

type timerWireArrival struct {
	frame   spv2.Frame
	body    []byte
	payload protocol.AsyncResultPayload
}

type timerWireSink struct {
	http *httptest.Server
	got  chan timerWireArrival
	seen []timerWireArrival
}

func startTimerWireSink(t *testing.T, name string) *timerWireSink {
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
	sink := &timerWireSink{got: make(chan timerWireArrival, 16)}
	srv.Handle("report_result", func(_ context.Context, call *spv2.Call) error {
		body := append([]byte(nil), call.Frame.Body...)
		var payload protocol.AsyncResultPayload
		if err := protocol.DecodeRaw(body, &payload); err != nil {
			return call.ReplyError(spv2.CodeInvalidArgument, err.Error(), false, nil)
		}
		sink.got <- timerWireArrival{frame: call.Frame, body: body, payload: payload}
		return call.Reply(map[string]any{"received": true})
	})
	sink.http = httptest.NewServer(srv.Handler())
	t.Cleanup(sink.http.Close)
	return sink
}

func (s *timerWireSink) URL() string {
	return "ws" + strings.TrimPrefix(s.http.URL, "http") + "/spv2"
}

func (s *timerWireSink) take(t *testing.T, phase, item string) timerWireArrival {
	t.Helper()
	deadline := time.After(15 * time.Second)
	for {
		for i, arrival := range s.seen {
			if arrival.payload.Phase == phase && arrival.payload.ItemID == item {
				s.seen = append(s.seen[:i], s.seen[i+1:]...)
				return arrival
			}
		}
		select {
		case arrival := <-s.got:
			s.seen = append(s.seen, arrival)
		case <-deadline:
			t.Fatalf("等待补报超时: phase=%s item=%q", phase, item)
		}
	}
}

func startInternalSigningTimer(t *testing.T, center *timerSigningCenter, logger *log.Logger) *Server {
	t.Helper()
	s := New(Config{
		Name: "timer", Listen: "127.0.0.1:0", Center: center.httpURL(),
		HeartbeatInterval: time.Second, KeyFile: "-", AuthMode: service.AuthModeStrict,
	}, logger)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	if err := s.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.StopAll)
	t.Cleanup(s.Shutdown)
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, _, err := s.Resolve("ledger-target"); err == nil {
			return s
		}
		if time.Now().After(deadline) {
			t.Fatal("timer 未获知 ledger-target 名册")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func timerSigningPublicKey(t *testing.T, s *Server) []byte {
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

func rawFieldsFromTimerWire(frame spv2.Frame, payload protocol.AsyncResultPayload) reportsig.RawFields {
	return reportsig.RawFields{
		Work: frame.Work, CallID: frame.CallID, SourceService: frame.From.ID,
		ReportID: payload.ReportID, ReportSeq: int64(payload.ReportSeq),
		RemoteItemID: payload.ItemID, RawPhase: payload.Phase, Final: payload.Final,
		Text: payload.Text, Data: payload.Data,
	}
}

func TestTimerNonLedgerReportNeverSigns(t *testing.T) {
	logger := log.New(&lockedLogBuffer{}, "", 0)
	s := New(Config{Name: "timer", KeyFile: "-"}, logger)
	var signCalls atomic.Int32
	s.signReport = func(reportsig.RawFields, string, []byte) (reportsig.Envelope, error) {
		signCalls.Add(1)
		return reportsig.Envelope{}, errors.New("非账本补报不得调用签名助手")
	}
	tm := &timing{
		item: "item-legacy", caller: "session", reportTo: spv2.ServiceRef("session"),
		callID: "call-without-report-to", ledger: false, trace: "work-legacy", ms: 250,
	}
	s.report(tm, "done", "旧回调正文", true)
	if signCalls.Load() != 0 {
		t.Fatalf("非账本补报调用了签名助手 %d 次", signCalls.Load())
	}
	if tm.reportSeq != 0 {
		t.Fatalf("非账本补报生成了 report_seq=%d", tm.reportSeq)
	}
	if _, err := s.prepareLedgerReport(tm, protocol.AsyncResultPayload{ItemID: tm.item, Phase: "done", Final: true}); err == nil {
		t.Fatal("非账本路由不得进入账本签发")
	}
	if signCalls.Load() != 0 || tm.reportSeq != 0 {
		t.Fatalf("非账本拒签后仍产生副作用: sign=%d seq=%d", signCalls.Load(), tm.reportSeq)
	}
}

func TestTimerLedgerSigningFailureRecordsGapWithoutSending(t *testing.T) {
	sink := startTimerWireSink(t, "ledger-target")
	center := startTimerSigningCenter(t, protocol.ServiceCard{
		Name: "ledger-target", Addr: sink.URL(),
		Methods: []spv2.Method{{Name: "report_result", Shape: spv2.ShapeCall}},
	})
	logs := &lockedLogBuffer{}
	s := startInternalSigningTimer(t, center, log.New(logs, "", 0))
	s.signReport = func(reportsig.RawFields, string, []byte) (reportsig.Envelope, error) {
		return reportsig.Envelope{}, errors.New("测试：签名密钥不可用")
	}
	tm := &timing{
		item: "item-gap", caller: "origin", reportTo: spv2.ServiceRef("ledger-target"),
		callID: "call-gap", ledger: true, trace: "work-gap", ms: 250,
	}
	s.report(tm, "accepted", "受理正文", false)
	select {
	case arrival := <-sink.got:
		t.Fatalf("签发失败后仍发出补报: %+v", arrival.payload)
	case <-time.After(150 * time.Millisecond):
	}
	got := logs.String()
	if !strings.Contains(got, "L2 缺口") || !strings.Contains(got, "未发送") {
		t.Fatalf("签发失败未记录 L2 缺口: %s", got)
	}
	if strings.Contains(got, "未确认送达") {
		t.Fatalf("签发失败不应进入发送路径: %s", got)
	}
	if tm.reportSeq != 1 {
		t.Fatalf("失败的账本补报应占用且只占用一个序号，得到 %d", tm.reportSeq)
	}
}

func TestTimerLedgerFixedBytesRedeliverWithoutResigning(t *testing.T) {
	sink := startTimerWireSink(t, "ledger-target")
	center := startTimerSigningCenter(t, protocol.ServiceCard{
		Name: "ledger-target", Addr: sink.URL(),
		Methods: []spv2.Method{{Name: "report_result", Shape: spv2.ShapeCall}},
	})
	s := startInternalSigningTimer(t, center, log.New(&lockedLogBuffer{}, "", 0))
	pub := timerSigningPublicKey(t, s)
	fingerprint, err := reportsig.KeyFingerprint(pub)
	if err != nil {
		t.Fatal(err)
	}
	realSign := s.signReport
	var signCalls atomic.Int32
	s.signReport = func(raw reportsig.RawFields, role string, seed []byte) (reportsig.Envelope, error) {
		signCalls.Add(1)
		return realSign(raw, role, seed)
	}
	tm := &timing{
		item: "item-fixed", caller: "origin", reportTo: spv2.ServiceRef("ledger-target"),
		callID: "call-fixed", ledger: true, trace: "work-fixed", ms: 250, note: "固定字节",
	}
	fixed, err := s.prepareLedgerReport(tm, protocol.AsyncResultPayload{
		ItemID: tm.item, Phase: "done", Text: wakeText(tm), Final: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	want := append([]byte(nil), fixed.wire...)
	for attempt := 1; attempt <= 2; attempt++ {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		err := s.deliverLedgerReport(ctx, fixed)
		cancel()
		if err != nil {
			t.Fatalf("第 %d 次投递失败: %v", attempt, err)
		}
	}
	first := sink.take(t, "done", "item-fixed")
	second := sink.take(t, "done", "item-fixed")
	for n, arrival := range []timerWireArrival{first, second} {
		if !bytes.Equal(arrival.body, want) {
			t.Fatalf("第 %d 次投递的 Body 与固定字节不同", n+1)
		}
		if arrival.frame.CallID != "call-fixed" || arrival.frame.Work != "work-fixed" || arrival.frame.To.ID != "ledger-target" {
			t.Fatalf("第 %d 次投递帧头不一致: %+v", n+1, arrival.frame)
		}
		env := reportsig.Envelope{
			SigAlg: arrival.payload.SigAlg, SignerKeyFP: arrival.payload.SignerKeyFP, Sig: arrival.payload.Sig,
		}
		if arrival.payload.SignerKeyFP != fingerprint {
			t.Fatalf("线上指纹不符: %q != %q", arrival.payload.SignerKeyFP, fingerprint)
		}
		if err := reportsig.Verify(pub, rawFieldsFromTimerWire(arrival.frame, arrival.payload), reportsig.RoleOwnerTool, env); err != nil {
			t.Fatalf("第 %d 次投递验签失败: %v", n+1, err)
		}
	}
	if !bytes.Equal(first.body, second.body) {
		t.Fatal("同一固定报告两次投递的 Body 不一致")
	}
	if signCalls.Load() != 1 {
		t.Fatalf("同一固定报告应只签一次，实际 %d 次", signCalls.Load())
	}
	var bodyMap map[string]any
	if err := msgpack.Unmarshal(first.body, &bodyMap); err != nil {
		t.Fatal(err)
	}
	if bodyMap["report_id"] != first.payload.ReportID || bodyMap["report_seq"] == nil {
		t.Fatalf("固定字节未带上账本标识: %#v", bodyMap)
	}
}
