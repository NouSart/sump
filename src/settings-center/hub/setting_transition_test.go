package hub

import (
	"bytes"
	"io"
	"log"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/NouSart/sump/protocol"
)

// 测试连接在发现临时文件后断开，稳定覆盖落盘准备与名册发布之间的窗口。
type departingConn struct {
	*rosterRecorder
	whenStaged string
}

func (c *departingConn) ConnectionDone() <-chan struct{} {
	if _, err := os.Stat(c.whenStaged); err == nil {
		_ = c.rosterRecorder.Close()
	}
	return c.rosterRecorder.ConnectionDone()
}

func TestReplacementResetsOnlyInstanceConfirmations(t *testing.T) {
	h := New(log.New(io.Discard, "", 0))
	s, err := NewSettings("", nil)
	if err != nil {
		t.Fatal(err)
	}
	card := protocol.ServiceCard{Name: "svc", HeartbeatMS: 1000}
	decl := []protocol.Setting{
		{Key: "applied", Default: "base"},
		{Key: "runtime", ReadOnly: true},
		{Key: "observer", ReadOnly: true},
	}
	register := func(c Conn) Registration {
		t.Helper()
		result, err := h.RegisterService(card, c, s, decl, func(protocol.RosterPayload) error { return nil })
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	a, b := newRecorder(t), newRecorder(t)
	register(a)
	override := "saved"
	_, edit, err := s.Change(card.Name, "applied", &override)
	if err != nil || !s.BeginPush(card.Name, &edit) || !s.FinishPush(card.Name, edit, true) {
		t.Fatalf("初始下发失败 %v", err)
	}
	report := func(c Conn, key, value string, seq int64, accepted bool) {
		t.Helper()
		p := protocol.ReportSettingPayload{Service: card.Name, Key: key, Value: value, Seq: seq}
		_, ok, err := s.ReportFrom(h, card.Name, c, p)
		if err != nil || ok != accepted {
			t.Fatalf("自报 %s seq=%d，接纳 %t，错误 %v", key, seq, ok, err)
		}
	}
	report(a, "runtime", "process-a", 7, true)
	report(a, "observer", "process-a", 7, true)
	proxy := newRecorder(t)
	report(proxy, "observer", "external", 8, true)
	again := register(a)
	report(a, "runtime", "stale", 6, false)
	if v := s.Items(card.Name); !v[0].Reported || v[1].Actual != "process-a" || again.SettingsChanged {
		t.Fatalf("同一连接刷新不应重置确认 %+v", v)
	}
	if _, changed := h.Sweep(time.Now().Add(2500*time.Millisecond), time.Second); !changed {
		t.Fatal("未进入短暂离线状态")
	}
	if register(a).SettingsChanged || s.Items(card.Name)[1].Actual != "process-a" {
		t.Fatal("恢复窗口内同一连接重新注册应保留上报")
	}
	report(a, "runtime", "late", 6, false)
	fresh := register(b)
	if !fresh.SettingsChanged || len(fresh.Plan) != 1 || fresh.Plan[0].Value != override {
		t.Errorf("换连接须通知更新并保留目标覆盖 %+v", fresh)
	}
	report(proxy, "runtime", "late", 6, false)
	v := s.Items(card.Name)
	if v[0].Value != override || v[0].Reported || v[0].Actual != "" || v[1].Reported || v[1].Actual != "" {
		t.Errorf("旧确认不应作为新连接的实际值 %+v", v)
	}
	if !v[2].Reported || v[2].Actual != "external" {
		t.Errorf("独立代报被清除 %+v", v[2])
	}
	report(b, "runtime", "", 1, true)
	if v := s.Items(card.Name)[1]; !v.Reported || v.Actual != "" {
		t.Errorf("明确报告的空值应有确认标志 %+v", v)
	}
}

func TestAbortedRegistrationKeepsSettings(t *testing.T) {
	path := filepath.Join(t.TempDir(), "settings.json")
	h := New(log.New(io.Discard, "", 0))
	settings, err := NewSettings(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	old := newRecorder(t)
	card := protocol.ServiceCard{Name: "svc", Addr: "old"}
	decl := []protocol.Setting{{Key: "mode", Default: "initial"}}
	reply := func(protocol.RosterPayload) error { return nil }
	if _, err := h.RegisterService(card, old, settings, decl, reply); err != nil {
		t.Fatal(err)
	}
	want := "retained"
	_, plan, err := settings.Change(card.Name, "mode", &want)
	if err != nil {
		t.Fatal(err)
	}
	b := &departingConn{rosterRecorder: newRecorder(t), whenStaged: path + ".tmp"}
	_, err = h.RegisterService(protocol.ServiceCard{Name: card.Name, Addr: "new"}, b, settings, nil, reply)
	if err == nil {
		t.Fatal("未拒绝已经断开的连接")
	}
	check := func(s *Settings) {
		t.Helper()
		got := s.Items(card.Name)
		if len(got) != 1 || got[0].Value != want || !got[0].Overridden {
			t.Errorf("未完成的注册清掉了上次保存的设置: %+v", got)
		}
	}
	check(settings)
	if !settings.BeginPush(card.Name, &plan) {
		t.Error("未完成的注册淘汰了之前的下发")
	}
	if cur, ok := h.Conn(card.Name); !ok || cur != old {
		t.Fatal("原订阅丢失")
	}
	reopened, err := NewSettings(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	reopened.Declare(card.Name, decl)
	check(reopened)
	if _, err := os.Stat(path + ".tmp"); !os.IsNotExist(err) {
		t.Fatalf("遗留临时设置文件: %v", err)
	}
}

func TestReplacingSettingsFileFailsBeforeTakeover(t *testing.T) {
	h := New(nil)
	s, err := NewSettings("", nil)
	if err != nil {
		t.Fatal(err)
	}
	old := newRecorder(t)
	reply := func(protocol.RosterPayload) error { return nil }
	card := protocol.ServiceCard{Name: "svc", Addr: "old"}
	if _, err := h.RegisterService(card, old, s, []protocol.Setting{{Key: "mode"}}, reply); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Set(card.Name, "mode", "keep"); err != nil {
		t.Fatal(err)
	}
	// 临时文件可写，目标是现有目录，稳定模拟最后一次改名失败。
	s.path = filepath.Join(t.TempDir(), "existing-directory")
	if err := os.Mkdir(s.path, 0700); err != nil {
		t.Fatal(err)
	}
	card.Addr = "replacement"
	if _, err := h.RegisterService(card, newRecorder(t), s, nil, reply); err != ErrSaveSettings {
		t.Fatalf("改名失败未明确上报: %v", err)
	}
	if cur, ok := h.Conn(card.Name); !ok || cur != old {
		t.Fatal("文件替换失败后原连接被替换")
	}
	if got := s.Items(card.Name); len(got) != 1 || got[0].Value != "keep" {
		t.Fatal("文件替换失败后丢失原覆盖")
	}
	if _, err := os.Stat(s.path + ".tmp"); !os.IsNotExist(err) {
		t.Fatalf("遗留临时文件: %v", err)
	}
}

func TestSupersededRegistrationDiscardsSettingsPlan(t *testing.T) {
	h := New(nil)
	s, err := NewSettings("", nil)
	if err != nil {
		t.Fatal(err)
	}
	card := protocol.ServiceCard{Name: "svc", Addr: "old"}
	fresh := newRecorder(t)
	res, err := h.RegisterService(card, newRecorder(t), s, []protocol.Setting{{Key: "old"}}, func(protocol.RosterPayload) error {
		next := protocol.ServiceCard{Name: card.Name, Addr: "new"}
		r, err := h.RegisterService(next, fresh, s, []protocol.Setting{{Key: "new"}}, func(protocol.RosterPayload) error { return nil })
		if err != nil || len(r.Plan) != 1 || r.Plan[0].Key != "new" {
			t.Fatalf("新注册下发异常: %+v, %v", r, err)
		}
		return nil
	})
	if err != nil || res.SettingsChanged || len(res.Plan) != 0 {
		t.Fatalf("旧回执仍在触发下发: %+v, %v", res, err)
	}
	if cur, ok := h.Conn(card.Name); !ok || cur != fresh {
		t.Fatal("旧回执覆盖了新订阅")
	}
	if got := s.Items(card.Name); len(got) != 1 || got[0].Key != "new" {
		t.Fatal("旧回执覆盖了新声明")
	}
}

func TestSettingClassChangeDropsPriorState(t *testing.T) {
	const name = "svc"
	const key = "mode"
	for _, kind := range []string{"secret", "read-only", "withdrawn"} {
		t.Run(kind, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "settings.json")
			s, err := NewSettings(path, nil)
			if err != nil {
				t.Fatal(err)
			}
			ordinary := []protocol.Setting{{Key: key, Default: "default"}, {Key: "kept", Default: "unrelated"}}
			s.Declare(name, ordinary)
			if _, err := s.Set(name, key, "previous-override"); err != nil {
				t.Fatal(err)
			}
			if _, err := s.Set(name, "kept", "keep"); err != nil {
				t.Fatal(err)
			}
			if _, err := s.Report(name, key, "previous-actual", false, 99); err != nil {
				t.Fatal(err)
			}
			intermediate := []protocol.Setting{{Key: "kept"}}
			switch kind {
			case "secret":
				intermediate = append(intermediate, protocol.Setting{Key: key, Secret: true})
			case "read-only":
				intermediate = append(intermediate, protocol.Setting{Key: key, ReadOnly: true, Default: "boot"})
			}
			_, plan := s.DeclareAndPlan(name, intermediate)
			if len(plan) != 1 || plan[0].Key != "kept" || plan[0].Value != "keep" {
				t.Fatal("类型转换影响了其他键")
			}
			if kind == "read-only" && s.Items(name)[1].Reported {
				t.Error("只读项沿用了原普通项的实际值")
			}
			if kind == "secret" {
				if _, err := s.Report(name, key, "", true, 1); err != nil || !s.Items(name)[1].Set {
					t.Error("新秘密项的首次标记被旧序号挡住")
				}
			}
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if bytes.Contains(raw, []byte("previous-")) {
				t.Error("旧类型的覆盖值仍在设置文件里")
			}
			reopened, err := NewSettings(path, nil)
			if err != nil {
				t.Fatal(err)
			}
			for _, store := range []*Settings{s, reopened} {
				store.Declare(name, ordinary)
				got := store.Items(name)
				if got[0].Value != "default" || got[0].Overridden || got[0].Reported || got[1].Value != "keep" {
					t.Errorf("重新声明后旧类型的数据复活: %+v", got)
				}
			}
		})
	}
}
