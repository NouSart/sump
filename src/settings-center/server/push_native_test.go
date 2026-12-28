package server

import (
	"reflect"
	"testing"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/settings-center/hub"
	"github.com/NouSart/sump/spv2"
)

// 线路编号能对应请求，也要核实本次设置的归属。错误详情来自另一个版本时，
// 不能把其中的拒绝或实际值套在本次设置上。
func TestOrderedConfigureReplyBinding(t *testing.T) {
	view := protocol.SettingView{Registration: "scope", Revision: 7, Key: "mode", Value: "new"}
	p := protocol.SettingReport{Service: "worker", Key: view.Key, Registration: view.Registration, Revision: view.Revision, State: protocol.SettingRejected, Seq: 4, Value: new("base")}
	for _, tc := range []struct {
		name   string
		reject bool
		change func(*protocol.SettingReport)
	}{
		{"拒绝", true, nil},
		{"成功", false, nil},
		{"拒绝时版本错误", true, func(r *protocol.SettingReport) { r.Revision++ }},
		{"成功时版本错误", false, func(r *protocol.SettingReport) { r.Revision++ }},
		{"拒绝时注册错误", true, func(r *protocol.SettingReport) { r.Registration = "old" }},
		{"拒绝时详情与终态矛盾", true, func(r *protocol.SettingReport) { r.State = protocol.SettingApplied }},
		{"拒绝时快照无序号", true, func(r *protocol.SettingReport) { r.Seq = 0 }},
		{"成功时混入秘密标记", false, func(r *protocol.SettingReport) { r.Set = new(true) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			item := hub.Push{SettingView: view}
			r := p
			if !tc.reject {
				r.State, r.Value = protocol.SettingApplied, new(view.Value)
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
			if item.Unconfirmed || item.Report == nil || !reflect.DeepEqual(*item.Report, r) || result.OK == tc.reject {
				t.Fatal("有效回执未被识别")
			}
		})
	}
}

func TestOrderedConfigureExplicitSnapshot(t *testing.T) {
	for _, tc := range []struct {
		name   string
		secret bool
		field  string
		input  any
		valid  bool
	}{
		{"missing", false, "", nil, false},
		{"null", false, "value", nil, false},
		{"empty", false, "value", "", true},
		{"not-empty", false, "value", "new", true},
		{"no-flag", true, "", nil, false},
		{"null-flag", true, "set", nil, false},
		{"cleared", true, "set", false, true},
		{"present", true, "set", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			view := protocol.SettingView{Key: "mode", Registration: "scope", Revision: 7, Secret: tc.secret}
			for _, state := range []string{protocol.SettingApplied, protocol.SettingRejected} {
				snapshot := map[string]any{"service": "worker", "key": view.Key, "registration": view.Registration, "revision": view.Revision, "seq": int64(9), "state": state}
				if tc.field != "" {
					snapshot[tc.field] = tc.input
				}
				var f spv2.Frame
				var err error
				if state == protocol.SettingApplied {
					f.Body, err = spv2.EncodeBody(map[string]any{"status": state, "report": snapshot})
					if err != nil {
						t.Fatal(err)
					}
				} else {
					f.Error = spv2.ErrCode(spv2.CodeInvalidArgument, "拒绝", false, map[string]any{"report": snapshot})
					err = f.Error
				}
				item := hub.Push{SettingView: view}
				var result protocol.SettingResult
				readConfigureReply("worker", &item, &result, f, err)
				if (item.Report != nil) != tc.valid || item.Unconfirmed == tc.valid || result.OK != (tc.valid && state == protocol.SettingApplied) {
					t.Errorf("%s 明确快照=%v，待核实=%v，成功=%v", state, item.Report != nil, item.Unconfirmed, result.OK)
				}
			}
		})
	}
}
