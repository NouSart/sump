package tests

import (
	"testing"
	"time"

	"github.com/NouSart/sump/spv2"
)

// HTTP 监听结束时，已升级但未注册的连接也必须能感知中心退出。
func TestShutdownDisconnectsCenterClients(t *testing.T) {
	center, url := newFastCenter(t, "connected")
	registered := registerRaw(t, url, "connected", 60000, "关停测试")
	idle := dialCenter(t, url)
	if err := center.Shutdown(); err != nil {
		t.Fatal(err)
	}
	for _, c := range []*spv2.Client{registered, idle} {
		select {
		case <-c.Done():
		case <-time.After(2 * time.Second):
			t.Fatal("设置中心已退出，但客户端没有收到断线信号")
		}
	}
}
