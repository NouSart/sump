package tests

// 示范：名片里 sleep / cancel 的 input Schema 必须覆盖实现真正解码的载荷结构体。
// 这是 schemacheck 的用法样板；其余服务的同类测试留给 WP-1.2b。

import (
	"testing"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/service/schemacheck"
	"github.com/NouSart/sump/spv2"
	"github.com/NouSart/sump/timer/server"
)

func timerMethod(t *testing.T, methods []spv2.Method, name string) spv2.Method {
	t.Helper()
	for _, m := range methods {
		if m.Name == name {
			return m
		}
	}
	t.Fatalf("timer 名片里没有 method %q: %+v", name, methods)
	return spv2.Method{}
}

func TestTimerToolSchemaMatchesPayload(t *testing.T) {
	sc := startStubCenter(t)
	_ = startTimer(t, sc, server.Config{})

	sc.mu.Lock()
	card := sc.cards["timer"]
	sc.mu.Unlock()

	cases := []struct {
		method  string
		payload any
	}{
		{"sleep", protocol.TimerSleepPayload{}},
		{"cancel", protocol.TimerCancelPayload{}},
	}
	for _, tc := range cases {
		m := timerMethod(t, card.Methods, tc.method)
		if err := schemacheck.Check(tc.payload, m.Input); err != nil {
			t.Fatalf("%s.input 与实际载荷不符: %v", tc.method, err)
		}
	}
}
