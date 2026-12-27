package hub

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/NouSart/sump/protocol"
)

func TestSettingsSaveFailureKeepsLastCommit(t *testing.T) {
	for _, op := range []string{"create", "insert", "update", "reset"} {
		t.Run(op, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "settings.json")
			open := func() *Settings {
				t.Helper()
				s, err := NewSettings(path, nil)
				if err != nil {
					t.Fatal(err)
				}
				s.Declare("svc", []protocol.Setting{{Key: "mode", Default: "default"}, {Key: "other"}})
				return s
			}
			s := open()
			switch op {
			case "insert":
				if _, err := s.Set("svc", "other", "keep"); err != nil {
					t.Fatal(err)
				}
			case "update", "reset":
				// 空串也是有效的覆盖值，回滚不能把它当成未设置。
				if _, err := s.Set("svc", "mode", ""); err != nil {
					t.Fatal(err)
				}
			}
			want := s.Items("svc")[0]
			_, pending := s.DeclareAndPlan("svc", []protocol.Setting{{Key: "mode", Default: "default"}, {Key: "other"}})
			check := func(stage string, got protocol.SettingView) {
				t.Helper()
				if got.Value != want.Value || got.Overridden != want.Overridden {
					t.Errorf("%s 得到 (%q, %t)，期望 (%q, %t)", stage, got.Value, got.Overridden, want.Value, want.Overridden)
				}
			}

			// 临时文件位置被目录占用，稳定模拟写入失败，无需更改系统权限。
			if err := os.Mkdir(path+".tmp", 0o700); err != nil {
				t.Fatal(err)
			}
			var err error
			if op == "reset" {
				_, err = s.Reset("svc", "mode")
			} else {
				_, err = s.Set("svc", "mode", "unsaved")
			}
			if err == nil {
				t.Fatal("预期写入失败")
			}
			check("当前快照", s.Items("svc")[0])
			if !s.BeginPush("svc", &pending[0]) {
				t.Fatal("写入失败不应作废上次有效推送")
			}
			if op == "insert" && s.Items("svc")[1].Value != "keep" {
				t.Fatal("回滚新增项时丢失了已有覆盖值")
			}
			check("原文件重开", open().Items("svc")[0])
			if err := os.Remove(path + ".tmp"); err != nil {
				t.Fatal(err)
			}
			if _, err := s.Set("svc", "other", "ok"); err != nil {
				t.Fatal(err)
			}
			got := open().Items("svc")
			check("另一个键保存后重开", got[0])
			if got[1].Value != "ok" || !got[1].Overridden {
				t.Fatal("其他键恢复保存失败")
			}
		})
	}
}

func TestPushRevisionScope(t *testing.T) {
	s, err := NewSettings("", nil)
	if err != nil {
		t.Fatal(err)
	}
	decl := []protocol.Setting{{Key: "mode", Default: "initial"}, {Key: "keep"}, {Key: "secret", Secret: true}}
	_, initial := s.DeclareAndPlan("svc", decl)
	if len(initial) != 2 {
		t.Fatal("注册只能对齐普通可写项")
	}
	change := func(key string, value *string) Push {
		t.Helper()
		ss, p, err := s.Change("svc", key, value)
		if err != nil {
			t.Fatal(err)
		}
		if ss.Settings[2].Value != "" {
			t.Fatal("秘密值进入受理视图")
		}
		return p
	}
	v := "temporary"
	edit := change("mode", &v)
	reset := change("mode", nil)
	if reset.Value != initial[0].Value || s.BeginPush("svc", &initial[0]) || s.FinishPush("svc", edit, true) {
		t.Fatal("重置回原值后旧操作仍有效")
	}
	if !s.FinishPush("svc", reset, true) || !s.FinishPush("svc", initial[1], true) {
		t.Fatal("当前设置或其他键被误作废")
	}
	secret := change("secret", &v)
	clearSecret := change("secret", nil)
	if !s.FinishPush("svc", clearSecret, true) || s.FinishPush("svc", secret, true) || s.Items("svc")[2].Set {
		t.Fatal("旧回执覆盖了秘密项的清空状态")
	}
	s.Declare("svc", decl)
	if s.BeginPush("svc", &reset) || s.FinishPush("svc", clearSecret, true) {
		t.Fatal("重新注册后仍接纳上一轮回执")
	}
}

func TestReportDuringPush(t *testing.T) {
	s, err := NewSettings("", nil)
	if err != nil {
		t.Fatal(err)
	}
	s.Declare("svc", []protocol.Setting{{Key: "mode"}, {Key: "secret", Secret: true}})
	report := func(key, value string, seq int64) {
		t.Helper()
		if _, err := s.Report("svc", key, value, false, seq); err != nil {
			t.Fatal(err)
		}
	}
	begin := func(key string) Push {
		t.Helper()
		v := "submitted"
		_, p, err := s.Change("svc", key, &v)
		if err != nil || !s.BeginPush("svc", &p) {
			t.Fatalf("无法下发 %s: %v", key, err)
		}
		return p
	}
	report("mode", "first", 3)
	mode := begin("mode")
	report("mode", "stale", 2)
	if !s.FinishPush("svc", mode, true) || s.Items("svc")[0].Actual != "submitted" {
		t.Fatal("被拒绝的旧自报不能阻止本次成功回执")
	}
	mode = begin("mode")
	report("mode", "normalized", 0)
	report("mode", "stale", 1)
	if !s.FinishPush("svc", mode, true) || s.Items("svc")[0].Actual != "normalized" {
		t.Fatal("无序号自报应保留实际值和已有水位")
	}
	secret := begin("secret")
	report("secret", "discard", 1)
	if !s.FinishPush("svc", secret, true) || s.Items("svc")[1].Set || s.reported["svc"]["secret"].value != "" {
		t.Fatal("秘密项应保留服务自报的标记，丢弃原值")
	}
}

func TestUnconfirmedPushPreservesReportOrder(t *testing.T) {
	s, err := NewSettings("", nil)
	if err != nil {
		t.Fatal(err)
	}
	s.Declare("svc", []protocol.Setting{{Key: "mode", Default: "base"}, {Key: "token", Secret: true, Set: true}})
	report := func(seq int64, value string) {
		t.Helper()
		if _, err := s.Report("svc", "mode", value, false, seq); err != nil {
			t.Fatal(err)
		}
	}
	start := func(key, value string) Push {
		t.Helper()
		_, p, err := s.Change("svc", key, &value)
		if err != nil || !s.BeginPush("svc", &p) {
			t.Fatalf("无法开始 %s 的下发 %v", key, err)
		}
		p.Unconfirmed = true
		return p
	}
	report(8, "before")
	lost := start("mode", "first")
	if !s.FinishPush("svc", lost, false) {
		t.Fatal("当前下发被忽略")
	}
	report(7, "late")
	if v := s.Items("svc")[0]; v.Reported || v.Actual != "" || v.Value != "first" {
		t.Fatalf("迟报恢复了旧确认 %+v", v)
	}
	report(9, "")
	if v := s.Items("svc")[0]; !v.Reported || v.Actual != "" {
		t.Fatalf("明确空值应恢复确认 %+v", v)
	}

	prev := start("mode", "previous")
	next := start("mode", "latest")
	next.Unconfirmed = false
	if !s.FinishPush("svc", next, true) || s.FinishPush("svc", prev, false) {
		t.Fatal("过期的失败影响当前下发")
	}
	if v := s.Items("svc")[0]; !v.Reported || v.Actual != "latest" {
		t.Fatalf("新确认被撤下 %+v", v)
	}
	secret := start("token", "")
	if !s.FinishPush("svc", secret, false) || !s.Items("svc")[1].Set {
		t.Fatal("秘密项丢失回执时无法认定已清空")
	}
}
