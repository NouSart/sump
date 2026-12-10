package service

// R-027 名册窗口的验收用例：名册是每进程一份的最终一致快照，注册回执先于 roster 广播，
// 窗口期内别的服务还看不到新服务。Call/CallWithRef 做有界等待，Resolve 保持非阻塞。

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/NouSart/sump/protocol"
)

// TestCallWaitsForRosterWindow：目标在窗口内出现在名册里 → 调用成功（R-027）。
func TestCallWaitsForRosterWindow(t *testing.T) {
	peerURL, _ := startPoolPeer(t, "peer", nil)
	caller := newPoolCaller(t, Config{RosterWaitTimeout: 1200 * time.Millisecond})

	done := make(chan struct{})
	go func() {
		defer close(done)
		time.Sleep(300 * time.Millisecond)
		callerRoster(caller, "peer", peerURL)
	}()

	start := time.Now()
	raw, err := caller.Call(context.Background(), "peer", "echo", "hi", "w-window")
	<-done
	if err != nil {
		t.Fatalf("名册窗口内的调用失败: %v", err)
	}
	var out string
	if err := protocol.DecodeRaw(raw, &out); err != nil || out != "echo:hi" {
		t.Fatalf("回复 = %q, err %v", out, err)
	}
	if elapsed := time.Since(start); elapsed < 250*time.Millisecond {
		t.Fatalf("调用只花了 %v：没有等名册出现（窗口没生效）", elapsed)
	} else if elapsed > 1200*time.Millisecond {
		t.Fatalf("调用等了 %v：超过配置的窗口上限", elapsed)
	}
}

// TestCallRosterWindowTimesOutWithSameError：始终不出现 → 在上限时间内回「未知目标服务」。
func TestCallRosterWindowTimesOutWithSameError(t *testing.T) {
	caller := newPoolCaller(t, Config{RosterWaitTimeout: 250 * time.Millisecond})
	start := time.Now()
	_, err := caller.Call(context.Background(), "ghost", "echo", "hi", "w-ghost")
	elapsed := time.Since(start)
	if err == nil || !strings.Contains(err.Error(), "未知目标服务: ghost") {
		t.Fatalf("错误 = %v, want 未知目标服务: ghost", err)
	}
	if elapsed < 200*time.Millisecond {
		t.Fatalf("只等了 %v：没等到配置的窗口上限就返回了", elapsed)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("等了 %v：超过窗口上限", elapsed)
	}
}

// TestResolveStaysNonBlocking：Resolve 自己不等待（有界等待只在调用侧）。
func TestResolveStaysNonBlocking(t *testing.T) {
	caller := newPoolCaller(t, Config{RosterWaitTimeout: time.Second})
	start := time.Now()
	if _, _, err := caller.Resolve("ghost"); err == nil {
		t.Fatal("Resolve 未知目标应报错")
	}
	if elapsed := time.Since(start); elapsed > 100*time.Millisecond {
		t.Fatalf("Resolve 花了 %v：它不该等待名册", elapsed)
	}
}
