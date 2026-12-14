// 骨架的名册快照版本闸门：乱序到达的旧快照不得覆盖新名册。
//
// 回归背景（PR #136 的 CI，TestCallLedgerE2E）：同一条到设置中心的连接上，register 回执
// 与 roster 事件由不同的 goroutine 写出，写出顺序没有保证。回执携带的是它被处理那一刻的
// 快照，可能比已经收到的广播更旧；整份替换会把刚登记的身份（连公钥）从名册里抹掉，
// 在下一个名册事件到来之前都恢复不了（reasoner 握手被拒）。
package tests

import (
	"context"
	"log"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/service"
	"github.com/NouSart/sump/spv2"
)

// revCenter 是名册版本可控的控制面替身：
//   - script 可以让 register 的**回执比同一连接上先到的事件更旧**（模拟回执迟到）；
//   - sendRoster 在注册之后继续按脚本发 roster 事件（版本可重复、可回退）。
type revCenter struct {
	ln  net.Listener
	srv *http.Server

	mu     sync.Mutex
	conns  []*spv2.Call
	before *protocol.RosterPayload // register 回执之前先发的事件（nil = 不发）
	reply  protocol.RosterPayload  // register 回执
}

func startRevCenter(t *testing.T) *revCenter {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	rc := &revCenter{ln: ln}
	card := spv2.Card{
		Protocol: spv2.ProtocolVersion, Name: "settings-center", Actor: spv2.ServiceRef("settings-center"),
		Version: "rev-center/0.1",
		Methods: []spv2.Method{
			{Name: "register", Shape: spv2.ShapeCall, Version: 1},
			{Name: "heartbeat", Shape: spv2.ShapeEvent, Version: 1},
		},
		Limits: spv2.Limits{MaxBody: 1 << 20},
	}
	srv, err := spv2.NewServer(card)
	if err != nil {
		t.Fatal(err)
	}
	srv.Handle("register", rc.handleRegister)
	srv.Handle("heartbeat", func(context.Context, *spv2.Call) error { return nil })
	mux := http.NewServeMux()
	mux.Handle("/spv2", srv.Handler())
	rc.srv = &http.Server{Handler: mux}
	go func() { _ = rc.srv.Serve(ln) }()
	t.Cleanup(func() { _ = rc.srv.Close() })
	return rc
}

func (rc *revCenter) URL() string { return "ws://" + rc.ln.Addr().String() + "/spv2" }

// script 设定 register 的行为：先发 before（nil = 不发），再回 reply。
func (rc *revCenter) script(reply protocol.RosterPayload, before *protocol.RosterPayload) {
	rc.mu.Lock()
	defer rc.mu.Unlock()
	rc.reply, rc.before = reply, before
}

func (rc *revCenter) handleRegister(_ context.Context, call *spv2.Call) error {
	rc.mu.Lock()
	rc.conns = append(rc.conns, call)
	before, reply := rc.before, rc.reply
	rc.mu.Unlock()
	// 线上顺序 = 事件在前、回执在后：读循环按序处理，所以回执一定后到。
	if before != nil {
		if err := call.SendEvent("roster", *before); err != nil {
			return err
		}
	}
	return call.Reply(reply)
}

// sendRoster 向所有已注册连接发一条 roster 事件。
func (rc *revCenter) sendRoster(t *testing.T, r protocol.RosterPayload) {
	t.Helper()
	rc.mu.Lock()
	conns := append([]*spv2.Call(nil), rc.conns...)
	rc.mu.Unlock()
	if len(conns) == 0 {
		t.Fatal("还没有已注册的连接，发不了 roster 事件")
	}
	for _, c := range conns {
		if err := c.SendEvent("roster", r); err != nil {
			t.Fatalf("发 roster 事件失败: %v", err)
		}
	}
}

// newRevService 起一个被测服务（签名密钥与秘密只放内存，不落盘）。
func newRevService(t *testing.T, rc *revCenter, lb *logBuffer) *service.Service {
	t.Helper()
	s := service.New(service.Config{
		Name:              "svc-rev",
		Listen:            "127.0.0.1:0",
		Center:            rc.URL(),
		HeartbeatInterval: 100 * time.Millisecond,
		Logger:            log.New(lb, "", 0),
		KeyFile:           "-",
		SecretFile:        "-",
	})
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := s.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Shutdown)
	return s
}

// rosterHas 判断名册里有没有某个服务。
func rosterHas(s *service.Service, name string) bool {
	for _, c := range s.Roster() {
		if c.Name == name {
			return true
		}
	}
	return false
}

// waitLogHas 等待日志里出现某段文本（事件与日志是异步的，先等再断言）。
func waitLogHas(t *testing.T, lb *logBuffer, want string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if strings.Contains(lb.String(), want) {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("日志里等不到 %q:\n%s", want, lb.String())
}

// revPayload 拼一份名册快照：settings-center + 给定的服务名。
func revPayload(rc *revCenter, rev int64, names ...string) protocol.RosterPayload {
	services := []protocol.ServiceCard{{Name: "settings-center", Addr: rc.URL()}}
	for _, n := range names {
		services = append(services, protocol.ServiceCard{Name: n, Addr: "ws://127.0.0.1:1/spv2"})
	}
	return protocol.RosterPayload{Services: services, Revision: rev}
}

// TestRosterSnapshotDropsStale 验证迟到的旧快照不覆盖新名册：
// 先到 rev 3 的事件、后到 rev 2 的注册回执 → 名册停在 rev 3（svc-a 还在），并记了丢弃日志；
// 同版本却少一个服务的快照也丢弃；版本更高的快照照常应用（允许删减）。
func TestRosterSnapshotDropsStale(t *testing.T) {
	rc := startRevCenter(t)
	lb := &logBuffer{}
	fresh := revPayload(rc, 3, "svc-a")
	rc.script(revPayload(rc, 2), &fresh) // 回执 rev 2 比事件 rev 3 旧（回执迟到）
	s := newRevService(t, rc, lb)

	// 旧回执不得把名册退回 rev 2：svc-a 必须还在。
	if !rosterHas(s, "svc-a") {
		t.Fatalf("名册应停在 rev 3（含 svc-a），实际 %+v", s.Roster())
	}
	waitLogHas(t, lb, "丢弃名册快照：rev 2")
	if logs := lb.String(); !strings.Contains(logs, "rev 3") {
		t.Fatalf("丢弃日志应指明当前已应用的版本 rev 3:\n%s", logs)
	}

	// 同版本（rev 3）却少了 svc-a：这是"旧数据盖新数据"的实际伤害，丢弃。
	rc.sendRoster(t, revPayload(rc, 3))
	waitLogHas(t, lb, `缺少 "svc-a"`)
	if !rosterHas(s, "svc-a") {
		t.Fatalf("同版本的删减快照不应生效，实际 %+v", s.Roster())
	}

	// 版本更高（rev 4）的事件照常应用，且允许删减 svc-a。
	rc.sendRoster(t, revPayload(rc, 4, "svc-b"))
	waitRosterHas(t, s, "svc-b")
	if rosterHas(s, "svc-a") {
		t.Fatalf("rev 4 删掉了 svc-a，应生效，实际 %+v", s.Roster())
	}
}

// TestRosterSnapshotAppliesIncreasing 验证正常路径：首次拉取（register 回执）先应用，
// 之后版本更高的事件按序应用。
func TestRosterSnapshotAppliesIncreasing(t *testing.T) {
	rc := startRevCenter(t)
	lb := &logBuffer{}
	rc.script(revPayload(rc, 2), nil)
	s := newRevService(t, rc, lb)

	if !rosterHas(s, "settings-center") {
		t.Fatalf("首次拉取应装好名册，实际 %+v", s.Roster())
	}

	rc.sendRoster(t, revPayload(rc, 3, "svc-a"))
	waitRosterHas(t, s, "svc-a")
	waitLogHas(t, lb, "roster 更新: 2 个服务 (rev 3)")

	rc.sendRoster(t, revPayload(rc, 4, "svc-b"))
	waitRosterHas(t, s, "svc-b")
	if rosterHas(s, "svc-a") {
		t.Fatalf("rev 4 的名册里没有 svc-a，应照常应用，实际 %+v", s.Roster())
	}
}
