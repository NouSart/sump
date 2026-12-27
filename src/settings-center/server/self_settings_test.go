package server

import (
	"io"
	"log"
	"math"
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
				if err := s.applySelfSetting(key, strconv.FormatInt(n, 10)); err != nil {
					t.Fatalf("%d: %v", n, err)
				}
			}
			for _, n := range []int64{-1, 0, 99, limit + 1, math.MaxInt64} {
				if err := s.applySelfSetting(key, strconv.FormatInt(n, 10)); err == nil {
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
