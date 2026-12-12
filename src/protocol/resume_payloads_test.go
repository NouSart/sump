package protocol

// 第三步 M1 的加法载荷契约：AsyncResultPayload 的直报标识（report_id / report_seq）
// 与 session → agent 的补报唤醒（ResumePayload / ResumeReport）。
// 钉住线路键名与「未设置不上线」：工具与 session 是两个进程，字段名漂移不会被
// Go 结构体往返测试抓到。

import "testing"

// TestAsyncResultReportKeys 钉住直报标识的线路键：设置时上线、零值不上线
// （旧调用方的载荷形状与 hash 不能因新增字段而漂移）。
func TestAsyncResultReportKeys(t *testing.T) {
	raw, err := EncodePayload(AsyncResultPayload{
		ItemID: "item-1", Phase: "done", Text: "完成", Final: true,
		ReportID: "r-01J", ReportSeq: 2,
	})
	if err != nil {
		t.Fatal(err)
	}
	m := decodeMap(t, raw)
	if m["report_id"] != "r-01J" {
		t.Fatalf("report_id 线路键不对: %v", m)
	}
	if _, has := m["report_seq"]; !has {
		t.Fatalf("缺少线路键 report_seq（当前键：%v）", keysOf(m))
	}
	var back AsyncResultPayload
	if err := DecodeRaw(raw, &back); err != nil {
		t.Fatal(err)
	}
	if back.ReportID != "r-01J" || back.ReportSeq != 2 {
		t.Fatalf("直报标识往返丢失: %+v", back)
	}

	// 零值：两个新键都不得上线。
	raw, err = EncodePayload(AsyncResultPayload{ItemID: "item-1", Phase: "done", Final: true})
	if err != nil {
		t.Fatal(err)
	}
	m = decodeMap(t, raw)
	for _, key := range []string{"report_id", "report_seq"} {
		if _, has := m[key]; has {
			t.Fatalf("零值不应上线键 %q（当前键：%v）", key, keysOf(m))
		}
	}
}

// TestResumePayloadWireShape 钉住唤醒载荷的线路形状：snake_case 键、trigger 复用
// Trigger 类型、report 摘要全字段往返；Report=nil 时 report 键不上线。
func TestResumePayloadWireShape(t *testing.T) {
	in := ResumePayload{
		Work:    "w-1",
		Trigger: Trigger{Kind: "report", Item: "42"},
		Report: &ResumeReport{
			SourceService: "shell", RemoteItemID: "item-1", CallID: "call-01J",
			Phase: "done", Text: "命令完成",
			Data:  map[string]any{"exit_code": int64(0)},
			Final: true,
		},
	}
	raw, err := EncodePayload(in)
	if err != nil {
		t.Fatal(err)
	}
	m := decodeMap(t, raw)
	for _, key := range []string{"work", "trigger", "report"} {
		if _, has := m[key]; !has {
			t.Fatalf("resume 载荷缺少线路键 %q（当前键：%v）", key, keysOf(m))
		}
	}
	trigger := m["trigger"].(map[string]any)
	if trigger["kind"] != "report" || trigger["item"] != "42" {
		t.Fatalf("trigger 线路形状不对: %v", trigger)
	}
	report := m["report"].(map[string]any)
	for _, key := range []string{"source_service", "remote_item_id", "call_id", "phase", "text", "data", "final"} {
		if _, has := report[key]; !has {
			t.Fatalf("report 摘要缺少线路键 %q（当前键：%v）", key, keysOf(report))
		}
	}
	var back ResumePayload
	if err := DecodeRaw(raw, &back); err != nil {
		t.Fatal(err)
	}
	if back.Work != in.Work || back.Trigger != in.Trigger || back.Report == nil {
		t.Fatalf("resume 往返丢失: %+v", back)
	}
	if back.Report.SourceService != "shell" || back.Report.RemoteItemID != "item-1" ||
		back.Report.CallID != "call-01J" || back.Report.Phase != "done" ||
		back.Report.Text != "命令完成" || !back.Report.Final {
		t.Fatalf("report 摘要往返丢失: %+v", back.Report)
	}
	if back.Report.Data["exit_code"] != int64(0) {
		t.Fatalf("report.data 往返丢失: %+v", back.Report.Data)
	}

	// Report=nil：report 键不上线（唤醒可以只带 trigger，让 agent 自己取权威记录）。
	raw, err = EncodePayload(ResumePayload{Work: "w-1", Trigger: Trigger{Kind: "report", Item: "42"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, has := decodeMap(t, raw)["report"]; has {
		t.Fatal("Report=nil 时 report 键不应上线")
	}
}
