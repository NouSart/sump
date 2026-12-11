package service

// R-027 名册窗口的验收用例：名册是每进程一份的最终一致快照，注册回执先于 roster 广播，
// 窗口期内别的服务还看不到新服务。Call/CallWithRef 只在「名册刚加载/刚变化」的时间窗内
// 做有界等待；窗口外立刻回同一个错误，并异步拉一次名册。Resolve 保持非阻塞。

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

// TestCallStartupCountsAsWindow：刚启动（名册刚载入，哪怕是空的）算窗口内 → 有界等待。
func TestCallStartupCountsAsWindow(t *testing.T) {
	caller := newPoolCaller(t, Config{RosterWaitTimeout: 250 * time.Millisecond})
	start := time.Now()
	_, err := caller.Call(context.Background(), "ghost", "echo", "hi", "w-ghost-startup")
	elapsed := time.Since(start)
	if err == nil || !strings.Contains(err.Error(), "未知目标服务: ghost") {
		t.Fatalf("错误 = %v, want 未知目标服务: ghost", err)
	}
	if elapsed < 200*time.Millisecond {
		t.Fatalf("只等了 %v：刚启动应视为窗口内，要等满窗口", elapsed)
	}
}

// TestCallRosterWindowTimesOutWithSameError：窗口内始终不出现 → 在上限时间内回「未知目标服务」。
func TestCallRosterWindowTimesOutWithSameError(t *testing.T) {
	// 刚创建 = 窗口内；目标在窗口内始终不出现。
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

// TestCallUnknownOutsideWindowFailsImmediately：名册长时间没变、目标不存在 → 立即回同一个错误，
// 不再为每次调用白等一个窗口（连接池工作包引入的回归）。
func TestCallUnknownOutsideWindowFailsImmediately(t *testing.T) {
	caller := newPoolCaller(t, Config{RosterWaitTimeout: 800 * time.Millisecond})
	time.Sleep(900 * time.Millisecond) // 启动窗口过去，此后名册一直没变

	start := time.Now()
	_, err := caller.Call(context.Background(), "ghost", "echo", "hi", "w-ghost-outside")
	elapsed := time.Since(start)
	if err == nil || !strings.Contains(err.Error(), "未知目标服务: ghost") {
		t.Fatalf("错误 = %v, want 未知目标服务: ghost", err)
	}
	if elapsed >= 200*time.Millisecond {
		t.Fatalf("等了 %v：窗口外应立即返回「未知目标服务」，而不是等满 %v", elapsed, 800*time.Millisecond)
	}
}

// TestCallWindowReopensAfterRosterBroadcast：名册一变（广播到达）窗口重新打开 → 新的未命中又有界等待。
func TestCallWindowReopensAfterRosterBroadcast(t *testing.T) {
	peerURL, _ := startPoolPeer(t, "peer-reopen", nil)
	caller := newPoolCaller(t, Config{RosterWaitTimeout: 400 * time.Millisecond})
	time.Sleep(500 * time.Millisecond) // 启动窗口过去

	// 相当于收到一次 roster 广播：名册变了，窗口从此刻重新起算。
	callerRoster(caller, "peer-reopen", peerURL)

	start := time.Now()
	_, err := caller.Call(context.Background(), "ghost", "echo", "hi", "w-ghost-reopen")
	elapsed := time.Since(start)
	if err == nil || !strings.Contains(err.Error(), "未知目标服务: ghost") {
		t.Fatalf("错误 = %v, want 未知目标服务: ghost", err)
	}
	if elapsed < 300*time.Millisecond {
		t.Fatalf("只等了 %v：名册刚变化后应重新进入窗口（上限 %v）", elapsed, 400*time.Millisecond)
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
