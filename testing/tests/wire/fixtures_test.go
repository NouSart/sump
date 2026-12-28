package wire_test

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"os"
	"reflect"
	"testing"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/spv2"
)

func readFixtures(t *testing.T) map[string][]byte {
	t.Helper()
	raw, err := os.ReadFile("testdata/spv2.json")
	if err != nil {
		t.Fatal(err)
	}
	var frozen map[string][]byte
	if err := json.Unmarshal(raw, &frozen); err != nil {
		t.Fatal(err)
	}
	return frozen
}

// 用有序结构体固定样本字节，避免同一份编解码代码同时漂移而互相掩盖。
func TestGoEncodesFrozenFixtures(t *testing.T) {
	frozen := readFixtures(t)
	check := func(name string, got []byte, err error) {
		t.Helper()
		if err != nil {
			t.Fatalf("%s 编码失败: %v", name, err)
		}
		want, ok := frozen[name]
		if !ok || len(want) == 0 || !bytes.Equal(got, want) {
			t.Errorf("%s 与协议样本不符（编码 %d 字节，样本 %d 字节），请核对字段、类型和顺序", name, len(got), len(want))
		}
		delete(frozen, name)
	}
	for name, v := range sampleBodies() {
		body, err := spv2.EncodeBody(v)
		check(name, body, err)
	}
	for name, f := range sampleFrames(t) {
		if err := f.Validate(); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		b, err := spv2.Marshal(f)
		check(name, b, err)
	}
	for k := range frozen {
		t.Errorf("没有核对样本 %s", k)
	}
}

// 直接读冻结字节，分别核对信封和业务载荷，避免仅凭发送端的编码断言互通。
func TestGoDecodesFrozenFixtures(t *testing.T) {
	frozen := readFixtures(t)
	check := func(name string, frame spv2.Frame, want any) {
		t.Helper()
		got := reflect.New(reflect.TypeOf(want))
		if err := frame.DecodeBody(got.Interface()); err != nil {
			t.Fatalf("%s 载荷解码失败: %v", name, err)
		}
		if !reflect.DeepEqual(got.Elem().Interface(), want) {
			t.Errorf("%s 载荷不符: %+v，期望 %+v", name, got.Elem().Interface(), want)
		}
		delete(frozen, name)
	}
	for name, want := range sampleBodies() {
		check(name, spv2.Frame{ContentType: spv2.ContentTypeMsgPack, Body: frozen[name]}, want)
	}
	payloads := map[string]any{
		"timer_call":  protocol.TimerSleepPayload{MS: 300},
		"timer_ack":   protocol.TimerSleepResult{ItemID: "timer-1", Phase: "queued", FireAt: "2026-01-01T00:00:00Z"},
		"report_call": protocol.AsyncResultPayload{ItemID: "timer-1", Phase: "done", Final: true, ReportID: "report-2", ReportSeq: 2},
	}
	for name, want := range sampleFrames(t) {
		got, err := spv2.Unmarshal(frozen[name])
		if err != nil {
			t.Fatalf("%s 解码失败: %v", name, err)
		}
		if err := got.Validate(); err != nil {
			t.Fatalf("%s 信封无效: %v", name, err)
		}
		check(name, got, payloads[name])
		got.Body, want.Body = nil, nil
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s 信封不符: %+v，期望 %+v", name, got, want)
		}
	}
	for k := range frozen {
		t.Errorf("没有解码样本 %s", k)
	}
}

func TestGoDecodesCompactRoster(t *testing.T) {
	// src/embedding/tests/fixtures.py 的 GO_ROSTER_BODY 用紧凑整数表示心跳间隔和名册版本。
	const compact = "gqhzZXJ2aWNlc5GEpG5hbWWlc3ZjLWGkYWRkcrZ3czovLzEyNy4wLjAuMTo5OTk5L3dzq2Rlc2NyaXB0aW9urOWkueWFt+acjeWK" +
		"oaxoZWFydGJlYXRfbXPNOpiocmV2aXNpb24D"
	body, err := base64.StdEncoding.DecodeString(compact)
	if err != nil {
		t.Fatal(err)
	}
	frame := spv2.Frame{ContentType: spv2.ContentTypeMsgPack, Body: body}
	var got protocol.RosterPayload
	if err := frame.DecodeBody(&got); err != nil {
		t.Fatalf("解码紧凑名册失败: %v", err)
	}
	if want := sampleBodies()["roster"]; !reflect.DeepEqual(got, want) {
		t.Fatalf("解码紧凑名册不符：得到 %+v，期望 %+v", got, want)
	}
}

func sampleFrames(t *testing.T) map[string]spv2.Frame {
	t.Helper()
	const work = "sample-work"
	caller, tool, session := spv2.ServiceRef("reasoner"), spv2.ServiceRef("timer"), spv2.ServiceRef("session")
	req, err := spv2.NewCall(work, caller, tool, "sleep", protocol.TimerSleepPayload{MS: 300})
	if err != nil {
		t.Fatal(err)
	}
	req.ID, req.CallID, req.IdempotencyKey, req.ReportTo = "request-1", "call-1", "call-1", &session
	ack, err := spv2.NewReply(req, tool, protocol.TimerSleepResult{ItemID: "timer-1", Phase: "queued", FireAt: "2026-01-01T00:00:00Z"})
	if err != nil {
		t.Fatal(err)
	}
	ack.ID = "response-1"
	report, err := spv2.NewCall(work, tool, session, "report_result", protocol.AsyncResultPayload{
		ItemID: "timer-1", Phase: "done", Final: true, ReportID: "report-2", ReportSeq: 2,
	})
	if err != nil {
		t.Fatal(err)
	}
	report.ID, report.CallID = "request-2", req.CallID
	return map[string]spv2.Frame{"timer_call": req, "timer_ack": ack, "report_call": report}
}

func sampleBodies() map[string]any {
	return map[string]any{
		"register": protocol.RegisterPayload{
			Name: "svc-a", Addr: "ws://127.0.0.1:9999/ws", Title: "向量", Description: "夹具服务",
			Settings: []protocol.Setting{{Key: "demo.setting", Default: "5m"}}, HeartbeatMS: 15000,
		},
		"heartbeat": protocol.HeartbeatPayload{Status: "ok"},
		"roster": protocol.RosterPayload{Revision: 3, Services: []protocol.ServiceCard{
			{Name: "svc-a", Addr: "ws://127.0.0.1:9999/ws", Description: "夹具服务", HeartbeatMS: 15000},
		}},
		"settings": protocol.SettingsEventPayload{Cause: "set_setting", Service: "svc-a", Results: []protocol.SettingResult{
			{Key: "tool.notify_mode", Value: "batch", OK: true},
			{Key: "ghost", Error: "未送达: 服务不在名册（可能已离线）"},
		}},
	}
}
