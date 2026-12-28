package service

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/NouSart/sump/protocol"
)

func TestOrderedQueuedCommandsSkipStale(t *testing.T) {
	for _, cancelled := range []bool{false, true} {
		name := "accepted"
		if cancelled {
			name = "cancelled"
		}
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := New(Config{Name: "worker", SecretFile: "-", KeyFile: "-"})
				s.settingRegistration = "reg"
				var applied []string
				s.HandleSetting("mode", "base", func(v string) error { applied = append(applied, v); return nil })
				entry, _ := s.writableSetting("mode")
				done := make(chan struct{})
				entry.lane.gate <- struct{}{}
				submit := func(ctx context.Context, rev uint64, v string) {
					go func() {
						_, _ = s.applyPulledSetting(ctx, done, rev, protocol.SettingView{Registration: "reg", Revision: rev, State: protocol.SettingPending, Key: "mode", Value: v, Default: "base", Overridden: true})
					}()
					synctest.Wait()
				}
				submit(t.Context(), 1, "old")
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				submit(ctx, 2, "new")
				if cancelled {
					cancel()
					synctest.Wait()
				}
				entry.lane.release()
				synctest.Wait()
				if cancelled && len(applied) != 0 || !cancelled && (len(applied) != 1 || applied[0] != "new") {
					t.Fatalf("已收到更高版本时，排队的旧值不应进入业务回调 %v", applied)
				}
			})
		})
	}
}

// 各项同时进入校验；写入同一份秘密文件后，再从新实例读回验证。
func TestConcurrentSecretValidationAndPersistence(t *testing.T) {
	cfg := Config{Name: "parallel", KeyFile: "-", SecretFile: filepath.Join(t.TempDir(), "secrets.json")}
	s := New(cfg)
	entered, release := make(chan string, 2), make(chan struct{})
	resume := sync.OnceFunc(func() { close(release) })
	defer resume()
	validate := func(v string) error { entered <- v; <-release; return nil }
	s.HandleSecret("left", validate)
	s.HandleSecret("right", validate)
	results := make(chan error, 2)
	go func() { results <- s.ApplySetting("left", "synthetic-left") }()
	go func() { results <- s.ApplySetting("right", "synthetic-right") }()
	for range 2 {
		select {
		case <-entered:
		case <-time.After(3 * time.Second):
			t.Fatal("独立秘密项的校验互相阻塞")
		}
	}
	resume()
	for range 2 {
		if err := <-results; err != nil {
			t.Fatal(err)
		}
	}
	restarted := New(cfg)
	restarted.HandleSecret("left", nil)
	restarted.HandleSecret("right", nil)
	restarted.loadSecrets()
	for _, key := range []string{"left", "right"} {
		if restarted.SettingValue(key) != "synthetic-"+key {
			t.Fatalf("%s 未能从文件恢复", key)
		}
	}
}

func TestOrderedPanicDoesNotPublishOrReplay(t *testing.T) {
	s := New(Config{Name: "worker", KeyFile: "-", SecretFile: "-"})
	s.settingRegistration = "reg"
	var calls int
	s.HandleSetting("mode", "base", func(v string) error { calls++; panic("synthetic") })
	entry, _ := s.writableSetting("mode")
	p := protocol.ConfigurePayload{Key: "mode", Value: "bad", Default: "base", Overridden: true, Registration: "reg", Revision: 1}
	for range 2 {
		if _, r, err := s.applyOrdered(entry, p); !errors.Is(err, errNoDecision) || r != nil {
			t.Fatalf("回调中断不能报告成功或拒绝 %v %+v", err, r)
		}
	}
	if calls != 1 || s.SettingValue("mode") != "base" || s.checkDecision(entry, "reg", 1) != nil {
		t.Fatal("中断后不应推断业务结果或重放")
	}
}

// 拉取先发出，旧下发随后完成，但中心返回的是更新的版本。此时判断顺序
// 应使用中心的受理序号，不能让本地拉取请求的发起时刻掩盖新决定。
func TestOrderedPullUsesCenterRevision(t *testing.T) {
	s := New(Config{Name: "worker", SecretFile: "-", KeyFile: "-"})
	s.settingRegistration = "scope"
	s.HandleSetting("mode", "base", nil)
	s.settingSeq = 1
	entry, _ := s.writableSetting("mode")
	p := protocol.ConfigurePayload{Registration: "scope", Revision: 4, Key: "mode", Value: "old", Default: "base", Overridden: true}
	if _, _, err := s.applyOrdered(entry, p); err != nil {
		t.Fatal(err)
	}
	newer := protocol.SettingView{Registration: "scope", Revision: 5, State: protocol.SettingPending, Key: "mode", Value: "new", Default: "base", Overridden: true}
	ok, err := s.applyPulledSetting(t.Context(), nil, 1, newer)
	if !ok || err != nil || s.SettingValue("mode") != "new" {
		t.Fatalf("下发与拉取乱序丢了最新版本: %v %v", ok, err)
	}
}

// 旧式秘密项可在保存前修改运行时状态。首次写盘失败没有旧值可回滚，
// 或者回滚本身失败，服务都没有证据确认运行时仍是旧值。
func TestOrderedSecretRollbackUncertain(t *testing.T) {
	for _, known := range []bool{false, true} {
		s := New(Config{Name: "worker", KeyFile: "-", SecretFile: "-"})
		s.settingRegistration = "scope"
		var calls int
		var live string
		s.HandleSecret("token", func(v string) error {
			calls++
			if v == "old" && live == "candidate" {
				return errors.New("rollback failed")
			}
			live = v
			return nil
		})
		if known {
			if err := s.ApplySetting("token", "old"); err != nil {
				t.Fatal(err)
			}
		}
		s.writeSecretsHook = func(map[string]string) error { return errors.New("write failed") }
		entry, _ := s.writableSetting("token")
		p := protocol.ConfigurePayload{Key: "token", Value: "candidate", Registration: "scope", Revision: 1}
		for range 2 {
			if _, r, err := s.applyOrdered(entry, p); !errors.Is(err, errNoDecision) || r != nil {
				t.Fatal("无法确认回滚时返回了确定结果")
			}
		}
		want := 1
		if known {
			want = 3
		}
		if calls != want || live != "candidate" || s.checkDecision(entry, "scope", 1) != nil {
			t.Fatal("未知结果被重放或误报")
		}
	}
}
