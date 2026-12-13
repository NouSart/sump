package service

// CallWithRefHeader（第四步 B5b-1）的验收：deliver 这类出站动作既要自定义 from
// （spec §6.5 的 agent + authority=runtime），又要账本帧头（幂等键）。
// 这里钉住两件事：from 原样上线（不被骨架改回本服务身份）、幂等键同时上线。
// 连接走的是同一条连接池路径，hello 签名与 Call 完全一致，由 spv2 侧与
// reasoner 的严格门户用例覆盖。

import (
	"context"
	"testing"
	"time"

	"github.com/NouSart/sump/spv2"
)

func TestCallWithRefHeaderSendsFromAndLedgerFields(t *testing.T) {
	url, in := startPoolPeer(t, "peer", nil)
	// strict：连接身份 = 首帧 from.id，而这里 from 是 agent:reasoner（交付动作的真实形态），
	// 所以调用方骨架必须就是 reasoner——服务名与 from.id 一致，hello 才签得出来、验得过去。
	s := newPoolCaller(t, Config{Name: "reasoner"})
	callerRoster(s, "peer", url)

	from := spv2.AgentRef("reasoner").WithAuthority(spv2.AuthorityRuntime)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := s.CallWithRefHeader(ctx, from, "peer", "echo", "hi", "w-ref-header",
		CallHeader{IdempotencyKey: "dlv-1"}); err != nil {
		t.Fatalf("CallWithRefHeader 失败: %v", err)
	}
	select {
	case f := <-in:
		if f.From.Kind != "agent" || f.From.ID != "reasoner" || f.From.Authority != spv2.AuthorityRuntime {
			t.Fatalf("对端收到的 from = %+v，应原样转发 agent:reasoner/runtime", f.From)
		}
		if f.IdempotencyKey != "dlv-1" {
			t.Fatalf("对端收到的 idempotency_key = %q, want dlv-1", f.IdempotencyKey)
		}
		if f.CallID != "" || f.ReportTo != nil {
			t.Fatalf("未设置的帧头字段不应上线: call_id=%q report_to=%+v", f.CallID, f.ReportTo)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("对端未收到帧")
	}
}
