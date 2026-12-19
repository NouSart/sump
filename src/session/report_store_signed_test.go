package session

import (
	"context"
	"strings"
	"testing"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/protocol/reportsig"
	"github.com/NouSart/sump/spv2"
)

// storeV2Signed 经真实 strict 回环+有效 Report 签名发送 A-2 正向夹具；
// B-1/B-2 仍走原 reportPayload/storeV2 直接打旧核心，函数体保持冻结。
func storeV2Signed(t *testing.T, s *Server, body []byte) (protocol.StoreResult, error) {
	t.Helper()
	var p protocol.StorePayload
	if err := protocol.DecodeRaw(body, &p); err != nil {
		t.Fatalf("解码 store 载荷: %v", err)
	}
	if p.Report == nil {
		t.Fatal("storeV2Signed 只接受携带 Report 的补报")
	}
	work := strings.TrimSpace(p.Work)
	ensureStoreV2Work(t, s.cfg.Store, work, "reasoner")
	source := p.Report.SourceService
	if _, err := s.cfg.Store.DB().Exec(`UPDATE works SET agent_id = ? WHERE id = ?`, source, work); err != nil {
		t.Fatalf("对齐测试 work agent: %v", err)
	}
	signed := admSignStore(t, p, source, reportsig.RoleOwnerTool)
	conn := dialAs(t, context.Background(), s.WsURL(), "session", source)
	frame := t9NewFrame(t, p.Work, p.Report.CallID, "store", spv2.ServiceRef(source), t9Encode(t, signed), nil)
	raw, err := t9Send(t, conn, frame)
	if err != nil {
		return protocol.StoreResult{}, err
	}
	var out protocol.StoreResult
	if err := protocol.DecodeRaw(raw, &out); err != nil {
		t.Fatalf("解码 store 回执: %v", err)
	}
	return out, nil
}
