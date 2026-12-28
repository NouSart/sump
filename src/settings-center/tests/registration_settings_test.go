package tests

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/settings-center/server"
	"github.com/NouSart/sump/spv2"
)

func TestInvalidDeclarationsLeaveCurrentRegistration(t *testing.T) {
	const name = "svc-declaration"
	url := centerURL(startCenter(t, name))
	registerService(t, url, name, "ws://127.0.0.1:1/spv2", []protocol.Setting{{Key: "safe", ReadOnly: true}})
	initial := pullRoster(t, url)
	for _, items := range [][]protocol.Setting{
		{{Key: "mode", Secret: true}, {Key: "mode"}},
		{{Key: "flag", ReadOnly: true, Secret: true}},
		{{Key: " "}},
		{{Key: "flag", Secret: true, Default: "synthetic-marker"}},
	} {
		c := dialCenter(t, url)
		p := protocol.RegisterPayload{Name: name, Addr: "ws://127.0.0.1:2/spv2", Settings: items}
		fillRegister(t, c, &p)
		_, err := registerIdentity(t, c, p)
		expectCode(t, err, spv2.CodeInvalidArgument, "声明不合法")
		if strings.Contains(err.Error(), "synthetic-marker") {
			t.Fatal("回执含输入值")
		}
		if got := pullRoster(t, url); got.Revision != initial.Revision {
			t.Fatal("失败注册改变名册")
		}
		ss, msg := callSettings(t, url, "list_settings", protocol.SettingsListPayload{Service: name})
		if msg != "" || len(ss.Services) != 1 || len(ss.Services[0].Settings) != 1 || ss.Services[0].Settings[0].Key != "safe" {
			t.Fatal("失败注册改变了声明")
		}
	}
}

func TestDeclarationSaveFailureKeepsPreviousRegistration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "settings.json")
	const name = "svc-save"
	url := centerURL(startCenterOpts(t, newLogger(), func(cfg *server.Config) { cfg.SettingsPath = path }, name))
	svc := startStubService(t, name)
	first, _ := registerService(t, url, name, svc.URL(), []protocol.Setting{{Key: "old", Default: "base"}})
	if _, msg := callSettings(t, url, "set_setting", protocol.SetSettingPayload{Service: name, Key: "old", Value: "keep"}); msg != "" {
		t.Fatal(msg)
	}
	initial := pullRoster(t, url)
	if err := os.Mkdir(path+".tmp", 0700); err != nil {
		t.Fatal(err)
	}
	p := protocol.RegisterPayload{Name: name, Addr: "ws://127.0.0.1:2/spv2", Settings: []protocol.Setting{{Key: "new", ReadOnly: true}}}
	c := dialCenter(t, url)
	fillRegister(t, c, &p)
	_, err := registerIdentity(t, c, p)
	expectCode(t, err, spv2.CodeInternal, "声明落盘失败")
	if strings.Contains(err.Error(), path) {
		t.Fatal("注册错误对外回显本地路径")
	}
	if got := pullRoster(t, url); got.Revision != initial.Revision {
		t.Fatal("失败的声明替换了服务名片")
	}
	if err := callCenter(t, first, "report_setting", protocol.ReportSettingPayload{Service: name, Key: "old", Value: "still-current", Seq: 1}, nil); err != nil {
		t.Fatal(err)
	}
	out, msg := callSettings(t, url, "list_settings", protocol.SettingsListPayload{Service: name})
	if msg != "" {
		t.Fatal(msg)
	}
	if v := findSetting(t, out, name, "old"); v.Value != "keep" || v.Actual != "still-current" {
		t.Fatalf("原设置未保留: %+v", v)
	}
	if err := os.Remove(path + ".tmp"); err != nil {
		t.Fatal(err)
	}
	replacement := dialCenter(t, url)
	if _, err := registerIdentity(t, replacement, p); err != nil {
		t.Fatal(err)
	}
	if err := callCenter(t, first, "report_setting", protocol.ReportSettingPayload{Service: name, Key: "old", Seq: 2}, nil); !spv2.IsCode(err, spv2.CodePermissionDenied) {
		t.Fatalf("成功重试后旧连接没有退役: %v", err)
	}
}

func TestWriteFailureReportsStorageError(t *testing.T) {
	path := filepath.Join(t.TempDir(), "settings.json")
	const name = "svc-storage"
	url := centerURL(startCenterOpts(t, newLogger(), func(cfg *server.Config) { cfg.SettingsPath = path }, name))
	svc := startStubService(t, name)
	registerService(t, url, name, svc.URL(), []protocol.Setting{{Key: "mode"}})
	p := protocol.SetSettingPayload{Service: name, Key: "mode", Value: "keep"}
	if _, msg := callSettings(t, url, "set_setting", p); msg != "" {
		t.Fatal(msg)
	}
	if err := os.Mkdir(path+".tmp", 0700); err != nil {
		t.Fatal(err)
	}
	p.Value = "next"
	for op, payload := range map[string]any{"set_setting": p, "reset_setting": protocol.ResetSettingPayload{Service: name, Key: "mode"}} {
		t.Run(op, func(t *testing.T) {
			err := callCenterAsAdmin(t, dialCenter(t, url), op, payload, nil)
			if err != nil && strings.Contains(err.Error(), path) {
				t.Error("存储错误泄露了机器路径")
			}
			expectCode(t, err, spv2.CodeInternal, "设置写入失败")
		})
	}
}
