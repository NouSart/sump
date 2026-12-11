package tests

// 设置中心名册的当前形态：session 与 experience 各自注册（不经任何门面代注册），
// 两者是彼此独立的进程，各有自己的名片。
//
// （门面 memory 曾也在名册里；该服务已整模块删除，这里只钉留下这两个服务。）

import (
	"testing"
	"time"
)

func TestMemoryDomainRegistryIncludesSessionAndExperience(t *testing.T) {
	sc := startStubCenter(t)
	sessURL, expURL := startSessionStack(t, sc.URL())

	// 注册是子进程启动后异步发生的：等到名册出现，避免用 sleep 猜时序。
	obs := dialSPV2(t, sc.URL())
	for _, name := range []string{"session", "experience"} {
		waitRosterHas(t, obs, name, 15*time.Second)
	}
	if sessURL == "" || expURL == "" {
		t.Fatalf("起栈应返回 session / experience 两个地址: %q %q", sessURL, expURL)
	}

	sc.mu.Lock()
	defer sc.mu.Unlock()
	for _, name := range []string{"session", "experience"} {
		card, ok := sc.cards[name]
		if !ok {
			t.Fatalf("名册应包含 %s（两服务各自注册）: %+v", name, sc.cards)
		}
		if card.Name != name {
			t.Fatalf("名册里 %s 的名片自报名 %q", name, card.Name)
		}
	}
}
