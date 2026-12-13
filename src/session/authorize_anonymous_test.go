package session

// 匿名（身份为空）不得控制任何 work：从网络入口到账本整条链都要拒绝，且零副作用。
//
// 守卫异变「V2 authorize 匿名身份也能控制 work（空 ID 被当匹配）」曾存活：
// authorizeWork 被改成「strings.TrimSpace(id) == "" 也放行」之后没有任何用例翻脸。
// 这里补两层：
//   - authorizeWork 自身的空身份判定（直接钉住被变异的那段逻辑，也钉住入口侧身份来源）；
//   - 经真实 WS 把「身份为空」的调用送到每个原生入口，断言 permission_denied 且账本未动。
//
// 「身份为空」在线上的形态：帧校验只拒绝 from.id **恰为空串**，所以匿名调用方
// 能表达成空身份的唯一写法是空白串（"   "）——off 模式下身份取帧头 from.id，
// TrimSpace 后即为空。strict 模式在守卫层就拒掉没有连接身份的调用，handler 根本
// 看不到那一跳；off 模式才是「空身份真的走到 authorizeWork 面前」的那条路。
// 两条口径都覆盖，理由写在 config 注释里。

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"path/filepath"
	"testing"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/session/store"
	"github.com/NouSart/sump/spv2"
)

// anonymousFromID 是匿名调用方在线上唯一能用的 from.id：空白串（帧校验要求非空，
// TrimSpace 后为空身份）。
const anonymousFromID = "   "

// TestAuthorizeWorkRejectsEmptyIdentity 直接钉住 authorizeWork 的空身份判定：
// 空 / 纯空白身份一律 permission_denied，三个归属身份照旧放行（不是把所有身份都拒了）。
func TestAuthorizeWorkRejectsEmptyIdentity(t *testing.T) {
	w := spv2.Work{
		ID: "w-alice", Root: "w-alice", Class: spv2.ClassRequest,
		Owner: spv2.HumanRef("alice"), Agent: spv2.AgentRef("reasoner-a"),
		Entry: spv2.ServiceRef("frontend"), Status: spv2.WorkRunning,
	}
	for _, id := range []string{"", " ", " \t\n "} {
		if err := authorizeWork(w, id); !spv2.IsCode(err, spv2.CodePermissionDenied) {
			t.Fatalf("authorizeWork：空身份 %q 必须被拒，实际 %v", id, err)
		}
	}
	// 对照：账本上的三个归属身份仍放行——空身份被拒不是靠"谁都拒"蒙对的。
	for _, id := range []string{"alice", "reasoner-a", "frontend"} {
		if err := authorizeWork(w, id); err != nil {
			t.Fatalf("authorizeWork：%q 是 w-alice 的归属身份，应放行，实际 %v", id, err)
		}
	}

	// 入口侧的输入：帧里没有连接身份时，callerOf 给出的身份是零值（空），
	// 手写的处理器都会把它原样交给 authorizeWork。
	s := &Server{}
	c := s.callerOf(&spv2.Call{Frame: spv2.Frame{Work: "w-alice", From: spv2.Ref{Kind: "service"}}})
	if !c.anonymous() {
		t.Fatalf("没有连接身份时 callerOf 应给出匿名身份，实际 %q", c.identity())
	}
	if err := authorizeWork(w, c.identity()); !spv2.IsCode(err, spv2.CodePermissionDenied) {
		t.Fatalf("callerOf 给出的空身份必须被 authorizeWork 拒绝，实际 %v", err)
	}
}

// startAnonymousWireEnv 起一个 off 模式的会话服务（真 WS + 真 SQLite + 设置中心替身）。
//
// 用 off 模式而不是 strict：strict 的入站守卫要求帧的 from.id 等于连接身份，
// 没有身份的连接连 handler 都到不了——那条拒绝发生在守卫层，验不到 authorizeWork。
// off 下身份就是发送方自称的 from.id，空白串因此能作为「空身份」抵达授权判定。
func startAnonymousWireEnv(t *testing.T) (*Server, *store.Store) {
	t.Helper()
	sc := startStubCenter(t)
	db := filepath.Join(t.TempDir(), "memory.db")
	st, err := store.Open(db)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	srv := New(Config{
		Listen:            "127.0.0.1:0",
		Center:            sc.URL(),
		Store:             st,
		DBPath:            db,
		HeartbeatInterval: 200 * time.Millisecond,
		AuthMode:          "off", // 身份 = 帧头 from.id（匿名调用方用空白串表达空身份）
		KeyFile:           "-",   // 只放内存：测试不落 data/keys
	}, log.New(io.Discard, "", 0))
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := srv.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(srv.Shutdown)
	return srv, st
}

// anonLedgerSnapshot 是「这次匿名调用有没有动过账本」的可观察快照：
// work 状态与租约余额、该 work 的 A2A 消息 / 触发 / 调用行数、控制记录行数、目标调用的两维。
type anonLedgerSnapshot struct {
	Status    string
	Remaining string
	Messages  int
	Triggers  int
	Calls     int
	Controls  int
	CallState string
}

func snapshotAnonLedger(t *testing.T, st *store.Store, work, callID string) anonLedgerSnapshot {
	t.Helper()
	ctx := context.Background()
	w, err := st.GetWork(ctx, work)
	if err != nil {
		t.Fatalf("读 work %s: %v", work, err)
	}
	rem, err := st.Remaining(ctx, work)
	if err != nil {
		t.Fatalf("读 work %s 租约余额: %v", work, err)
	}
	row, err := st.GetCall(ctx, callID)
	if err != nil {
		t.Fatalf("读调用 %s: %v", callID, err)
	}
	return anonLedgerSnapshot{
		Status:    w.Status,
		Remaining: fmt.Sprintf("%+v", rem),
		Messages:  countStoreV2Rows(t, st, `SELECT COUNT(*) FROM work_messages WHERE work_id = ?`, work),
		Triggers:  countStoreV2Rows(t, st, `SELECT COUNT(*) FROM trigger_states WHERE work = ?`, work),
		Calls:     countStoreV2Rows(t, st, `SELECT COUNT(*) FROM calls WHERE work = ?`, work),
		Controls:  countStoreV2Rows(t, st, `SELECT COUNT(*) FROM call_controls`),
		CallState: fmt.Sprintf("observe=%s exec=%s phase=%s reason=%s may_continue=%t",
			row.Observe, row.Exec, row.Phase, row.Reason, row.RemoteMayContinue),
	}
}

// TestAnonymousCallerCannotControlWorkOverWire 把空身份送到 authorizeWork 的每个可达调用点：
// work_update / work_get / lease_charge / lease_release / work_cancel / work_renew /
// message_post / message_claim（都经 authorizeWork），以及 call_control / call_status /
// step_open / wake / resident_list（各自的匿名闸门）。每条都断言：
//   - 回 permission_denied（不是 not_found / invalid_argument 之类的其它拒绝）；
//   - work 状态、租约余额、消息 / 触发 / 调用行、控制记录、目标调用的两维全部不变。
func TestAnonymousCallerCannotControlWorkOverWire(t *testing.T) {
	srv, st := startAnonymousWireEnv(t)
	ctx := context.Background()
	const work = "w-anon"
	if _, err := st.EnsureWork(ctx, spv2.Work{
		ID: work, Root: work, Class: spv2.ClassRequest,
		Owner: spv2.HumanRef("alice"), Agent: spv2.AgentRef("reasoner-a"),
		Entry: spv2.ServiceRef("frontend"), Status: spv2.WorkRunning,
	}); err != nil {
		t.Fatalf("登记 work %s: %v", work, err)
	}
	callID, err := st.CreateCallWithOptions(ctx, work, "shell", "run", store.CallModeOnce,
		true, 60000, 300000, store.CallOptions{})
	if err != nil {
		t.Fatalf("开账测试调用: %v", err)
	}
	// 一条待领的 A2A 消息：message_claim 若被匿名放行会动它的状态。
	if _, err := st.PostWorkMessage(ctx, work,
		spv2.AgentRef("reasoner-a"), spv2.AgentRef("reasoner-a"), "message", "匿名不许领"); err != nil {
		t.Fatalf("投递测试消息: %v", err)
	}

	conn, err := spv2.Dial(ctx, srv.WsURL())
	if err != nil {
		t.Fatalf("连接会话服务: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	// anonymousCall 以空白 from.id 发一条真实调用，返回服务端的错误回执。
	anonymousCall := func(method string, body any) error {
		t.Helper()
		cctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		f, err := spv2.NewCall(work, spv2.AgentRef(anonymousFromID), spv2.ServiceRef("session"), method, body)
		if err != nil {
			t.Fatalf("构造 %s 调用帧: %v", method, err)
		}
		_, err = conn.Call(cctx, f)
		return err
	}

	for _, tc := range []struct {
		name   string
		method string
		body   any
	}{
		{"work_get", "work_get", workGetRequest{Work: work}},
		{"work_update", "work_update", workUpdateRequest{Work: work, Status: spv2.WorkDone}},
		{"lease_charge", "lease_charge", leaseChargeRequest{Work: work, Delta: spv2.Charge{ToolCalls: 1}}},
		{"lease_release", "lease_release", leaseReleaseRequest{Work: work, Delta: spv2.Charge{ToolCalls: 1}}},
		{"work_cancel", "work_cancel", workCancelRequest{Work: work, Reason: "匿名取消"}},
		{"work_renew", "work_renew", workRenewRequest{Work: work, Lease: spv2.DefaultLease(time.Now())}},
		{"message_post", "message_post", messagePostRequest{
			Work: work, To: spv2.AgentRef("reasoner-a"), Method: "message", Body: "匿名消息"}},
		{"message_claim", "message_claim", workIDRequest{Work: work}},
		{"call_control", callControlMethod().Name, protocol.CallControlPayload{
			ID: callID, ControlID: spv2.NewID(), Op: "cancel"}},
		{"call_status", callStatusMethod().Name, protocol.CallStatusPayload{IDs: []string{callID}}},
		{"step_open", stepOpenMethod().Name, protocol.StepOpenRequest{
			Work: work, Trigger: protocol.Trigger{Kind: "user", Item: "1"}}},
		{"wake", wakeMethod().Name, protocol.WakePayload{
			Work: work, Trigger: protocol.Trigger{Kind: "user", Item: "1"}}},
		{"resident_list", "resident_list", residentListRequest{Work: work}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := snapshotAnonLedger(t, st, work, callID)
			err := anonymousCall(tc.method, tc.body)
			if !spv2.IsCode(err, spv2.CodePermissionDenied) {
				var e *spv2.Error
				if errors.As(err, &e) {
					t.Fatalf("%s：匿名调用应 permission_denied，实际 %s（%s）", tc.method, e.Code, e.Message)
				}
				t.Fatalf("%s：匿名调用应 permission_denied，实际 %v", tc.method, err)
			}
			after := snapshotAnonLedger(t, st, work, callID)
			if before != after {
				t.Fatalf("%s 被拒后账本变了：\n前 %+v\n后 %+v", tc.method, before, after)
			}
			if after.Status != spv2.WorkRunning {
				t.Fatalf("%s 被拒后 work 状态应仍是 %s，实际 %s", tc.method, spv2.WorkRunning, after.Status)
			}
		})
	}
}
