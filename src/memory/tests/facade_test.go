// 门面是过渡期组件，将在清理阶段随门面一起删除。
package tests

// 门面集成：真 session + 真 experience + 门面，全部走 SPv2。
// 只验证门面自己的责任：卡片/设置聚合、路由、context 拼装。
//
// 本测试文件随门面共存亡：门面在后续清理阶段删除时，这些测试一并删除。
//
// session / experience 通过 go build 编译子进程后经网络驱动（不 import 它们的包）。
// 提供一个 stub 设置中心让 session / experience 能正常启动注册。
// 门面进程内启动（import memory/facade，同一模块），确保 Settings() 等进程内方法可用。
// 需要直接操作 session 数据库的断言，用 modernc.org/sqlite 以 SQL 读取。

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"log"
	"net"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/NouSart/sump/memory/facade"
	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/spv2"
	_ "modernc.org/sqlite"
)

// ---------- 基础设施：编译与启动辅助 ----------

var (
	portMu    sync.Mutex
	portTaken = map[int]bool{}
)

func repoRoot(t *testing.T) string {
	t.Helper()
	abs, err := filepath.Abs("../../..")
	if err != nil {
		t.Fatal(err)
	}
	return abs
}

func spv2URL(port int) string {
	return fmt.Sprintf("ws://127.0.0.1:%d/spv2", port)
}

func freePort() int {
	portMu.Lock()
	defer portMu.Unlock()
	for attempt := 0; attempt < 100; attempt++ {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			panic(err)
		}
		port := ln.Addr().(*net.TCPAddr).Port
		_ = ln.Close()
		if !portTaken[port] {
			portTaken[port] = true
			return port
		}
	}
	panic("连续 100 次都拿到已发过的端口")
}

func buildService(t *testing.T, pkg string) string {
	t.Helper()
	root := repoRoot(t)
	name := filepath.Base(pkg)
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	bin := filepath.Join(t.TempDir(), name)
	cmd := exec.Command("go", "build", "-o", bin, pkg)
	cmd.Dir = root
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("构建 %s 失败: %v\n%s", pkg, err, out)
	}
	return bin
}

func startProc(t *testing.T, bin string, args ...string) *exec.Cmd {
	t.Helper()
	cmd := exec.Command(bin, args...)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stdout
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_, _ = cmd.Process.Wait()
	})
	return cmd
}

func waitWSReady(t *testing.T, url string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		c, err := spv2.Dial(context.Background(), url)
		if err == nil {
			_ = c.Close()
			return
		}
		time.Sleep(200 * time.Millisecond)
	}
	t.Fatalf("等待 %s 就绪超时", url)
}

// nativeCall 向门面发一次原生调用并等回执（短连接）。
func nativeCall(t *testing.T, targetURL, work, from, method string, in, out any) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	conn, err := spv2.Dial(ctx, targetURL)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	call, err := spv2.NewCall(work, spv2.ServiceRef(from), spv2.ServiceRef("memory"), method, in)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := conn.Call(ctx, call)
	if err != nil {
		return err
	}
	if out != nil {
		return resp.DecodeBody(out)
	}
	return nil
}

// ---------- stub 设置中心 ----------

type stubCenter struct {
	srv   *spv2.Server
	http  *httptest.Server
	mu    sync.Mutex
	cards map[string]protocol.ServiceCard
}

func startStubCenter(t *testing.T) *stubCenter {
	t.Helper()
	sc := &stubCenter{cards: map[string]protocol.ServiceCard{}}
	srv, err := spv2.NewServer(spv2.Card{
		Protocol: spv2.ProtocolVersion, Name: "settings-center", Actor: spv2.ServiceRef("settings-center"),
		Version: "stub/1", Methods: []spv2.Method{
			{Name: "register", Shape: spv2.ShapeCall},
			{Name: "heartbeat", Shape: spv2.ShapeEvent},
			{Name: "roster", Shape: spv2.ShapeCall},
		},
		Limits: spv2.Limits{MaxBody: 1 << 20},
	})
	if err != nil {
		t.Fatal(err)
	}
	sc.srv = srv
	srv.Handle("register", sc.handleRegister)
	srv.Handle("heartbeat", func(_ context.Context, _ *spv2.Call) error { return nil })
	srv.Handle("roster", sc.handleRoster)
	sc.http = httptest.NewServer(srv.Handler())
	t.Cleanup(sc.http.Close)
	return sc
}

func (sc *stubCenter) URL() string {
	return "ws" + strings.TrimPrefix(sc.http.URL, "http") + "/spv2"
}

func (sc *stubCenter) handleRegister(_ context.Context, call *spv2.Call) error {
	var reg protocol.RegisterPayload
	if err := call.Frame.DecodeBody(&reg); err != nil {
		return call.ReplyError(spv2.CodeInvalidArgument, err.Error(), false, nil)
	}
	sc.mu.Lock()
	sc.cards[reg.Name] = reg.Card()
	cards := sc.snapshotLocked()
	sc.mu.Unlock()
	return call.Reply(protocol.RosterPayload{Services: cards, Revision: 1})
}

func (sc *stubCenter) handleRoster(_ context.Context, call *spv2.Call) error {
	sc.mu.Lock()
	cards := sc.snapshotLocked()
	sc.mu.Unlock()
	return call.Reply(protocol.RosterPayload{Services: cards, Revision: 1})
}

func (sc *stubCenter) snapshotLocked() []protocol.ServiceCard {
	names := make([]string, 0, len(sc.cards))
	for n := range sc.cards {
		names = append(names, n)
	}
	sort.Strings(names)
	cards := make([]protocol.ServiceCard, 0, len(names)+1)
	cards = append(cards, protocol.ServiceCard{Name: "stub-center", Addr: sc.URL(), Description: "设置中心测试替身"})
	for _, n := range names {
		cards = append(cards, sc.cards[n])
	}
	return cards
}

// ---------- 起栈 ----------

// facadeStack 是门面测试栈：门面进程内启动，session/experience 子进程（连 stub 中心）。
type facadeStack struct {
	Facade        *facade.Server
	facadeURL     string
	sessionURL    string
	experienceURL string
	dbFile        string // session 的 db 路径，供 SQL 直接读
}

func startFacadeStack(t *testing.T) *facadeStack {
	t.Helper()
	dir := t.TempDir()

	// 1. stub 设置中心
	center := startStubCenter(t)
	centerURL := center.URL()

	sessBin := buildService(t, "github.com/NouSart/sump/session/cmd/session")
	expBin := buildService(t, "github.com/NouSart/sump/experience/cmd/experience")

	sessPort := freePort()
	expPort := freePort()
	memPort := freePort()
	sessionURL := spv2URL(sessPort)
	experienceURL := spv2URL(expPort)
	facadeURL := spv2URL(memPort)
	dbFile := filepath.Join(dir, "memory.db")
	sharedFile := filepath.Join(dir, "experience.db")

	// 2. 起 session 子进程（连 stub 中心）
	startProc(t, sessBin,
		"-name", "session",
		"-addr", fmt.Sprintf("127.0.0.1:%d", sessPort),
		"-center", centerURL,
		"-db", dbFile,
		"-history", "12",
	)
	waitWSReady(t, sessionURL, 60*time.Second)

	// 3. 起 experience 子进程（连 stub 中心）
	startProc(t, expBin,
		"-name", "experience",
		"-addr", fmt.Sprintf("127.0.0.1:%d", expPort),
		"-center", centerURL,
		"-db", dbFile,
		"-shared-db", sharedFile,
	)
	waitWSReady(t, experienceURL, 60*time.Second)

	// 4. 等两服务注册进名册
	waitRosterHas(t, centerURL, "session", 30*time.Second)
	waitRosterHas(t, centerURL, "experience", 30*time.Second)

	// 5. 进程内启动门面（standalone，静态 peers）
	f := facade.New(facade.Config{
		Name:       "memory",
		Listen:     fmt.Sprintf("127.0.0.1:%d", memPort),
		Standalone: true,
		Peers:      map[string]string{"session": sessionURL, "experience": experienceURL},
		Logger:     log.New(io.Discard, "", 0),
	}, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := f.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(f.Shutdown)

	return &facadeStack{
		Facade:        f,
		facadeURL:     facadeURL,
		sessionURL:    sessionURL,
		experienceURL: experienceURL,
		dbFile:        dbFile,
	}
}

// waitRosterHas 轮询拉取名册，直到包含指定服务。
func waitRosterHas(t *testing.T, centerURL, name string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		conn, err := spv2.Dial(ctx, centerURL)
		if err != nil {
			cancel()
			time.Sleep(300 * time.Millisecond)
			continue
		}
		call, err := spv2.NewCall("roster-check", spv2.ServiceRef("test"), spv2.ServiceRef("settings-center"), "roster", nil)
		if err != nil {
			conn.Close()
			cancel()
			time.Sleep(300 * time.Millisecond)
			continue
		}
		resp, err := conn.Call(ctx, call)
		conn.Close()
		cancel()
		if err != nil {
			time.Sleep(300 * time.Millisecond)
			continue
		}
		var r protocol.RosterPayload
		if err := protocol.DecodeRaw(resp.Body, &r); err != nil {
			time.Sleep(300 * time.Millisecond)
			continue
		}
		for _, s := range r.Services {
			if s.Name == name {
				return
			}
		}
		time.Sleep(300 * time.Millisecond)
	}
	// 最后检查：打名册看看实际有什么。
	t.Fatalf("等待名册包含 %s 超时", name)
}

// ---------- 测试用例 ----------

func TestFacadeContextRoutesAndSettings(t *testing.T) {
	fs := startFacadeStack(t)

	opened := openWorkNet(t, fs.facadeURL, "reasoner", "w1", "c1", "上下文任务")
	prev := storeEntryNet(t, fs.facadeURL, "reasoner", "w1", "c1", opened.TaskID, "user", "上一轮", "reasoner:prev")
	if err := nativeCall(t, fs.facadeURL, "w1", "reasoner", "remember",
		map[string]any{"kind": "偏好", "content": "用户喜欢简洁", "priority": 1}, nil); err != nil {
		t.Fatal(err)
	}
	got := getContextNet(t, fs.facadeURL, "reasoner", "w1",
		protocol.Trigger{Kind: "user", Item: prev.ItemID})
	if got.Task.ID == "" || got.Work.ID != "w1" {
		t.Fatalf("context 应带 task/work: %+v", got)
	}
	joined := ""
	for _, m := range got.Messages {
		joined += m.Content + "\n"
	}
	if !strings.Contains(joined, "上一轮") || !strings.Contains(joined, "用户喜欢简洁") {
		t.Fatalf("基座历史与记忆块都应出现在消息链里: %+v", got.Messages)
	}
	if !hasMemoryPrefix(got.Messages) {
		t.Fatalf("experience 注入缺失【记忆】块: %+v", got.Messages)
	}

	// settings 断言：进程内直接调用 Facade.Settings()（与原文一致）。
	keys := []string{}
	for _, s := range fs.Facade.Settings() {
		keys = append(keys, s.Key)
	}
	want := []string{"context.history_limit", "context.core_limit", "context.core_max_chars",
		"context.rel_limit", "context.rel_max_chars", "context.embedding",
		"share.sessions_limit", "share.digest_chars", "db", "shared_db", "name", "addr", "center"}
	if strings.Join(keys, ",") != strings.Join(want, ",") {
		t.Fatalf("门面设置顺序不符:\n got %v\nwant %v", keys, want)
	}
}

func TestFacadeTranscriptForwards(t *testing.T) {
	fs := startFacadeStack(t)
	const workID = "w-transcript"

	opened := openWorkNet(t, fs.facadeURL, "reasoner", workID, "c-transcript", "transcript 转发任务")
	stored := storeEntryNet(t, fs.facadeURL, "reasoner", workID, "c-transcript", opened.TaskID, "user", "门面转发的问题", "reasoner:transcript-1")
	assembled := getContextNet(t, fs.facadeURL, "reasoner", workID,
		protocol.Trigger{Kind: "user", Item: stored.ItemID})

	var got protocol.TranscriptResult
	if err := nativeCall(t, fs.facadeURL, workID, "reasoner", "transcript",
		protocol.TranscriptPayload{Work: workID, SnapshotID: assembled.SnapshotID}, &got); err != nil {
		t.Fatalf("门面转发 transcript 失败: %v", err)
	}
	if !strings.Contains(got.Text, "门面转发的问题") {
		t.Fatalf("transcript 文本应来自那份快照: %+v", got)
	}
	if got.Truncated || got.Omitted != 0 {
		t.Fatalf("无预算时不应截断: %+v", got)
	}

	// 错误的 snapshot_id 不能被门面吞掉：原样回 session 的 not_found。
	err := nativeCall(t, fs.facadeURL, workID, "reasoner", "transcript",
		protocol.TranscriptPayload{Work: workID, SnapshotID: "no-such-snapshot"}, nil)
	if !spv2.IsCode(err, spv2.CodeNotFound) {
		t.Fatalf("缺失快照应 not_found，实际: %v", err)
	}
}

func TestFacadeRejectsMissingPeer(t *testing.T) {
	f := facade.New(facade.Config{
		Name:       "memory",
		Listen:     "127.0.0.1:0",
		Standalone: true,
		Peers:      map[string]string{},
		Logger:     log.New(io.Discard, "", 0),
	}, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := f.Start(ctx); err == nil || !strings.Contains(err.Error(), "session") {
		t.Fatalf("缺 session 应启动失败: %v", err)
	}
}

func TestFacadeContextFourStatesAndTriggerComplete(t *testing.T) {
	fs := startFacadeStack(t)
	const workID = "w-v2"

	opened := openWorkNet(t, fs.facadeURL, "reasoner", workID, "c-v2", "v2 上下文任务")

	// 用 SQL 直接查 session 的库，验证 work_open 后有进行中任务。
	db, err := sql.Open("sqlite", fs.dbFile)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var taskID string
	if err := db.QueryRow(`SELECT id FROM tasks WHERE conversation_id = ? AND status = 'active'`, "c-v2").Scan(&taskID); err != nil {
		t.Fatalf("work_open 后应有进行中任务: %v", err)
	}
	if opened.TaskID != taskID {
		t.Fatalf("work_open 回的 task_id 与当前任务不一致: %q vs %q", opened.TaskID, taskID)
	}

	stored := storeEntryNet(t, fs.facadeURL, "reasoner", workID, "c-v2", taskID, "user", "第一轮问题", "reasoner:trigger-1")
	req := protocol.ContextRequest{Work: workID, Trigger: protocol.Trigger{Kind: "user", Item: stored.ItemID}}

	first := getContextNet(t, fs.facadeURL, "reasoner", workID, req.Trigger)
	if first.SnapshotID == "" || first.TriggerState != "assembled" || len(first.Messages) == 0 {
		t.Fatalf("首次组装回执不符: %+v", first)
	}
	if first.Messages[0].Role != "system" || first.Task.ID != taskID || first.Work.ID != workID {
		t.Fatalf("首次组装投影不符: task=%+v work=%+v messages=%+v", first.Task, first.Work, first.Messages)
	}

	// assembled：同一触发复用同一基座快照。
	second := getContextNet(t, fs.facadeURL, "reasoner", workID, req.Trigger)
	if second.SnapshotID != first.SnapshotID {
		t.Fatalf("assembled 应复用快照: %q vs %q", second.SnapshotID, first.SnapshotID)
	}

	// trigger_complete：经门面转发且幂等。
	for i := 0; i < 2; i++ {
		var done protocol.TriggerCompleteResult
		if err := nativeCall(t, fs.facadeURL, workID, "reasoner", "trigger_complete",
			protocol.TriggerCompletePayload{Work: workID, Trigger: req.Trigger}, &done); err != nil {
			t.Fatalf("第 %d 次 trigger_complete 失败: %v", i+1, err)
		}
		if !done.Completed {
			t.Fatalf("trigger_complete 应回 completed=true: %+v", done)
		}
	}

	// completed：快照删掉也只补 ACK（完成事实不随快照消失）。
	if _, err := db.Exec(`DELETE FROM context_snapshots`); err != nil {
		t.Fatal(err)
	}
	var ack protocol.ContextResponse
	if err := nativeCall(t, fs.facadeURL, workID, "reasoner", "context", req, &ack); err != nil {
		t.Fatalf("completed 后经门面取 context 失败: %v", err)
	}
	if !ack.Completed || ack.TriggerState != "completed" || len(ack.Messages) != 0 {
		t.Fatalf("completed 只应补 ACK: %+v", ack)
	}
	if ack.SnapshotID != first.SnapshotID {
		t.Fatalf("ACK 应指回原快照: %q vs %q", ack.SnapshotID, first.SnapshotID)
	}
}

// ---------- 网络级助手（与原文语义一致，只是走 SPv2 而非直接调函数） ----------

func openWorkNet(t *testing.T, facadeURL, from, work, cid, taskName string) protocol.WorkOpenResult {
	t.Helper()
	var out protocol.WorkOpenResult
	if err := nativeCall(t, facadeURL, work, from, "work_open",
		protocol.WorkOpenPayload{Work: work, ConversationID: cid, TaskName: taskName, Boss: from},
		&out); err != nil {
		t.Fatalf("work_open(%s) 失败: %v", work, err)
	}
	return out
}

func storeEntryNet(t *testing.T, facadeURL, from, work, cid, taskID, role, content, key string) protocol.StoreResult {
	t.Helper()
	var out protocol.StoreResult
	if err := nativeCall(t, facadeURL, work, from, "store",
		protocol.StorePayload{ConversationID: cid, Work: work, TaskID: taskID, ClientItemID: key,
			Role: role, Content: content},
		&out); err != nil {
		t.Fatalf("store(%s) 失败: %v", work, err)
	}
	return out
}

func getContextNet(t *testing.T, facadeURL, from, work string, trigger protocol.Trigger) protocol.ContextResponse {
	t.Helper()
	var out protocol.ContextResponse
	if err := nativeCall(t, facadeURL, work, from, "context",
		protocol.ContextRequest{Work: work, Trigger: trigger},
		&out); err != nil {
		t.Fatalf("context(%s) 失败: %v", work, err)
	}
	return out
}

// hasMemoryPrefix 判断消息链里有没有门面注入的【记忆】块。
func hasMemoryPrefix(msgs []protocol.LLMMessage) bool {
	for _, m := range msgs {
		if m.Role == "system" && strings.HasPrefix(m.Content, "【记忆】") {
			return true
		}
	}
	return false
}
