package server

// 交付（deliver）在严格鉴权下的验收（第四步 B5b-1）：
// stepDeliver 必须经服务骨架发起，连接带本服务的 hello 签名；裸 spv2.Dial 没有签名，
// 严格门户在握手就回 permission_denied（「hello.auth 缺失」）。
//
// 交付目标用的是**真服务骨架**而不是 spv2.Server 桩：AuthMode=strict，名册里登记了
// reasoner 的公钥——只有签名验得过、且帧头 from 满足 spec §6.5 的交付才会被接受。
// 同一用例里还留了一条对照：不带签名的裸拨号必须被这个门户拒绝，否则「通过」可能只是
// 门户其实没在严格模式（掩耳盗铃）。

import (
	"context"
	"io"
	"log"
	"sync"
	"testing"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/service"
	"github.com/NouSart/sump/spv2"
)

// strictPortal 是严格鉴权的假门户：只声明 deliver，把收到的交付与拒绝都记下来。
type strictPortal struct {
	mu       sync.Mutex
	delivers []stepDeliverRec
	rejected []string
	svc      *service.Service
}

// startStrictPortal 起一个严格鉴权的门户骨架（自持签名密钥、向替身中心注册）。
func startStrictPortal(t *testing.T, c *stepCenter) *strictPortal {
	t.Helper()
	p := &strictPortal{}
	p.svc = service.New(service.Config{
		Name:              "portal",
		Title:             "门户",
		Listen:            "127.0.0.1:0",
		Center:            c.url,
		HeartbeatInterval: 100 * time.Millisecond,
		AuthMode:          service.AuthModeStrict,
		KeyFile:           "-", // 只放内存：测试不落 data/keys
		SecretFile:        "-",
		Logger:            log.New(io.Discard, "", 0),
	})
	p.svc.HandleNative(spv2.Method{Name: "deliver", Shape: spv2.ShapeCall, Version: 1}, p.handleDeliver)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := p.svc.Start(ctx); err != nil {
		t.Fatalf("启动严格鉴权门户失败: %v", err)
	}
	t.Cleanup(p.svc.Shutdown)
	return p
}

// handleDeliver 按 spec §6.5 判定交付归属（与门户前端 checkDeliverAuthority 同一口径）：
// 只接受 from = work.agent + authority=runtime。骨架的守卫只管 from.id 与连接身份一致，
// 这里再钉住 kind / authority —— 少了它，改成 service 身份的 from 也会「通过」。
func (p *strictPortal) handleDeliver(_ context.Context, call *spv2.Call) error {
	from := call.Frame.From
	if from.Kind != "agent" || from.Authority != spv2.AuthorityRuntime || from.ID != "reasoner" {
		p.mu.Lock()
		p.rejected = append(p.rejected, from.Kind+":"+from.ID+"/"+from.Authority)
		p.mu.Unlock()
		return call.ReplyError(spv2.CodePermissionDenied,
			"deliver 来源无权限（from="+from.Kind+":"+from.ID+"/"+from.Authority+"）", false, nil)
	}
	var dp protocol.DeliverPayload
	if err := call.Frame.DecodeBody(&dp); err != nil {
		return call.ReplyError(spv2.CodeInvalidArgument, err.Error(), false, nil)
	}
	p.mu.Lock()
	p.delivers = append(p.delivers, stepDeliverRec{Payload: dp, IdemKey: call.Frame.IdempotencyKey, From: from})
	p.mu.Unlock()
	return call.Reply(map[string]any{"ok": true})
}

func (p *strictPortal) snapshot() ([]stepDeliverRec, []string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]stepDeliverRec(nil), p.delivers...), append([]string(nil), p.rejected...)
}

// rosterHas 报告名册里是否已有某个服务（严格验签要用对端的公钥）。
func rosterHas(s *service.Service, name string) bool {
	for _, card := range s.Roster() {
		if card.Name == name {
			return true
		}
	}
	return false
}

// TestStepDeliverSignedUnderStrictPortal：最终交付送进严格鉴权门户必须被接受，
// 且帧头保持 spec §6.5 的 from（agent + runtime）与原幂等键。
func TestStepDeliverSignedUnderStrictPortal(t *testing.T) {
	c := startStepCenter(t)
	portal := startStrictPortal(t, c)

	s := New(Config{
		Name: "reasoner", Listen: "127.0.0.1:0", Center: c.url,
		HeartbeatInterval: 100 * time.Millisecond,
		AuthMode:          service.AuthModeStrict,
		KeyFile:           "-",
		SecretFile:        "-",
	}, log.New(io.Discard, "", 0))
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := s.Start(ctx); err != nil {
		t.Fatalf("启动严格鉴权的 reasoner 失败: %v", err)
	}
	t.Cleanup(s.Shutdown)

	// 门户要先拿到 reasoner 的公钥（名册广播是异步的），否则它会以「名册里没有公钥」拒绝。
	waitFor(t, "门户名册里出现 reasoner", func() bool { return rosterHas(portal.svc, "reasoner") })

	// 对照：同一条投递路径上的裸拨号不带 hello.auth，严格门户必须拒绝它。
	// 这条同时证明门户确实在严格模式——否则下面的「接受」不构成任何证据。
	bare, err := spv2.Dial(ctx, portal.svc.WsURL())
	if err != nil {
		t.Fatalf("裸拨号（WS 层应能连上）: %v", err)
	}
	defer bare.Close()
	bareCall, err := spv2.NewCall("w-bare",
		spv2.AgentRef("reasoner").WithAuthority(spv2.AuthorityRuntime),
		spv2.ServiceRef("portal"), "deliver", protocol.DeliverPayload{Text: "未签名"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := bare.Call(ctx, bareCall); err == nil {
		t.Fatal("不带 hello 签名的裸拨号被严格门户接受了：这个门户没在严格模式，本用例失去判别力")
	}

	const deliverID = "dlv-w-step"
	if err := s.stepDeliver(ctx, "w-step", "portal", protocol.DeliveryIntent{
		DeliverID: deliverID,
		Payload:   protocol.DeliverPayload{Text: "最终答复", ConversationID: "c1", TaskID: "task-1"},
	}); err != nil {
		t.Fatalf("严格鉴权下 stepDeliver 应被接受: %v", err)
	}

	delivers, rejected := portal.snapshot()
	if len(rejected) != 0 {
		t.Fatalf("门户拒绝了交付: %v", rejected)
	}
	if len(delivers) != 1 {
		t.Fatalf("门户应恰好收到 1 次交付，实际 %d 次", len(delivers))
	}
	got := delivers[0]
	if got.From.Kind != "agent" || got.From.ID != "reasoner" || got.From.Authority != spv2.AuthorityRuntime {
		t.Fatalf("交付帧头 from = %+v，应为 agent:reasoner/runtime（spec §6.5）", got.From)
	}
	if got.IdemKey != deliverID {
		t.Fatalf("交付幂等键 = %q，应为 %q（入口按它去重）", got.IdemKey, deliverID)
	}
	if got.Payload.Text != "最终答复" || got.Payload.ConversationID != "c1" || got.Payload.TaskID != "task-1" {
		t.Fatalf("交付载荷变了: %+v", got.Payload)
	}
}
