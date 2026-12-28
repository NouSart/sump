package server

import (
	"io"
	"log"
	"math"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/settings-center/hub"
)

func TestSelfSettingsIgnoreSupersededApply(t *testing.T) {
	logger := log.New(io.Discard, "", 0)
	st, err := hub.NewSettings("", logger)
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{settings: st, hub: hub.New(logger), logger: logger, sweepWake: make(chan struct{}, 1)}
	st.Declare(selfServiceName, []protocol.Setting{{Key: settingSweepMS, Default: "1000"}})
	previous := "2000"
	_, old, err := st.Change(selfServiceName, settingSweepMS, &previous)
	if err != nil {
		t.Fatal(err)
	}
	_, current, err := st.Change(selfServiceName, settingSweepMS, nil)
	if err != nil {
		t.Fatal(err)
	}
	s.applyOrPush(selfServiceName, current, "reset_setting")
	s.applyOrPush(selfServiceName, old, "set_setting")
	if n := s.sweepMS.Load(); n != 1000 {
		t.Fatalf("已重置到 1000ms，迟到的生效步骤又改成了 %dms", n)
	}
}

func TestSelfSettingIntervalBounds(t *testing.T) {
	for _, key := range []string{settingSweepMS, settingHeartbeatFallbackMS} {
		t.Run(key, func(t *testing.T) {
			s := &Server{sweepWake: make(chan struct{}, 1)}
			limit := int64(math.MaxInt64) / int64(time.Millisecond)
			if key == settingHeartbeatFallbackMS {
				limit /= 3
			}
			for _, n := range []int64{100, limit} {
				if err := s.applySelfSetting(protocol.SettingView{Key: key, Value: strconv.FormatInt(n, 10), Overridden: true}); err != nil {
					t.Fatalf("%d: %v", n, err)
				}
			}
			for _, n := range []int64{-1, 0, 99, limit + 1, math.MaxInt64} {
				if err := s.applySelfSetting(protocol.SettingView{Key: key, Value: strconv.FormatInt(n, 10), Overridden: true}); err == nil {
					t.Errorf("不应接受 %dms", n)
				}
			}
			got := s.sweepMS.Load()
			if key == settingHeartbeatFallbackMS {
				got = s.hbFallbackMS.Load()
			}
			if got != limit {
				t.Fatalf("无效设置改变了正在使用的周期: %dms", got)
			}
		})
	}
}

func TestStartupIntervalBounds(t *testing.T) {
	for _, cfg := range []Config{
		{Heartbeat: time.Microsecond},
		{Sweep: time.Microsecond},
		{Heartbeat: time.Duration(hub.MaxHeartbeatMS+1) * time.Millisecond},
	} {
		cfg.Addr = "127.0.0.1:0"
		cfg.KeyFile = "-"
		cfg.AuthMode = AuthModeOff
		s, err := Start(cfg, log.New(io.Discard, "", 0))
		if err == nil {
			_ = s.Shutdown()
			t.Fatalf("启动参数不应通过: %v / %v", cfg.Heartbeat, cfg.Sweep)
		}
	}
}

func TestSelfSettingRecovery(t *testing.T) {
	cfg := Config{Addr: "127.0.0.1:0", KeyFile: "-", AuthMode: AuthModeOff,
		SettingsPath: filepath.Join(t.TempDir(), "settings.json"), Sweep: 25 * time.Millisecond, Heartbeat: 75 * time.Millisecond}
	start := func() *Server {
		t.Helper()
		s, err := Start(cfg, log.New(io.Discard, "", 0))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = s.Shutdown() })
		return s
	}
	s := start()
	read := func(key, expected, actual, state string) {
		t.Helper()
		for _, v := range s.settings.Items(selfServiceName) {
			if v.Key != key {
				continue
			}
			live := s.sweepMS.Load()
			if key == settingHeartbeatFallbackMS {
				live = s.hbFallbackMS.Load()
			}
			if !v.Reported || v.Value != expected || v.Actual != actual || v.State != state || strconv.FormatInt(live, 10) != actual {
				t.Errorf("%s 目标 %s 实际 %s 状态 %s，得到目标 %q 实际 %q 已报告 %v 状态 %q 运行中 %d", key, expected, actual, state, v.Value, v.Actual, v.Reported, v.State, live)
			}
			return
		}
		t.Fatalf("缺少设置 %s", key)
	}
	change := func(key string, value *string) {
		t.Helper()
		_, item, err := s.settings.Change(selfServiceName, key, value)
		if err != nil {
			t.Fatal(err)
		}
		cause := "set_setting"
		if value == nil {
			cause = "reset_setting"
		}
		s.applyOrPush(selfServiceName, item, cause)
	}
	read(settingSweepMS, "25", "25", protocol.SettingApplied)
	read(settingHeartbeatFallbackMS, "75", "75", protocol.SettingApplied)
	valid, bad := "250", "25"
	change(settingSweepMS, &valid)
	change(settingSweepMS, &bad)
	read(settingSweepMS, "25", "250", protocol.SettingRejected)
	invalid := "99"
	change(settingSweepMS, &invalid)
	change(settingHeartbeatFallbackMS, &valid)
	if err := s.Shutdown(); err != nil {
		t.Fatal(err)
	}
	s = start()
	read(settingSweepMS, "99", "25", protocol.SettingRejected)
	read(settingHeartbeatFallbackMS, "250", "250", protocol.SettingApplied)
	change(settingSweepMS, &valid)
	change(settingSweepMS, nil)
	change(settingHeartbeatFallbackMS, nil)
	read(settingSweepMS, "25", "25", protocol.SettingApplied)
	read(settingHeartbeatFallbackMS, "75", "75", protocol.SettingApplied)
}
func TestLocalSettingSupersessionAndIndependence(t *testing.T) {
	s, err := Start(Config{Addr: "127.0.0.1:0", KeyFile: "-", AuthMode: AuthModeOff}, log.New(io.Discard, "", 0))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Shutdown() })
	change := func(key, value string) hub.Push {
		t.Helper()
		_, p, err := s.settings.Change(selfServiceName, key, &value)
		if err != nil {
			t.Fatal(err)
		}
		return p
	}

	// A 已落地，还没记回执。B 已受理，不能由 A 完成 B，也不能在 B 被拒绝时丢掉实际值。
	a := change(settingSweepMS, "250")
	if !s.settings.BeginPush(selfServiceName, &a) {
		t.Fatal("A 未开始")
	}
	if err := s.applySelfSetting(a.SettingView); err != nil {
		t.Fatal(err)
	}
	b := change(settingSweepMS, "50")
	if s.settings.FinishLocal(selfServiceName, a, true, "250") {
		t.Fatal("采纳了迟到的 A")
	}
	s.applyOrPush(selfServiceName, b, "set_setting")
	for _, v := range s.settings.Items(selfServiceName) {
		if v.Key == settingSweepMS && (!v.Reported || v.Actual != "250" || v.State != protocol.SettingRejected || v.Value != "50") {
			t.Fatalf("B 拒绝后实际值有误: %+v", v)
		}
	}

	h := change(settingHeartbeatFallbackMS, "+0300")
	s.sweepMS.mu.Lock()
	defer s.sweepMS.mu.Unlock()
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.applyOrPush(selfServiceName, h, "set_setting")
	}()
	select {
	case <-done:
		for _, v := range s.settings.Items(selfServiceName) {
			if v.Key == settingHeartbeatFallbackMS && v.Reported && v.Actual == "300" && v.State == protocol.SettingApplied {
				return
			}
		}
		t.Fatal("心跳实际值没有规范为 300")
	case <-time.After(2 * time.Second):
		t.Fatal("独立心跳设置被扫描间隔阻塞")
	}
}
