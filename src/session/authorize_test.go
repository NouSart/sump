package session

// 授权原语的包内测试（R-023 P4；第四步 B4）：不启 WS，直接构造 Server + 真 SQLite。
// 判定只看「连接身份 + 账本事实」——caller{from} 只作记录，caller{id} 才是身份：
// 这里既能表达「帧头自称 owner/runtime」，也能表达「帧头自称与连接身份不一致」。
// 「四个入口是否真的先授权再落库」由入口测试与 testing/tests 的三进程红队用例证明。

import (
	"context"
	"io"
	"log"
	"path/filepath"
	"strings"
	"testing"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/session/store"
	"github.com/NouSart/sump/spv2"
)

func newAuthorizeTestServer(t *testing.T) (*Server, *store.Store) {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "memory.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	ctx := context.Background()
	for _, w := range []spv2.Work{
		{
			ID: "w-alice", Root: "w-alice", Class: spv2.ClassRequest,
			Owner: spv2.HumanRef("alice"), Agent: spv2.AgentRef("reasoner-a"),
			Entry: spv2.ServiceRef("frontend"), Status: spv2.WorkRunning,
		},
		{
			ID: "w-bob", Root: "w-bob", Class: spv2.ClassRequest,
			Owner: spv2.HumanRef("bob"), Agent: spv2.AgentRef("reasoner-b"),
			Entry: spv2.ServiceRef("frontend"), Status: spv2.WorkRunning,
		},
	} {
		if _, err := st.EnsureWork(ctx, w); err != nil {
			t.Fatalf("登记 work %s: %v", w.ID, err)
		}
	}
	return &Server{cfg: Config{Store: st}, logger: log.New(io.Discard, "", 0)}, st
}

// TestAuthorizeTargetWork 覆盖 authorizeTargetWork 的全部分支：
// 空 work / work 不存在 / 匿名 / 账本 owner 跨 work / owner 精确匹配 / 帧头与载荷不一致 /
// 身份不属于目标 work / 自称 runtime 的陌生身份被拒。
func TestAuthorizeTargetWork(t *testing.T) {
	s, _ := newAuthorizeTestServer(t)
	ctx := context.Background()

	ownerAlice := spv2.HumanRef("alice")
	reasonerA := spv2.AgentRef("reasoner-a")
	reasonerB := spv2.AgentRef("reasoner-b")
	frontend := spv2.ServiceRef("frontend")

	cases := []struct {
		name       string
		targetWork string
		c          caller
		code       string
		wantID     string
	}{
		{"载荷 work 为空", "  ", testCaller("w-alice", reasonerA), spv2.CodeInvalidArgument, ""},
		{"目标 work 不存在", "w-ghost", testCaller("w-ghost", reasonerA), spv2.CodeNotFound, ""},
		{"匿名（service）", "w-alice", testCaller("w-alice", spv2.Ref{Kind: "service"}), spv2.CodePermissionDenied, ""},
		{"匿名（自称 runtime 也不放行）", "w-bob",
			caller{work: "w-bob", from: spv2.AgentRef("").WithAuthority(spv2.AuthorityRuntime)}, spv2.CodePermissionDenied, ""},
		{"账本 owner 可以跨 work", "w-bob", testCaller("w-alice", spv2.HumanRef("bob")), "", "w-bob"},
		{"owner 精确匹配", "w-alice", testCaller("", ownerAlice), "", "w-alice"},
		{"owner 跨 work 不匹配", "w-bob", testCaller("w-bob", ownerAlice), spv2.CodePermissionDenied, ""},
		{"帧头 work 与载荷 work 不一致", "w-bob", testCaller("w-alice", reasonerB), spv2.CodePermissionDenied, ""},
		{"身份不属于目标 work", "w-bob", testCaller("w-bob", reasonerA), spv2.CodePermissionDenied, ""},
		{"目标 work 的 agent", "w-bob", testCaller("w-bob", reasonerB), "", "w-bob"},
		{"目标 work 的 entry", "w-bob", testCaller("w-bob", frontend), "", "w-bob"},
		{"普通身份用 owner id 匹配", "w-alice", testCaller("w-alice", spv2.ServiceRef("alice")), "", "w-alice"},
		// 红队：自称 runtime / owner 的陌生身份不能借 authority 跨 work。
		{"自称 runtime 的陌生身份", "w-bob",
			testCaller("w-bob", spv2.AgentRef("mallory").WithAuthority(spv2.AuthorityRuntime)), spv2.CodePermissionDenied, ""},
		{"自称 owner 的陌生身份", "w-alice",
			testCaller("w-alice", spv2.HumanRef("mallory")), spv2.CodePermissionDenied, ""},
		// 帧头自称 alice（账本 owner），但连接身份是 mallory：判定只认连接身份。
		{"帧头自称与连接身份不一致", "w-alice",
			caller{work: "w-alice", from: ownerAlice, id: "mallory"}, spv2.CodePermissionDenied, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w, err := s.authorizeTargetWork(ctx, tc.targetWork, tc.c, "context", protocol.CapSessionRead)
			if tc.code != "" {
				if !spv2.IsCode(err, tc.code) {
					t.Fatalf("期望 %s，实际 %v", tc.code, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("应放行，实际: %v", err)
			}
			if w.ID != tc.wantID {
				t.Fatalf("返回的 work 应为 %s，实际 %s", tc.wantID, w.ID)
			}
		})
	}

	// 越权拒绝不得把目标 work 的归属当探测接口回显。
	_, err := s.authorizeTargetWork(ctx, "w-bob", testCaller("w-alice", reasonerA), "store", protocol.CapSessionWrite)
	if err == nil {
		t.Fatal("跨 work 必须拒绝")
	}
	for _, leak := range []string{"w-bob", "reasoner-b", "bob"} {
		if strings.Contains(err.Error(), leak) {
			t.Fatalf("错误文案泄漏目标 work 归属 %q: %q", leak, err.Error())
		}
	}
}

// TestAuthorizeCallOp 覆盖按目标 call 的 work 归属判定：匿名 / work 行缺失 /
// 账本 owner 跨 work / owner 精确匹配 / 陌生身份（含自称 runtime）必须同 work 且属于该 work。
func TestAuthorizeCallOp(t *testing.T) {
	s, _ := newAuthorizeTestServer(t)
	ctx := context.Background()
	rowBob := store.CallRow{ID: "call-bob", Work: "w-bob", Service: "shell"}

	cases := []struct {
		name string
		row  store.CallRow
		c    caller
		code string
	}{
		{"匿名", rowBob, testCaller("w-bob", spv2.Ref{Kind: "service"}), spv2.CodePermissionDenied},
		{"匿名（自称 runtime）", rowBob,
			caller{work: "w-bob", from: spv2.AgentRef("").WithAuthority(spv2.AuthorityRuntime)}, spv2.CodePermissionDenied},
		{"目标 work 行缺失（fail-closed）", store.CallRow{ID: "call-x", Work: "w-ghost"},
			testCaller("w-ghost", spv2.AgentRef("reasoner-a")), spv2.CodePermissionDenied},
		{"账本 owner 可以跨 work", rowBob, testCaller("w-alice", spv2.HumanRef("bob")), ""},
		{"owner 精确匹配", rowBob, testCaller("w-alice", spv2.HumanRef("bob")), ""},
		{"owner 跨 work 不匹配", rowBob, testCaller("w-bob", spv2.HumanRef("alice")), spv2.CodePermissionDenied},
		{"普通调用方跨 work", rowBob, testCaller("w-alice", spv2.AgentRef("reasoner-a")), spv2.CodePermissionDenied},
		{"同 work 但身份不属于", rowBob, testCaller("w-bob", spv2.AgentRef("reasoner-a")), spv2.CodePermissionDenied},
		{"同 work 的 agent", rowBob, testCaller("w-bob", spv2.AgentRef("reasoner-b")), ""},
		{"同 work 的 entry", rowBob, testCaller("w-bob", spv2.ServiceRef("frontend")), ""},
		{"自称 runtime 的陌生身份", rowBob,
			testCaller("w-bob", spv2.AgentRef("ops").WithAuthority(spv2.AuthorityRuntime)), spv2.CodePermissionDenied},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := s.authorizeCallOp(ctx, tc.row, tc.c, "call_control", protocol.CapSessionWrite)
			if tc.code != "" {
				if !spv2.IsCode(err, tc.code) {
					t.Fatalf("期望 %s，实际 %v", tc.code, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("应放行，实际: %v", err)
			}
		})
	}

	// 错误文案不回显目标 call 的 work / owner / agent。
	err := s.authorizeCallOp(ctx, rowBob, testCaller("w-alice", spv2.AgentRef("reasoner-a")), "call_status", protocol.CapSessionRead)
	if err == nil {
		t.Fatal("跨 work 必须拒绝")
	}
	for _, leak := range []string{"w-bob", "reasoner-b", "bob"} {
		if strings.Contains(err.Error(), leak) {
			t.Fatalf("错误文案泄漏目标调用归属 %q: %q", leak, err.Error())
		}
	}
}
