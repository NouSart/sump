package payloads

// 线载荷的编解码保真：TimerItem / TimerListResult / TimerStatePayload 已从 protocol 迁回 timer。
// 断言口径与原协议包保持一致：编码后再解码，结构体必须与原文完全相等。

import (
	"reflect"
	"testing"

	"github.com/NouSart/sump/protocol"
)

func TestTimerPayloadsRoundTrip(t *testing.T) {
	item := TimerItem{ItemID: "item-1", Caller: "reasoner", MS: 400, FireAt: "2026-12-11T00:00:00+08:00", Note: "备注"}
	cases := []struct {
		name  string
		value any
	}{
		{name: "TimerItem", value: item},
		{name: "TimerListResult", value: TimerListResult{Seq: 3, Timers: []TimerItem{item}}},
		{name: "TimerStatePayload", value: TimerStatePayload{Boss: "frontend", Seq: 4, Timers: []TimerItem{item}}},
		{name: "TimerStatePayload 空快照", value: TimerStatePayload{Boss: "frontend", Seq: 5}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := protocol.EncodePayload(tc.value)
			if err != nil {
				t.Fatalf("编码失败: %v", err)
			}
			got := reflect.New(reflect.TypeOf(tc.value))
			if err := protocol.DecodeRaw(raw, got.Interface()); err != nil {
				t.Fatalf("解码失败: %v", err)
			}
			if !reflect.DeepEqual(tc.value, got.Elem().Interface()) {
				t.Fatalf("编解码后不一致:\n原值: %+v\n结果: %+v", tc.value, got.Elem().Interface())
			}
		})
	}
}
