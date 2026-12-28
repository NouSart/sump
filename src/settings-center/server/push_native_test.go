package server

import (
	"testing"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/settings-center/hub"
	"github.com/NouSart/sump/spv2"
)

// 线路编号能对应请求，也要核实本次设置的归属。错误详情来自另一个版本时，
// 不能把其中的拒绝或实际值套在本次设置上。
func TestOrderedConfigureReplyBinding(t *testing.T) {
	view := protocol.SettingView{Registration: "scope", Revision: 7, Key: "mode", Value: "new"}
	p := protocol.ReportSettingPayload{Service: "worker", Key: view.Key, Registration: view.Registration, Revision: view.Revision, State: protocol.SettingRejected, Seq: 4, Value: "base"}
	for _, tc := range []struct {
		name   string
		reject bool
		change func(*protocol.ReportSettingPayload)
	}{
		{"拒绝", true, nil},
		{"成功", false, nil},
		{"拒绝时版本错误", true, func(r *protocol.ReportSettingPayload) { r.Revision++ }},
		{"成功时版本错误", false, func(r *protocol.ReportSettingPayload) { r.Revision++ }},
		{"拒绝时注册错误", true, func(r *protocol.ReportSettingPayload) { r.Registration = "old" }},
		{"拒绝时详情与终态矛盾", true, func(r *protocol.ReportSettingPayload) { r.State = protocol.SettingApplied }},
		{"拒绝时快照无序号", true, func(r *protocol.ReportSettingPayload) { r.Seq = 0 }},
		{"成功时混入秘密标记", false, func(r *protocol.ReportSettingPayload) { r.Set = true }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			item := hub.Push{SettingView: view}
			r := p
			if !tc.reject {
				r.State, r.Value = protocol.SettingApplied, view.Value
			}
			if tc.change != nil {
				tc.change(&r)
			}
			var f spv2.Frame
			var err error
			if tc.reject {
				f.Error = spv2.ErrCode(spv2.CodeInvalidArgument, "拒绝", false, map[string]any{"report": r})
				err = f.Error
			} else {
				f.Body, err = spv2.EncodeBody(protocol.ConfigureResult{Status: protocol.SettingApplied, Report: &r})
				if err != nil {
					t.Fatal(err)
				}
			}
			var result protocol.SettingResult
			readConfigureReply("worker", &item, &result, f, err)
			if tc.change != nil {
				if !item.Unconfirmed || item.Report != nil || result.OK {
					t.Fatal("无关回执给出了确定结论")
				}
				return
			}
			if item.Unconfirmed || item.Report == nil || *item.Report != r || result.OK == tc.reject {
				t.Fatal("有效回执未被识别")
			}
		})
	}
}
