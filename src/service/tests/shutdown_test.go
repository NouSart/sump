package tests

import (
	"context"
	"testing"
	"time"

	"github.com/NouSart/sump/service"
	"github.com/NouSart/sump/spv2"
)

func TestShutdownDisconnectsInboundCalls(t *testing.T) {
	sc := startStubCenter(t)
	s := service.New(service.Config{Name: "incoming", Listen: "127.0.0.1:0", Center: sc.URL(), SecretFile: "-"})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := s.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Shutdown)
	client := dialAsProbe(t, sc, s, "probe")
	if _, err := client.Hello(ctx, spv2.ServiceRef("probe"), spv2.ServiceRef("incoming")); err != nil {
		t.Fatal(err)
	}
	s.Shutdown()
	select {
	case <-client.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("服务已停止，但对端仍持有可用的入站连接")
	}
}
