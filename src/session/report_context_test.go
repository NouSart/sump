package session

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/session/store"
	"github.com/NouSart/sump/spv2"
)

// 只检查交给下一步的真实输入。入账成功并不保证上下文里配到了正确的工具消息。
func TestStepSeesReportResults(t *testing.T) {
	for _, tc := range []struct {
		name         string
		calls        int
		lateProgress bool
	}{
		{"one", 1, false},
		{"late_progress", 1, true},
		{"window", 6, false},
		{"many", 16, false},
		{"parallel", 64, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := startReconcileEnv(t)
			work := "reports-" + tc.name
			item := seedReconcileWork(t, env, work)
			if err := env.st.Renew(t.Context(), work, spv2.Lease{MaxToolCalls: tc.calls}); err != nil {
				t.Fatal(err)
			}
			open, err := reconcileStepOpen(t, env, work, "user", item)
			if err != nil {
				t.Fatal(err)
			}
			var calls []protocol.LLMToolCall
			for i := 0; i < tc.calls; i++ {
				calls = append(calls, protocol.LLMToolCall{ID: fmt.Sprintf("test-%d", i),
					Name: "timer__sleep", Arguments: "{}", Wake: store.CallWakeBatch})
			}
			out := reconcileStepCommitCalls(t, env, work, "user", item, open.ClaimID, calls)
			rp := &reportEnv{srv: env.srv, st: env.st, resumes: env.resumes}
			send := func(i int, p protocol.AsyncResultPayload) string {
				t.Helper()
				p.ItemID = fmt.Sprintf("remote-%d", i)
				got, err := doReport(t, rp, work, out.Calls[i].CallID, spv2.ServiceRef("timer"), p)
				if err != nil {
					t.Fatal(err)
				}
				return got.ItemID
			}
			for i := range calls {
				send(i, acceptedReport(fmt.Sprintf("a-%d", i), 1))
			}
			results := map[string]string{}
			var last string
			for i := len(calls) - 1; i >= 0; i-- {
				p := doneReport(fmt.Sprintf("d-%d", i), 2)
				p.Text = fmt.Sprintf("result-%d", i)
				last = send(i, p)
				results[out.Calls[i].CallID] = p.Text
			}
			if tc.lateProgress {
				last = send(0, progressReport("progress", 3))
			}
			next, err := reconcileStepOpen(t, env, work, "report", last)
			if err != nil || next.Context == nil {
				t.Fatalf("无法组装上下文: %v", err)
			}
			seen := 0
			if !hasMessage(next.Context.Messages, "user", "触发") {
				t.Error("当前的用户请求被工具补报挤出了上下文")
			}
			for _, m := range next.Context.Messages {
				if m.Role != "tool" {
					continue
				}
				if want, ok := results[m.ToolCallID]; !ok || want != m.Content {
					t.Fatalf("模型收到的工具内容=%q，期望 %q", m.Content, want)
				}
				seen++
				delete(results, m.ToolCallID)
			}
			if len(results) != 0 {
				t.Fatalf("模型仅收到 %d/%d 个结果", seen, tc.calls)
			}
			t.Logf("OBS mode=%s calls=%d model_results=%d", tc.name, tc.calls, seen)
		})
	}
}

func TestProgressCannotReplaceFinalInContext(t *testing.T) {
	ctx := context.Background()
	env := startReportEnv(t, "agent-r")
	const work = "context-progress"
	seedReportWork(t, env.st, work, "agent-r")
	id := seedV2CallWithWake(t, env.st, work, "timer", store.CallWakeEach)
	owner := spv2.ServiceRef("timer")
	for i, p := range []protocol.AsyncResultPayload{acceptedReport("a", 1), doneReport("b", 2), progressReport("c", 3)} {
		p.ItemID = "remote"
		if _, err := doReport(t, env, work, id, owner, p); err != nil {
			t.Fatal(err)
		}
		rows, err := env.st.RecentMessagesByWork(ctx, work, 12)
		if err != nil || len(rows) != i+1 {
			t.Fatalf("原始消息未保留: %d %v", len(rows), err)
		}
		_, _, results := recordsFromMessageRows(rows)
		if len(results) == 0 {
			t.Fatal("缺少工具记录")
		}
		got := results[len(results)-1].Content
		if i == 0 && !strings.Contains(got, "尚未收到最终结果") {
			t.Errorf("受理回执没有标记中间态: %s", got)
		}
		if i >= 1 && got != "命令完成" {
			t.Fatalf("完整结果被覆盖为 %q", got)
		}
	}
}
