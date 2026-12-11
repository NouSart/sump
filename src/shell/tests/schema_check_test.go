package tests

// 示范：名片里 run 的 input/output Schema 必须覆盖实现真正解码的载荷结构体。
// 这是 schemacheck 的用法样板；其余服务的同类测试留给 WP-1.2b。

import (
	"testing"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/service/schemacheck"
	"github.com/NouSart/sump/shell/server"
	"github.com/NouSart/sump/spv2"
)

func shellMethod(t *testing.T, methods []spv2.Method, name string) spv2.Method {
	t.Helper()
	for _, m := range methods {
		if m.Name == name {
			return m
		}
	}
	t.Fatalf("shell 名片里没有 method %q: %+v", name, methods)
	return spv2.Method{}
}

func TestRunToolSchemaMatchesPayload(t *testing.T) {
	sc := startStubCenter(t)
	_ = startShell(t, sc, server.Config{})

	sc.mu.Lock()
	card := sc.cards["shell"]
	sc.mu.Unlock()

	run := shellMethod(t, card.Methods, "run")
	if err := schemacheck.Check(protocol.ShellRunPayload{}, run.Input); err != nil {
		t.Fatalf("run.input 与实际载荷不符: %v", err)
	}
	if err := schemacheck.Check(protocol.ShellRunResult{}, run.Output); err != nil {
		t.Fatalf("run.output 与实际回执不符: %v", err)
	}
}
