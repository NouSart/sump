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
