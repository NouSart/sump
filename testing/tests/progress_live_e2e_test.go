package tests

// 实况单一职责的端到端取证（第三步 M2 边界 3 / S2-4）：真进程起栈
// （settings-center + session/experience + shell + 假审批 + reasoner + 假 LLM），
// 门户替身声明 deliver + progress。异步命令执行完毕后：
//   - 门户实况流里**恰好一条**该命令的 tool_result（session 在终态补报入账后推；
//     accepted / approved 中间态不推，reasoner 不为异步结果推——不多不少）；
//   - tool_call 实况由 reasoner 在派发时推（至少一条，与 tool_result 不重叠）；
//   - 最终答复照常恰好一份（deliver 不受实况职责调整影响）。

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/spv2"
)

// liveProgress 是 progress 的线载荷（与入口名册 Schema 同形状；不 import 其它服务的包）。
type liveProgress struct {
	ConversationID string `msgpack:"conversation_id"`
	TaskID         string `msgpack:"task_id,omitempty"`
	Seq            int64  `msgpack:"seq"`
	Kind           string `msgpack:"kind"`
	Content        string `msgpack:"content"`
	Meta           string `msgpack:"meta,omitempty"`
	At             string `msgpack:"at,omitempty"`
}

// liveBoss 是声明 deliver + progress 的门户替身：交付进通道，实况按序留存。
type liveBoss struct {
	delivered chan string
	mu        sync.Mutex
	progress  []liveProgress
}

func (b *liveBoss) snapshot() []liveProgress {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]liveProgress(nil), b.progress...)
}

func startLiveBoss(t *testing.T, centerURL string) *liveBoss {
	t.Helper()
	b := &liveBoss{delivered: make(chan string, 8)}
	methods := []spv2.Method{stubDeliverMethod(), {Name: "progress", Shape: spv2.ShapeCall}}
	srv := newStubServer(t, "e2e-live-boss", "实况职责端到端门户替身", methods...)
	srv.Handle("deliver", func(_ context.Context, call *spv2.Call) error {
		var p struct {
			Text string `msgpack:"text"`
		}
		if err := call.Frame.DecodeBody(&p); err != nil {
			return call.ReplyError(spv2.CodeInvalidArgument, err.Error(), false, nil)
		}
		select {
		case b.delivered <- p.Text:
		default:
		}
		return call.Reply(map[string]any{"ok": true})
	})
	srv.Handle("progress", func(_ context.Context, call *spv2.Call) error {
		var p liveProgress
		if err := call.Frame.DecodeBody(&p); err != nil {
			return call.ReplyError(spv2.CodeInvalidArgument, err.Error(), false, nil)
		}
		b.mu.Lock()
		b.progress = append(b.progress, p)
		b.mu.Unlock()
		return call.Reply(map[string]any{"accepted": true})
	})
	h := serveStub(t, srv)
	m1Register(t, centerURL, "e2e-live-boss", wsURL(h), "实况职责端到端门户替身", methods)
	return b
}

// countToolResults 数实况里某 call 的 tool_result 条数（meta.call_id 归属）。
func countToolResults(ps []liveProgress, callID string) int {
	n := 0
	for _, p := range ps {
		if p.Kind != "tool_result" {
			continue
		}
		var meta map[string]any
		if json.Unmarshal([]byte(p.Meta), &meta) == nil && meta["call_id"] == callID {
			n++
		}
	}
	return n
}

func TestProgressLiveAsyncToolResultExactlyOnce(t *testing.T) {
	bash := m1Bash(t)
	centerURL := m1Center(t)
	dir := t.TempDir()
	dbFile := filepath.Join(dir, "memory.db")
	_, _ = startSessionStackAt(t, centerURL, dbFile, filepath.Join(dir, "experience.db"))
	m1Approval(t, centerURL)
	m1StartShell(t, centerURL, dir, bash)
	boss := startLiveBoss(t, centerURL)

	llm := m1StartLLM(t, "echo m2-live-ok")
	reasonerURL, _ := m1StartReasoner(t, centerURL, llm.URL())

	obs := dialSPV2(t, centerURL)
	waitRosterHas(t, obs, "reasoner", 60*time.Second)
	waitRosterHas(t, obs, "session", 10*time.Second)
	waitRosterHas(t, obs, "experience", 10*time.Second)
	waitRosterHas(t, obs, "shell", 10*time.Second)

	const work = "w-m2-live"
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	msg, err := spv2.NewCall(work, spv2.ServiceRef("e2e-live-boss"), spv2.ServiceRef("reasoner"), "message",
		protocol.MessagePayload{
			Text: "跑一条命令，验证实况职责", Conversation: "m2-live-conv",
			Sender: &protocol.Sender{Channel: "private", ID: "e2e-live-boss", Owner: true},
		})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := dialSPV2(t, reasonerURL).Call(ctx, msg); err != nil {
		t.Fatalf("message 未被受理: %v", err)
	}

	select {
	case text := <-boss.delivered:
		if text != "M1 最终答复" {
			t.Fatalf("交付文本不符: %q", text)
		}
	case <-time.After(60 * time.Second):
		t.Fatal("超时：门户未收到 deliver")
	}

	// 账本里该命令的调用与终态（实况归属以账本 call_id 为准）。
	db := openLedgerDB(t, dbFile)
	row := m1WaitCall(t, db, work, "done", 20*time.Second)

	// 等该命令的 tool_result 实况到达（session 经 Fire 后台推送，留足余量）。
	deadline := time.Now().Add(10 * time.Second)
	for countToolResults(boss.snapshot(), row.ID) == 0 && time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
	}
	ps := boss.snapshot()
	if n := countToolResults(ps, row.ID); n != 1 {
		t.Fatalf("异步命令完毕后该 call 的 tool_result 实况应恰好一条，实际 %d: %+v", n, ps)
	}
	// 全部实况里 tool_result 也只有这一条（没有别的 call 被误推）。
	total := 0
	toolCalls := 0
	for _, p := range ps {
		switch p.Kind {
		case "tool_result":
			total++
			if !strings.Contains(p.Content, "m2-live-ok") || !strings.Contains(p.Content, "命令执行完成") {
				t.Fatalf("tool_result 实况应带命令输出与完成文案: %+v", p)
			}
		case "tool_call":
			toolCalls++
		}
	}
	if total != 1 {
		t.Fatalf("门户实况流的 tool_result 总数应为 1（不多不少），实际 %d: %+v", total, ps)
	}
	if toolCalls == 0 {
		t.Fatalf("reasoner 应在派发时推过 tool_call 实况: %+v", ps)
	}

	// 观察窗口：不再有新的 tool_result（accepted/approved 不推、重放不推、reasoner 不重复推）。
	time.Sleep(500 * time.Millisecond)
	if n := countToolResults(boss.snapshot(), row.ID); n != 1 {
		t.Fatalf("观察窗口后 tool_result 仍应恰好一条，实际 %d", n)
	}
	select {
	case extra := <-boss.delivered:
		t.Fatalf("最终答复应恰好一份，多收到: %q", extra)
	default:
	}
}
