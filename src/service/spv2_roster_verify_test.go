package service

// 独立验收测试：名册窗口修复（提交 48b01c5 和 9f3a957）的 W1–W4 边界条件。
//
// W1 窗口边界：刚过窗口 → 立即报错；刚进窗口 → 有界等待。
// W2 异步刷新 + 限速：窗口外未命中触发拉取；拉取失败不影响本次返回；自愈在下一次。
// W3 启动/重连后重开窗口：启动时 window 开着；重连（通过 setRoster 模拟）重开窗口。
// W4 Schema 变化在「不重开窗口」的前提下仍传播：名册内容更新（名字/地址不变）仍落地。

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/spv2"
)

// ---------- W1：窗口边界 ----------

// TestRosterWindowBoundaryAfterWindowCloses：刚过窗口 → 立即报同一个错误。
func TestRosterWindowBoundaryAfterWindowCloses(t *testing.T) {
	caller := newPoolCaller(t, Config{RosterWaitTimeout: 100 * time.Millisecond})
	time.Sleep(150 * time.Millisecond) // 窗口已关闭

	start := time.Now()
	_, err := caller.Call(context.Background(), "never-there", "echo", "hi", "w1-boundary-after")
	elapsed := time.Since(start)
	if err == nil || !strings.Contains(err.Error(), "未知目标服务: never-there") {
		t.Fatalf("错误 = %v, want 未知目标服务: never-there", err)
	}
	if elapsed >= 100*time.Millisecond {
		t.Fatalf("等了 %v：刚过窗口应立即返回", elapsed)
	}
}

// TestRosterWindowBoundaryInsideWindow：刚进窗口 → 有界等待（目标不出现则等到上限）。
func TestRosterWindowBoundaryInsideWindow(t *testing.T) {
	caller := newPoolCaller(t, Config{RosterWaitTimeout: 200 * time.Millisecond})

	start := time.Now()
	_, err := caller.Call(context.Background(), "nowhere", "echo", "hi", "w1-boundary-inside")
	elapsed := time.Since(start)
	if err == nil || !strings.Contains(err.Error(), "未知目标服务: nowhere") {
		t.Fatalf("错误 = %v, want 未知目标服务: nowhere", err)
	}
	// 应等到接近上限（不低于 80%）
	if elapsed < 160*time.Millisecond {
		t.Fatalf("只等了 %v：刚启动应在窗口内有界等待（至多 %v）", elapsed, 200*time.Millisecond)
	}
}

// ---------- W2：异步刷新与限速 ----------

// TestRosterPullFailureDoesNotAffectReturn：窗口外未命中触发拉取，拉取失败不影响本次返回。
func TestRosterPullFailureDoesNotAffectReturn(t *testing.T) {
	caller := newPoolCaller(t, Config{RosterWaitTimeout: 50 * time.Millisecond})
	time.Sleep(100 * time.Millisecond) // 窗口关闭

	start := time.Now()
	_, err := caller.Call(context.Background(), "nope", "echo", "hi", "w2-pull-fail")
	elapsed := time.Since(start)
	if err == nil || !strings.Contains(err.Error(), "未知目标服务: nope") {
		t.Fatalf("错误 = %v, want 未知目标服务: nope", err)
	}
	// 立即返回（不是等拉取超时）
	if elapsed >= 50*time.Millisecond {
		t.Fatalf("等了 %v：即使拉取失败，窗口外也应立即返回", elapsed)
	}
}

// TestRosterSelfHealAfterRefresh：对端刚注册但广播丢失 → 拉取后下一次调用成功。
func TestRosterSelfHealAfterRefresh(t *testing.T) {
	peerURL, _ := startPoolPeer(t, "peer-selfheal", nil)
	center := startRosterStubCenter(t)
	caller := New(Config{
		Name: "caller-sh", Listen: "127.0.0.1:0", Center: center.URL(), SecretFile: "-",
		RosterWaitTimeout: 200 * time.Millisecond, HeartbeatInterval: time.Second,
	})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := caller.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(caller.Shutdown)
	time.Sleep(300 * time.Millisecond)

	// 中心名册加上对端（模拟它刚注册、广播还没到）
	center.addCard("peer-selfheal", peerURL)
	// 等拉取间隔过去 + 触发一次窗口外未命中
	time.Sleep(time.Second)
	_, err := caller.Call(context.Background(), "peer-selfheal", "echo", "hi", "w2-selfheal")
	if err != nil {
		// 窗口外 → 立即报错并异步拉取
		if !strings.Contains(err.Error(), "peer-selfheal") {
			t.Fatal(err)
		}
	}
	// 拉取的异步回执落地需要一点时间
	waitResolve(t, caller, "peer-selfheal")
	raw, err := caller.Call(context.Background(), "peer-selfheal", "echo", "hi", "w2-selfheal-ok")
	if err != nil {
		t.Fatalf("自愈后调用失败: %v", err)
	}
	var out string
	if err := protocol.DecodeRaw(raw, &out); err != nil || out != "echo:hi" {
		t.Fatalf("回复 = %q, err %v", out, err)
	}
}

// ---------- W3：重连后重开窗口 ----------

// TestRosterWindowReopensAfterReconnect：重连后收到注册回执（setRoster bump=true），窗口重开。
func TestRosterWindowReopensAfterReconnect(t *testing.T) {
	center := startRosterStubCenter(t)
	caller := New(Config{
		Name: "caller-rc", Listen: "127.0.0.1:0", Center: center.URL(), SecretFile: "-",
		RosterWaitTimeout: 300 * time.Millisecond, HeartbeatInterval: time.Second,
	})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := caller.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(caller.Shutdown)
	time.Sleep(400 * time.Millisecond) // 启动窗口关闭

	// 模拟重连后的注册回执：setRoster 的 bump=true 会推进窗口
	caller.setRoster(protocol.RosterPayload{Revision: 1})

	start := time.Now()
	_, err := caller.Call(context.Background(), "after-reconnect", "echo", "hi", "w3-reconnect")
	elapsed := time.Since(start)
	if err == nil || !strings.Contains(err.Error(), "未知目标服务: after-reconnect") {
		t.Fatalf("错误 = %v", err)
	}
	if elapsed < 200*time.Millisecond {
		t.Fatalf("只等了 %v：重连后 setRoster 应重开窗口", elapsed)
	}
}

// ---------- W4：Schema 变化传播 ----------

// TestRosterSchemaUpdatePropagatesWithoutReopeningWindow：名册内容（methods/Schema）变了
// 但名字和地址没变 → 名册落地、不重开窗口（applyRosterPull bump=false 仅内容变化才开窗口）。
// 本测试验证：即使 Schema 变化不推进窗口（bump=false 时名字/地址没变），名册仍然替换成功。
func TestRosterSchemaUpdatePropagatesWithoutReopeningWindow(t *testing.T) {
	center := startRosterStubCenter(t)
	caller := New(Config{
		Name: "caller-schema", Listen: "127.0.0.1:0", Center: center.URL(), SecretFile: "-",
		RosterWaitTimeout: 300 * time.Millisecond, HeartbeatInterval: time.Second,
	})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := caller.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(caller.Shutdown)

	// 先注册一个服务（有 Schema）
	originalCard := protocol.ServiceCard{
		Name: "schema-test", Addr: "ws://127.0.0.1:9999/spv2",
		Methods: []spv2.Method{
			{Name: "run", Tool: true, Input: map[string]any{"type": "object", "properties": map[string]any{"cmd": map[string]any{"type": "string"}}}},
		},
	}
	caller.setRoster(protocol.RosterPayload{Services: []protocol.ServiceCard{originalCard}, Revision: 1})
	time.Sleep(400 * time.Millisecond) // 窗口关闭

	// 该服务的方法变了（Schema 更新）但名字/地址相同 → 用 applyRosterPull 来模拟主动拉取落地
	updatedCard := protocol.ServiceCard{
		Name: "schema-test", Addr: "ws://127.0.0.1:9999/spv2",
		Methods: []spv2.Method{
			{Name: "run", Tool: true, Input: map[string]any{"type": "object", "properties": map[string]any{"cmd": map[string]any{"type": "string"}, "args": map[string]any{"type": "array"}}}},
			{Name: "status", Tool: true, Input: map[string]any{"type": "object"}},
		},
	}
	caller.applyRosterPull(protocol.RosterPayload{Services: []protocol.ServiceCard{updatedCard}, Revision: 2})

	// 验证名册已更新：Roster 应返回更新后的内容
	found := false
	for _, c := range caller.Roster() {
		if c.Name == "schema-test" {
			if len(c.Methods) != 2 {
				t.Fatalf("名册方法数 = %d, want 2（Schema 更新应落地）", len(c.Methods))
			}
			if c.Methods[1].Name != "status" {
				t.Fatalf("新增的方法 %q, want status", c.Methods[1].Name)
			}
			found = true
			break
		}
	}
	if !found {
		t.Fatal("schema-test 不在名册里")
	}
}