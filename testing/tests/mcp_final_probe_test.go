package tests

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// 临时目录、真实 MCP 和 session、进程内模型及外部工具替身，网络只用回环地址。
func startTraceImport(t *testing.T, r *traceRun, timeout string) *atomic.Int32 {
	t.Helper()
	remote := mcp.NewServer(&mcp.Implementation{Name: "trace-lookup", Version: "1"}, &mcp.ServerOptions{
		SupportedProtocolVersions: []string{mcpTestVersion},
	})
	var invoked atomic.Int32
	var input, output any
	if err := json.Unmarshal([]byte(mcpTestInput), &input); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(mcpTestOutput), &output); err != nil {
		t.Fatal(err)
	}
	remote.AddTool(&mcp.Tool{Name: "lookup", InputSchema: input, OutputSchema: output},
		func(ctx context.Context, _ *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			invoked.Add(1)
			if timeout != "" {
				// 下游已收到调用，但执行时间超过桥接端的本地观察期限。
				select {
				case <-ctx.Done():
				case <-time.After(10 * time.Second):
				}
			}
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "ok"}}, StructuredContent: map[string]any{"value": "ok"}}, nil
		})
	external := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return remote },
		&mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true, PropagateRequestCancellation: true}))
	t.Cleanup(external.Close)
	dir := t.TempDir()
	policy := fmt.Sprintf(`{"exports":[],"remotes":[{"id":"catalog","url":%q}],"imports":[{"action":"async_lookup","remote":"catalog","tool":"lookup","async":true,"input_schema":%s,"output_schema":%s}]}`, external.URL+"/mcp", mcpTestInput, mcpTestOutput)
	path := filepath.Join(dir, "mcp.json")
	if err := os.WriteFile(path, []byte(policy), 0600); err != nil {
		t.Fatal(err)
	}
	bridge := buildServiceNamed(t, "github.com/NouSart/sump/mcp", "sump-mcp")
	addr := func() string { return fmt.Sprintf("127.0.0.1:%d", freePort(t)) }
	args := append(r.h.Args("mcp"), "-addr", addr(), "-center", r.center, "-config", path,
		"-http-addr", addr(), "-secret-file", filepath.Join(dir, "secret.json"))
	if timeout != "" {
		args = append(args, "-async-timeout", timeout)
	}
	startProc(t, bridge, args...)
	r.h.WaitRosterHas(t, "mcp", 20*time.Second)
	return &invoked
}

func TestMCPFinalLedgerProbe(t *testing.T) {
	r := newTraceRun(t, "trace-mcp-success", "mcp")
	invoked := startTraceImport(t, r, "")
	r.llm = startLedgerLLM(t, "mcp__async_lookup", `{"query":"synthetic"}`)
	r.send(t)
	var call, handle, owner, phase, exec, observe, result, item, workStatus, report, at string
	var seq int
	for deadline := time.Now().Add(15 * time.Second); ; {
		err := r.db.QueryRow(`SELECT c.id,c.remote_item_id,json_extract(m.meta,'$.phase'),rr.phase,c.exec_state,c.observe_state,c.result_ref,rr.item_id,w.status,rr.report_id,rr.report_seq,rr.created_at
             FROM calls c JOIN works w ON w.id=c.work
             JOIN report_receipts rr ON c.work=rr.work AND rr.call_id=c.id AND rr.source_service=c.service
             JOIN messages m ON m.work_id=c.work AND m.id=CAST(rr.item_id AS INTEGER)
             WHERE c.work=? AND c.service='mcp' AND c.action='async_lookup' AND c.wake='batch' AND rr.final=1`, r.work).
			Scan(&call, &handle, &owner, &phase, &exec, &observe, &result, &item, &workStatus, &report, &seq, &at)
		if err == nil {
			break
		}
		if err != sql.ErrNoRows || time.Now().After(deadline) {
			t.Fatalf("调用次数=%d，等待 MCP 最终补报入账失败: %v", invoked.Load(), err)
		}
		time.Sleep(30 * time.Millisecond)
	}
	if invoked.Load() != 1 {
		t.Fatalf("远端执行次数=%d", invoked.Load())
	}
	r.count(t, `SELECT COUNT(*) FROM report_receipts WHERE work=? AND phase='accepted' AND final=0 AND report_seq=1`, 1)
	t.Logf("TRACE work=%s event=mcp_final call_id=%s remote_item_id=%s report_id=%s report_seq=%d source_phase=%s phase=%s final=true message_id=%s exec_state=%s observe_state=%s work_status=%s at=%s",
		r.work, call, handle, report, seq, owner, phase, item, exec, observe, workStatus, at)
	if owner != "completed" || phase != "done" {
		for i := 0; i < 2; i++ {
			if i == 1 {
				time.Sleep(36 * time.Second)
			}
			var state, ex, ob, ref string
			var wakes, deliveries int
			err := r.db.QueryRow(`SELECT w.status,c.exec_state,c.observe_state,c.result_ref,
                (SELECT COUNT(*) FROM trigger_states t WHERE t.work=w.id AND t.trigger_kind='report'),
                (SELECT COUNT(*) FROM deliveries d WHERE d.work=w.id)
                FROM calls c JOIN works w ON w.id=c.work WHERE c.work=?`, r.work).
				Scan(&state, &ex, &ob, &ref, &wakes, &deliveries)
			if err != nil {
				t.Fatal(err)
			}
			t.Logf("TRACE work=%s event=reconcile_checkpoint interval=%d work_status=%s exec_state=%s observe_state=%s result_linked=%v report_triggers=%d deliveries=%d model_calls=%d tool_calls=%d",
				r.work, i, state, ex, ob, ref == item, wakes, deliveries, r.llm.calls.Load(), invoked.Load())
		}
	}
	if owner != "completed" || phase != "done" || exec != "done" || observe != "closed" || result != item {
		t.Fatalf("远端成功且已写终态消息，但本地调用仍未完成: phase=%s exec=%s observe=%s result_ref=%q item_id=%s", phase, exec, observe, result, item)
	}
	r.waitDelivered(t)
	r.checkDelivery(t)
	r.checkTraceExport(t, 1, 2, 1, 1)
	r.count(t, `SELECT COUNT(*) FROM report_receipts WHERE work=? AND provenance='signed_verified'`, 2)
}

// 外部工具只收到一次请求。模型必须收到“未知”的原始阶段和本地提醒。
// 模型完成回答与远端工具执行完成是两件独立的事。
func TestMCPObservationTimeout(t *testing.T) {
	r := newTraceRunWithSettings(t, "trace-mcp-unknown", map[string]string{
		"call.exec_timeout_ms": "37000", "reconcile.interval_ms": "300",
	}, "mcp")
	invoked := startTraceImport(t, r, "1500ms")
	var observed atomic.Int32
	r.llm = observeLedgerLLM(t, func(req *http.Request) {
		var body struct {
			Messages []struct {
				Role    string
				Content any
				ToolID  string `json:"tool_call_id"`
			}
		}
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
			t.Error(err)
			return
		}
		for _, m := range body.Messages {
			if m.Role == "tool" && m.ToolID != "" {
				content := fmt.Sprint(m.Content)
				if !strings.Contains(content, "outcome_unknown") || !strings.Contains(content, "请勿自动重试") {
					t.Error("模型请求无法区分未知与执行失败")
				}
				observed.Add(1)
			}
		}
	}, "mcp__async_lookup", `{"query":"synthetic"}`)
	r.send(t)
	start := time.Now()
	r.waitDelivered(t)
	elapsed := time.Since(start)
	s4AssertNoMoreDeliver(t, r.portal, 500*time.Millisecond)
	r.checkDelivery(t)
	r.checkTraceExport(t, 1, 2, 1, 1)
	r.count(t, `SELECT COUNT(*) FROM report_receipts WHERE work=? AND provenance='signed_verified'`, 2)
	r.count(t, `SELECT COUNT(*) FROM calls c JOIN report_receipts r
		ON r.work=c.work AND r.call_id=c.id AND r.item_id=c.result_ref
		WHERE c.work=? AND c.exec_state='unknown' AND c.observe_state='closed'
		AND c.remote_may_continue=1 AND r.phase='outcome_unknown' AND r.final=1`, 1)
	if invoked.Load() != 1 || observed.Load() != 1 {
		t.Fatalf("下游执行 %d 次，模型收到 %d 项结果", invoked.Load(), observed.Load())
	}
	t.Logf("OBS scenario=mcp_unknown elapsed_ms=%d exec=unknown observe=closed work=done phase=outcome_unknown linked=1 receipts=2 triggers=1 deliveries=1 remote_may_continue=1 invocations=%d model=%d", elapsed.Milliseconds(), invoked.Load(), r.llm.calls.Load())
}
