package tests

import (
	"bytes"
	"context"
	"encoding/json"
	"os/exec"
	"testing"
	"time"
)

func (r *traceRun) checkTraceExport(t *testing.T, calls, reports, results, sent int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	bin := buildService(t, "github.com/NouSart/sump/session/cmd/session")
	data, err := exec.CommandContext(ctx, bin, "trace", "-db", r.path, "-work", r.work).Output()
	if err != nil {
		t.Fatalf("会话离线追踪失败: %v", err)
	}
	if bytes.Contains(data, []byte(r.work)) || bytes.Contains(data, []byte("e2e-boss")) {
		t.Fatal("输出包含工作或入口原始标识")
	}
	var view struct {
		Work   string
		Status string
		Calls  []struct {
			ID, Result, Service, Method, Remote, Trigger string
			Index                                        *int `json:"call_index"`
		}
		Reports []struct {
			Call, Source, Message, Provenance, Remote string
			Final                                     bool
		}
		Deliveries []struct{ State, Trigger string }
		Triggers   []struct{ ID, State, Kind, Item string }
	}
	if err := json.Unmarshal(data, &view); err != nil {
		t.Fatal(err)
	}
	if view.Work != "W1" || len(view.Calls) != calls || len(view.Reports) != reports || len(view.Deliveries) != sent {
		t.Fatalf("快照计数不符: 调用 %d，补报 %d，交付 %d", len(view.Calls), len(view.Reports), len(view.Deliveries))
	}
	var linked int
	byIndex := make([]string, calls)
	seenIDs, seenHandles := map[string]bool{}, map[string]bool{}
	for _, c := range view.Calls {
		if c.Index == nil || *c.Index < 0 || *c.Index >= calls || byIndex[*c.Index] != "" ||
			c.ID == "" || seenIDs[c.ID] || c.Remote == "" || seenHandles[c.Remote] ||
			c.Trigger == "" || c.Trigger != view.Calls[0].Trigger {
			t.Fatal("批内序号、调用编号、受理句柄或触发来源不符")
		}
		byIndex[*c.Index] = c.ID
		seenIDs[c.ID], seenHandles[c.Remote] = true, true
	}
	finals := map[string]string{}
	for _, rp := range view.Reports {
		if rp.Provenance != "signed_verified" {
			t.Fatal("严格模式下的补报缺少已验签的来源记录")
		}
		matched := 0
		for _, c := range view.Calls {
			if c.ID != rp.Call {
				continue
			}
			matched++
			if c.Service != rp.Source || c.Remote == "" || c.Remote != rp.Remote || c.Method == "" || rp.Message == "" {
				t.Fatal("异步补报来源或受理句柄丢失")
			}
			if rp.Final {
				// 两个计时器按短、长的顺序完成，单项 MCP 只应有自己的终态。
				if linked >= calls || rp.Call != byIndex[calls-1-linked] {
					t.Fatal("终态与预定完成顺序不符")
				}
				if c.Result != rp.Message || finals[rp.Message] != "" {
					t.Fatal("补报未唯一关联到对应调用的结果")
				}
				finals[rp.Message] = c.ID
				linked++
			}
		}
		if matched != 1 {
			t.Fatalf("补报匹配到 %d 个调用", matched)
		}
	}
	if linked != results {
		t.Fatalf("关联终态数 %d，期望 %d", linked, results)
	}
	for _, dl := range view.Deliveries {
		matched := 0
		for _, trigger := range view.Triggers {
			if dl.Trigger == trigger.ID && trigger.Kind == "report" && trigger.State == "completed" && finals[trigger.Item] == byIndex[0] {
				matched++
			}
		}
		if dl.State != "sent" || view.Status != "done" || matched != 1 {
			t.Fatal("答复未关联到唯一的完成触发")
		}
	}
	t.Logf("OBS trace_calls=%d reports=%d results=%d sent=%d", calls, reports, results, sent)
}
