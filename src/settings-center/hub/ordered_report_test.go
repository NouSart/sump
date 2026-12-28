package hub

import (
	"errors"
	"io"
	"log"
	"testing"

	"github.com/NouSart/sump/protocol"
)

func orderedReports(t *testing.T) (*Hub, *Settings, Conn, Push) {
	t.Helper()
	h := New(log.New(io.Discard, "", 0))
	t.Cleanup(h.Stop)
	s, err := NewSettings("", nil)
	if err != nil {
		t.Fatal(err)
	}
	c := newRecorder(t)
	r, err := h.RegisterWithSettings(protocol.ServiceCard{Name: "svc"}, c, s,
		[]protocol.Setting{{Key: "mode", Default: "base"}, {Key: "token", Secret: true}, {Key: "addr", ReadOnly: true}},
		"owner", func(r protocol.RosterPayload) error {
			if r.SettingRegistration != "owner" || h.Snapshot().SettingRegistration != "" {
				t.Fatal("设置注册标识仅属于本次注册回执")
			}
			return nil
		})
	if err != nil || len(r.Plan) != 1 {
		t.Fatalf("注册失败 %v", err)
	}
	p := r.Plan[0]
	if !s.BeginPush("svc", &p) {
		t.Fatal("未开始下发")
	}
	return h, s, c, p
}

func TestOrderedRecoverySeparatesVerdictAndActual(t *testing.T) {
	for _, state := range []string{protocol.SettingApplied, protocol.SettingRejected, protocol.SettingNotApplied} {
		t.Run(state, func(t *testing.T) {
			h, s, c, p := orderedReports(t)
			p.Unconfirmed = true
			if !s.FinishPush("svc", p, false) {
				t.Fatal("未记录超时")
			}
			r := protocol.SettingReport{Registration: p.Registration, Key: p.Key, Service: "svc", Seq: 10, Value: new("live")}
			if _, ok, err := s.ReportFrom(h, "svc", c, r); !ok || err != nil || s.Items("svc")[0].State != protocol.SettingUnconfirmed {
				t.Fatalf("普通自报不得确认下发 %v", err)
			}
			// 核对结果的快照较旧，但它对这次操作给出的判断仍有效。
			r.Revision, r.State, r.Seq, r.Value = p.Revision, state, 9, new("old")
			if _, ok, err := s.ReportFrom(h, "svc", c, r); !ok || err != nil {
				t.Fatalf("应接收独立判定 %v", err)
			}
			if row := s.Items("svc")[0]; row.State != state || !row.Reported || row.Actual != "live" {
				t.Fatalf("较旧快照回滚了实际值 %+v", row)
			}
			if _, ok, err := s.ReportFrom(h, "svc", c, r); ok || err != nil {
				t.Fatal("重复回执应无副作用")
			}
			if s.FinishPush("svc", p, false) {
				t.Fatal("迟到超时撤销了结论")
			}
			r.State = protocol.SettingApplied
			if state == r.State {
				r.State = protocol.SettingRejected
			}
			r.Seq = 11
			if _, ok, err := s.ReportFrom(h, "svc", c, r); ok || !errors.Is(err, ErrInvalidSettings) {
				t.Fatal("接受了互相矛盾的结论")
			}
		})
	}
}

func TestOrderedReceiptCannotAdvanceProxySequence(t *testing.T) {
	h, s, c, p := orderedReports(t)
	r := protocol.SettingReport{Registration: p.Registration, Revision: p.Revision, State: protocol.SettingApplied, Key: p.Key, Service: "svc", Seq: 150, Value: new("base")}
	p.Report = &r
	if !s.FinishPush("svc", p, true) {
		t.Fatal("未接受直连回执")
	}
	proxy := newRecorder(t)
	report := func(seq int64, value string, want bool) {
		t.Helper()
		_, ok, err := s.ReportFrom(h, "observer", proxy, protocol.SettingReport{Key: p.Key, Service: "svc", Seq: seq, Value: new(value)})
		if ok != want || err != nil {
			t.Fatalf("代报序号 %d 接受=%t 错误=%v", seq, ok, err)
		}
	}
	report(7, "external", true)
	report(6, "late", false)
	if row := s.Items("svc")[0]; row.Actual != "external" || row.State != protocol.SettingApplied {
		t.Fatalf("代报只更新实际值 %+v", row)
	}
	r.Seq, r.Revision, r.State, r.Value = 151, 0, "", new("current")
	if _, ok, err := s.ReportFrom(h, "svc", c, r); !ok || err != nil {
		t.Fatalf("普通自报未采纳 %v", err)
	}
	report(8, "late", false)
	report(152, "external", true)
	// 没有归属的代报不能借用从公开清单中读到的版本发出决定。
	r.Revision, r.State, r.Seq = p.Revision, protocol.SettingApplied, 200
	if _, ok, err := s.ReportFrom(h, "observer", proxy, r); ok || !errors.Is(err, ErrRetiredReporter) {
		t.Fatal("接受了非注册连接的决定")
	}
}

func TestOrderedReportRejectsPartialOrUnrelatedDecision(t *testing.T) {
	h, s, c, p := orderedReports(t)
	p.Unconfirmed = true
	s.FinishPush("svc", p, false)
	good := protocol.SettingReport{Registration: p.Registration, Revision: p.Revision, State: protocol.SettingApplied, Key: p.Key, Service: "svc", Seq: 1, Value: new("base")}
	for _, wrong := range []func(*protocol.SettingReport){
		func(r *protocol.SettingReport) { r.Registration = "previous" },
		func(r *protocol.SettingReport) { r.Revision = 0 },
		func(r *protocol.SettingReport) { r.Revision++ },
		func(r *protocol.SettingReport) { r.State = "" },
		func(r *protocol.SettingReport) { r.State = protocol.SettingPending },
		func(r *protocol.SettingReport) { r.Seq = 0 },
		func(r *protocol.SettingReport) { r.Key = "addr" },
		func(r *protocol.SettingReport) { r.Value = nil },
		func(r *protocol.SettingReport) { r.Set = new(false) },
		func(r *protocol.SettingReport) { r.Key = "token"; r.Revision = 0; r.State = ""; r.Value = nil },
		func(r *protocol.SettingReport) { r.Key = "token"; r.Revision = 0; r.State = ""; r.Set = new(true) },
	} {
		r := good
		wrong(&r)
		if _, ok, _ := s.ReportFrom(h, "svc", c, r); ok {
			t.Errorf("接受无关结果 %+v", r)
		}
	}
	if v := s.Items("svc"); v[0].State != protocol.SettingUnconfirmed || v[0].Reported || v[1].Set || v[2].Reported {
		t.Fatalf("无效结果更新了状态 %+v", v)
	}
	if _, ok, err := s.ReportFrom(h, "svc", c, good); !ok || err != nil {
		t.Fatalf("有效回执被拒 %v", err)
	}
}

// 心跳恢复重新领取的是同一次操作。原尝试的迟报失效，服务仍能凭原版本去重。
func TestOrderedRecoveryKeepsOperation(t *testing.T) {
	_, s, _, first := orderedReports(t)
	if !s.FinishPush("svc", first, true) {
		t.Fatal("初始化失败")
	}
	val := "edited"
	_, p, err := s.Change("svc", "mode", &val)
	if err != nil {
		t.Fatal(err)
	}
	missed := map[string]MissedSetting{"mode": {cause: "set_setting", revision: p.Revision}}
	plans := s.RecoveryPlan("svc", missed)
	retry := plans["set_setting"]
	if len(retry) != 1 || retry[0].Revision != p.Revision || retry[0].Registration != p.Registration || retry[0].Value != val {
		t.Fatalf("恢复创建了另一条命令 %+v", retry)
	}
	if len(s.RecoveryPlan("svc", missed)) > 0 || s.FinishPush("svc", p, false) {
		t.Fatal("旧尝试仍可完成或再次领取")
	}
	if !s.BeginPush("svc", &retry[0]) {
		t.Fatal("恢复未能正常下发")
	}
	r := protocol.SettingReport{Registration: p.Registration, Revision: p.Revision, State: protocol.SettingApplied, Key: p.Key, Service: "svc", Seq: 1, Value: new(val)}
	retry[0].Report = &r
	if !s.FinishPush("svc", retry[0], true) || s.Items("svc")[0].Actual != val {
		t.Fatal("同一版本的回执未采纳")
	}
}

// 未建立下发连接也可能已由拉取执行。旧确认必须撤下，更新的自报应保留。
func TestOrderedNoConnectionDoesNotCertifyOldValue(t *testing.T) {
	for _, announced := range []bool{false, true} {
		h, s, c, first := orderedReports(t)
		first.Report = &protocol.SettingReport{Registration: first.Registration, Revision: first.Revision, State: protocol.SettingApplied, Key: first.Key, Service: "svc", Seq: 1, Value: new("base")}
		if !s.FinishPush("svc", first, true) {
			t.Fatal("注册对齐失败")
		}
		val := "new"
		_, p, err := s.Change("svc", "mode", &val)
		if err != nil {
			t.Fatal(err)
		}
		if announced {
			r := protocol.SettingReport{Service: "svc", Key: "mode", Registration: p.Registration, Seq: 2, Value: new("observed")}
			if _, ok, err := s.ReportFrom(h, "svc", c, r); err != nil || !ok {
				t.Fatal("自报未接收")
			}
		}
		if !s.FinishPush("svc", p, false) {
			t.Fatal("丢失未确认状态")
		}
		v := s.Items("svc")[0]
		if v.State != protocol.SettingUnconfirmed || v.Reported != announced || announced && v.Actual != "observed" || !announced && v.Actual != "" {
			t.Fatalf("未能区分旧确认和新的自报: %+v", v)
		}
	}
}
