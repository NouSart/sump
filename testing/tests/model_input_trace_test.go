package tests

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/spv2"
)

func TestBatchAboveWorkLimit(t *testing.T) {
	maxTools := spv2.DefaultLease(time.Now()).MaxToolCalls
	n := maxTools + 1
	r := newTraceRun(t, "trace-batch-limit", traceTool)
	requests := r.traceClock(t, n)
	args := make([]string, n)
	for i := range args {
		args[i] = fmt.Sprintf(`{"ms":%d}`, i+1)
	}
	r.llm = startLedgerLLM(t, traceTool+"__sleep", args...)
	r.send(t)
	var text string
	select {
	case <-requests:
		t.Fatalf("模型要求 %d 次调用，工作额度只有 %d 次，仍收到派发", n, maxTools)
	case text = <-r.portal.delivered:
	case <-time.After(12 * time.Second):
		t.Fatal("入口未获知工具预算不足")
	}
	if !strings.Contains(text, "额度") {
		t.Fatal("入口收到的提示没有说明工具额度限制")
	}
	s4AssertNoMoreDeliver(t, r.portal, 300*time.Millisecond)
	var state, trigger string
	var remaining, opened int
	if err := r.db.QueryRow(`SELECT status,tools_left,
		(SELECT count(*) FROM calls WHERE work=?1),
		(SELECT state FROM trigger_states WHERE work=?1 AND trigger_kind='user')
		FROM works WHERE id=?1`, r.work).Scan(&state, &remaining, &opened, &trigger); err != nil {
		t.Fatal(err)
	}
	t.Logf("OBS requested=%d available=%d opened=%d dispatched=%d work=%s trigger=%s notices=%d",
		n, remaining, opened, len(requests), state, trigger, r.portal.calls())
	if state != spv2.WorkStalled || remaining != maxTools || opened != 0 || len(requests) != 0 ||
		trigger != "completed" || r.portal.calls() != 1 {
		t.Fatal("超预算应暂停工作、结束本次触发并通知一次，不开账、不扣减、不派发")
	}
}

// 观察真实 reasoner 发出的模型请求。检查用户输入与最后一次请求的工具配对，
// 不依赖测试账本来推断模型究竟收到了什么。
func TestParallelModelInput(t *testing.T) {
	parallelModelInput(t, newTraceRun(t, "trace-model-input", traceTool))
}

func TestParallelModelInputWithoutHistory(t *testing.T) {
	parallelModelInput(t, newTraceRunWithSettings(t, "trace-no-history", map[string]string{"context.history_limit": "0"}, traceTool))
}

func parallelModelInput(t *testing.T, r *traceRun) {
	t.Helper()
	const n = 16
	requests := r.traceClock(t, n)
	args := make([]string, n)
	for i := range args {
		args[i] = fmt.Sprintf(`{"ms":%d}`, i+1)
	}
	observed := make(chan []byte, 3)
	r.llm = observeLedgerLLM(t, func(req *http.Request) {
		raw, err := io.ReadAll(req.Body)
		if err != nil {
			t.Error(err)
			return
		}
		select {
		case observed <- raw:
		default:
			t.Error("超出预期的模型请求数")
		}
	}, traceTool+"__sleep", args...)
	r.send(t)
	ordered := make([]traceRequest, n)
	deadline := time.After(15 * time.Second)
	for i := range n {
		select {
		case req := <-requests:
			if req.work != r.work || req.ms < 1 || req.ms > n || ordered[req.ms-1].callID != "" {
				t.Fatalf("调用的参数或归属有误: %+v", req)
			}
			ordered[req.ms-1] = req
		case <-deadline:
			var total, remaining, opened int
			if err := r.db.QueryRow(`SELECT max_tools,tools_left,
				(SELECT count(*) FROM calls WHERE work=?1) FROM works WHERE id=?1`, r.work).Scan(&total, &remaining, &opened); err != nil {
				t.Fatal(err)
			}
			t.Fatalf("未收齐工具派发: 期望 %d, 实际 %d, 已开账 %d, 剩余租约 %d/%d", n, i, opened, remaining, total)
		}
	}
	c := r.h.DialAs(t, traceTool, r.session)
	for _, req := range ordered {
		r.report(t, c, req, "accepted", false)
	}
	for i := n - 1; i >= 0; i-- {
		r.reportText(t, c, ordered[i], "done", fmt.Sprintf("result-%d", i+1), false)
	}
	r.waitDelivered(t)
	r.checkDelivery(t)
	if len(observed) != 2 {
		t.Fatalf("模型收到 %d 次请求", len(observed))
	}
	first := <-observed
	raw := <-observed
	// 入口发送者标识随用户消息一起保存。两次请求都应完整保留，且只出现一次。
	sender := &protocol.Sender{Channel: "private", ID: "e2e-boss", Owner: true}
	want := sender.Label() + " " + tracePrompt
	for i, body := range [][]byte{first, raw} {
		var req struct {
			Messages []struct {
				Role    string
				Content any
			}
		}
		if err := json.Unmarshal(body, &req); err != nil {
			t.Fatal(err)
		}
		questions := 0
		for _, m := range req.Messages {
			if m.Role == "user" && m.Content == want {
				questions++
			}
		}
		if questions != 1 {
			t.Errorf("第 %d 次模型请求里原始问题出现 %d 次", i+1, questions)
		}
	}
	var payload struct {
		Messages []struct {
			Role    string
			Content any
			ID      string `json:"tool_call_id"`
			Tools   []struct {
				ID       string
				Function struct{ Name, Arguments string }
			} `json:"tool_calls"`
		}
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		t.Fatal(err)
	}
	byID := map[string]string{}
	seen := map[string]string{}
	for _, m := range payload.Messages {
		for _, call := range m.Tools {
			if call.ID == "" || call.Function.Name != traceTool+"__sleep" || byID[call.ID] != "" {
				t.Fatal("模型输入中的调用信息不完整或重复")
			}
			byID[call.ID] = call.Function.Arguments
		}
		if m.Role == "tool" {
			content, ok := m.Content.(string)
			if !ok || content == "" || byID[m.ID] == "" || seen[m.ID] != "" {
				t.Fatal("模型收到的结果未能唯一对应原调用")
			}
			seen[m.ID] = content
		}
	}
	t.Logf("OBS sent=%d model_calls=%d model_results=%d bytes=%d deliveries=%d", n, len(byID), len(seen), len(raw), r.portal.calls())
	if len(seen) != n || len(byID) != n {
		t.Fatalf("模型只收到 %d/%d 个结果", len(seen), n)
	}
	for i, req := range ordered {
		if byID[req.callID] != args[i] || seen[req.callID] != fmt.Sprintf("result-%d", i+1) {
			t.Fatalf("第 %d 项未能用原调用编号找回对应参数", i+1)
		}
	}
}
