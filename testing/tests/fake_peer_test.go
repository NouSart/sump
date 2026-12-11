package tests

// 假 experience 对端：门面只按 SPv2 契约工作——真 session 子进程 + 进程内假 experience，
// 门面与 experience 之间零代码依赖，证明边界不是"同一进程里的函数调用"。
//
// 迁移自 src/memory/facade/fake_peer_test.go（原在 _migrated_tests_work/memory_migrated/）。
// 全走网络：session 与门面是真实二进制，假 experience 只实现 settings_schema / inject 与
// 对端的 method 名片；测试不 import 任何业务模块（只依赖 protocol / spv2）。

import (
	"context"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/spv2"
)

// fakePeerCenter 是最小设置中心：收注册、回名册、接受心跳。门面用 -peers 直连时只需它把
// 服务的注册请求走通（启动自检不过就起不来），对端地址不依赖名册。
type fakePeerCenter struct {
	srv  *spv2.Server
	http *httptest.Server

	mu    sync.Mutex
	cards []protocol.ServiceCard
}

func startFakePeerCenter(t *testing.T) *fakePeerCenter {
	t.Helper()
	srv, err := spv2.NewServer(spv2.Card{
		Protocol: spv2.ProtocolVersion, Name: "settings-center", Actor: spv2.ServiceRef("settings-center"),
		Version: "fake/1", Methods: []spv2.Method{
			{Name: "register", Shape: spv2.ShapeCall},
			{Name: "heartbeat", Shape: spv2.ShapeEvent},
			{Name: "list_settings", Shape: spv2.ShapeCall},
		},
		Limits: spv2.Limits{MaxBody: 1 << 20},
	})
	if err != nil {
		t.Fatal(err)
	}
	c := &fakePeerCenter{srv: srv}
	srv.Handle("register", func(_ context.Context, call *spv2.Call) error {
		var reg protocol.RegisterPayload
		if err := call.Frame.DecodeBody(&reg); err != nil {
			return call.ReplyError(spv2.CodeInvalidArgument, err.Error(), false, nil)
		}
		c.mu.Lock()
		c.cards = append(c.cards, reg.Card())
		roster := protocol.RosterPayload{Services: append([]protocol.ServiceCard(nil), c.cards...), Revision: 1}
		c.mu.Unlock()
		return call.Reply(roster)
	})
	srv.Handle("heartbeat", func(_ context.Context, _ *spv2.Call) error { return nil })
	srv.Handle("list_settings", func(_ context.Context, call *spv2.Call) error {
		return call.Reply(protocol.SettingsResult{})
	})
	c.http = httptest.NewServer(srv.Handler())
	t.Cleanup(c.http.Close)
	return c
}

func (c *fakePeerCenter) URL() string {
	return "ws" + strings.TrimPrefix(c.http.URL, "http") + "/spv2"
}

// startFakeExperience 起一个进程内假 experience：只声明门面要路由的 method，并回答
// settings_schema（门面自检要读）与 inject（context 组装要读）。
// 返回对端 WS 地址与 inject 调用计数（证明门面真的走了网络对端）。
func startFakeExperience(t *testing.T, settings []protocol.Setting) (string, *atomic.Int32) {
	t.Helper()
	methods := []spv2.Method{{Name: "settings_schema", Shape: spv2.ShapeCall}, {Name: "inject", Shape: spv2.ShapeCall}}
	for _, name := range []string{"remember", "forget", "consolidate", "note", "dig",
		"lineheads", "prune", "publish_session", "shared_sessions", "shared_forget"} {
		methods = append(methods, spv2.Method{Name: name, Shape: spv2.ShapeCall})
	}
	srv, err := spv2.NewServer(spv2.Card{
		Protocol: spv2.ProtocolVersion, Name: "experience", Actor: spv2.ServiceRef("experience"),
		Version: "fake/1", Methods: methods, Limits: spv2.Limits{MaxBody: 1 << 20},
	})
	if err != nil {
		t.Fatal(err)
	}
	var injects atomic.Int32
	srv.Handle("settings_schema", func(_ context.Context, call *spv2.Call) error {
		return call.Reply(settings)
	})
	srv.Handle("inject", func(_ context.Context, call *spv2.Call) error {
		injects.Add(1)
		// 四节都为空：门面应照常返回 session 基座，不崩也不阻塞。
		return call.Reply(map[string]any{})
	})
	hs := httptest.NewServer(srv.Handler())
	t.Cleanup(hs.Close)
	return "ws" + strings.TrimPrefix(hs.URL, "http") + "/spv2", &injects
}

// callFakePeer 向门面发一次原生调用并解回执。
func callFakePeer(t *testing.T, url, from, work, method string, in, out any) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	conn, err := spv2.Dial(ctx, url)
	if err != nil {
		return err
	}
	defer conn.Close()
	frame, err := spv2.NewCall(work, spv2.ServiceRef(from), spv2.ServiceRef("memory"), method, in)
	if err != nil {
		return err
	}
	resp, err := conn.Call(ctx, frame)
	if err != nil {
		return err
	}
	if out != nil {
		return protocol.DecodeRaw(resp.Body, out)
	}
	return nil
}

// TestFacadeWorksWithFakeExperiencePeer 只验证门面自己的责任：对端只按 SPv2 契约应答时，
// work_open / store / context 仍能经门面走通（experience 可以整体替换）。
func TestFacadeWorksWithFakeExperiencePeer(t *testing.T) {
	center := startFakePeerCenter(t)

	// 真 session 子进程（会话基座仍由生产实现提供）。
	sessBin := buildService(t, "github.com/NouSart/sump/session/cmd/session")
	sessPort := freePort(t)
	sessURL := spv2URL(sessPort)
	startProc(t, sessBin,
		"-name", "session",
		"-addr", "127.0.0.1:"+strconv.Itoa(sessPort),
		"-center", center.URL(),
		"-db", filepath.Join(t.TempDir(), "memory.db"),
		"-history", "12",
	)
	waitWSReady(t, sessURL, 60*time.Second)

	// 假 experience 对端。
	expURL, injects := startFakeExperience(t, []protocol.Setting{
		{Key: "context.core_limit", Default: "3"},
		{Key: "context.core_max_chars", Default: "400"},
		{Key: "context.rel_limit", Default: "5"},
		{Key: "context.rel_max_chars", Default: "800"},
		{Key: "context.embedding", Default: "embedding"},
		{Key: "share.sessions_limit", Default: "5"},
		{Key: "share.digest_chars", Default: "120"},
		{Key: "shared_db", Default: "test-experience.db", ReadOnly: true},
	})

	// 门面：真二进制，-peers 直连（名册可省，边界更直白）。
	facadeBin := buildService(t, "github.com/NouSart/sump/memory")
	memPort := freePort(t)
	memURL := spv2URL(memPort)
	startProc(t, facadeBin,
		"-name", "memory",
		"-addr", "127.0.0.1:"+strconv.Itoa(memPort),
		"-center", center.URL(),
		"-peers", "session="+sessURL+",experience="+expURL,
	)
	waitWSReady(t, memURL, 60*time.Second)

	const work = "w-fake"
	var opened protocol.WorkOpenResult
	if err := callFakePeer(t, memURL, "reasoner", work, "work_open", protocol.WorkOpenPayload{
		Work: work, ConversationID: "c-fake", TaskName: "只有会话", Boss: "reasoner",
	}, &opened); err != nil {
		t.Fatalf("work_open 失败: %v", err)
	}
	if opened.TaskID == "" {
		t.Fatalf("work_open 应返回任务: %+v", opened)
	}
	var stored protocol.StoreResult
	if err := callFakePeer(t, memURL, "reasoner", work, "store", protocol.StorePayload{
		ConversationID: "c-fake", Work: work, TaskID: opened.TaskID, Boss: "reasoner",
		Role: "user", Content: "只有会话", ClientItemID: "reasoner:fake",
	}, &stored); err != nil {
		t.Fatalf("store 失败: %v", err)
	}
	var out protocol.ContextResponse
	if err := callFakePeer(t, memURL, "reasoner", work, "context", protocol.ContextRequest{
		Work: work, Trigger: protocol.Trigger{Kind: "user", Item: stored.ItemID},
	}, &out); err != nil {
		t.Fatalf("context 失败: %v", err)
	}
	if out.Task.ID != opened.TaskID {
		t.Fatalf("假 experience 下仍应有会话任务: %+v", out)
	}
	if out.Work.ID != work {
		t.Fatalf("context 的 work 不符: %+v", out.Work)
	}
	if injects.Load() == 0 {
		t.Fatal("context 应调用 experience.inject（否则测的不是对端边界）")
	}
}
