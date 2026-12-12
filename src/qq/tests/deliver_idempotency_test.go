package tests

// qq.deliver 的幂等重放（M2 边界 2：交付端到端精确一次）：
//   - 名片声明 idempotent:true + 保留时长（与 reasoner 侧交付重发窗口匹配，1 小时）；
//   - 同一 idempotency_key（= deliver_id）的两次 deliver：QQ 侧 send_msg 只发生一次，
//     第二次由骨架重放原回执（回执体逐字节相同）；
//   - 不同键的两次 deliver 各自生效（负向对照：去重不是把 deliver 整个关掉）。
//
// 假端点是本地 stubNapCat / stubCenter，不碰外网。

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/spv2"
)

// deliverWithKey 向 qq 发一次带幂等键的原生 deliver，返回成功与否与回执体原始字节。
func deliverWithKey(t *testing.T, qqURL, text, key string) (bool, []byte) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, err := spv2.Dial(ctx, qqURL)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	call, err := spv2.NewCall("trace-deliver", spv2.AgentRef("reasoner").WithAuthority(spv2.AuthorityRuntime), spv2.ServiceRef("qq"), "deliver",
		protocol.DeliverPayload{Text: text, ConversationID: "qq:private:2271917353"})
	if err != nil {
		t.Fatal(err)
	}
	call.IdempotencyKey = key
	resp, err := c.Call(ctx, call)
	if err != nil {
		t.Fatalf("deliver（键 %q）被拒: %v", key, err)
	}
	return true, append([]byte(nil), resp.Body...)
}

// sendMsgCount 数 stubNapCat 收到的 send_msg 动作条数。
func sendMsgCount(nc *stubNapCat) int {
	nc.mu.Lock()
	defer nc.mu.Unlock()
	n := 0
	for _, m := range nc.sent {
		if a, _ := m["action"].(string); a == "send_msg" {
			n++
		}
	}
	return n
}

// TestDeliverIdempotentReplay 同一幂等键两次 deliver：QQ 只收到一条消息，两次回执相同；
// 换一个键再 deliver 各自生效。
func TestDeliverIdempotentReplay(t *testing.T) {
	sc := startStubCenter(t)
	nc := startStubNapCat(t)
	qq := startQQ(t, sc, nc, "2271917353")
	nc.waitConn(t, 5*time.Second)

	// 名片声明：deliver 必须声明幂等与保留时长（骨架据此启用重放）。
	var m spv2.Method
	found := false
	for _, mm := range qqCard(t, sc).Methods {
		if mm.Name == "deliver" {
			m, found = mm, true
		}
	}
	if !found {
		t.Fatal("名册名片缺少 deliver")
	}
	if !m.Idempotent || m.IdempotencyTTLMS != time.Hour.Milliseconds() {
		t.Fatalf("deliver 应声明 idempotent:true 且保留 1 小时: idempotent=%v ttl_ms=%d", m.Idempotent, m.IdempotencyTTLMS)
	}

	ok1, body1 := deliverWithKey(t, qq.WsURL(), "最终答复", "dlv-same")
	if !ok1 {
		t.Fatal("第一次 deliver 应成功")
	}
	nc.waitAction(t, "send_msg", 5*time.Second)

	ok2, body2 := deliverWithKey(t, qq.WsURL(), "最终答复", "dlv-same")
	if !ok2 {
		t.Fatal("同键重放应返回原成功回执，而不是报错")
	}
	if !bytes.Equal(body1, body2) {
		t.Fatalf("同键两次 deliver 的回执应相同: %x vs %x", body1, body2)
	}
	// 给「重复执行」留出可观察窗口：若处理器被再次执行，send_msg 会在这里冒出来。
	time.Sleep(300 * time.Millisecond)
	if n := sendMsgCount(nc); n != 1 {
		t.Fatalf("同键两次 deliver，QQ 侧 send_msg 应只发生一次，实际 %d 次", n)
	}

	// 不同键：各自生效（第二条消息真的发出去）。
	ok3, _ := deliverWithKey(t, qq.WsURL(), "另一份答复", "dlv-other")
	if !ok3 {
		t.Fatal("不同键的 deliver 应各自生效")
	}
	deadline := time.Now().Add(5 * time.Second)
	for sendMsgCount(nc) < 2 && time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
	}
	if n := sendMsgCount(nc); n != 2 {
		t.Fatalf("不同键的两次 deliver 应各发一条 QQ 消息，实际 %d 条", n)
	}
}
