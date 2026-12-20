package tests

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/settings-center/server"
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

// 业务挂点已经收到 report，但还没回执。关停不能把它误报成功或重新执行。
func TestShutdownDuringReport(t *testing.T) {
	var seen atomic.Int32
	entered := make(chan struct{}, 2)
	release := make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	h := startCenterOpts(t, newLogger(), func(cfg *server.Config) {
		cfg.OnReport = func(_ string, _ protocol.ReportPayload) {
			seen.Add(1)
			entered <- struct{}{}
			<-release
		}
	}, "observer")
	c := registerRaw(t, centerURL(h), "observer", 60000, "在途上报")
	frame, err := spv2.NewCall(spv2.NewID(), spv2.ServiceRef("observer"), spv2.ServiceRef("settings-center"), "report", protocol.ReportPayload{Message: "事件"})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	res := make(chan error, 1)
	go func() { _, err := c.Call(ctx, frame); res <- err }()
	select {
	case <-entered:
	case err := <-res:
		t.Fatalf("挂点执行前已返回 %v", err)
	case <-ctx.Done():
		t.Fatal("没有收到上报")
	}
	var group sync.WaitGroup
	for range 4 {
		group.Go(func() {
			if err := h.Shutdown(); err != nil {
				t.Errorf("关闭中心: %v", err)
			}
		})
	}
	group.Wait()
	select {
	case err := <-res:
		if !errors.Is(err, spv2.ErrConnClosed) {
			t.Fatalf("未确认的上报得到 %v", err)
		}
	case <-ctx.Done():
		t.Fatal("上报仍未返回")
	}
	unblock()
	if seen.Load() != 1 {
		t.Fatalf("上报执行了 %d 次", seen.Load())
	}
}
