package server

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log"
	"strings"
	"testing"

	"github.com/NouSart/sump/batch/store"
	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/protocol/reportsig"
	"github.com/NouSart/sump/spv2"
)

func encodedStatus(t *testing.T, status string) []byte {
	t.Helper()
	raw, err := protocol.EncodePayload(map[string]string{"status": status})
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestClassifyReportReplyTable(t *testing.T) {
	recorded := encodedStatus(t, "recorded")
	duplicate := encodedStatus(t, "duplicate")
	recordedWithFuture, err := protocol.EncodePayload(map[string]any{"status": "recorded", "future_field": map[string]any{"x": 1}})
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name         string
		raw          []byte
		err          error
		wantState    string
		wantConflict bool
		wantReason   string
	}{
		{"recorded", recorded, nil, store.ReportStateConfirmed, false, ""},
		{"duplicate", duplicate, nil, store.ReportStateConfirmed, false, ""},
		{"recorded ignores unknown fields", recordedWithFuture, nil, store.ReportStateConfirmed, false, ""},
		{"empty ok reply", nil, nil, store.ReportStateUnconfirmed, false, "为空"},
		{"malformed ok reply", []byte{0xc1}, nil, store.ReportStateUnconfirmed, false, "畸形"},
		{"trailing garbage", append(append([]byte(nil), recorded...), 0xc1), nil, store.ReportStateUnconfirmed, false, "畸形"},
		{"second msgpack value", append(append([]byte(nil), recorded...), recorded...), nil, store.ReportStateUnconfirmed, false, "畸形"},
		{"unknown outer status accepted", encodedStatus(t, "accepted"), nil, store.ReportStateUnconfirmed, false, "未明确"},
		{"unknown outer status error", encodedStatus(t, "error"), nil, store.ReportStateUnconfirmed, false, "未明确"},
		{"network error", nil, errors.New("connection reset by peer"), store.ReportStateUnconfirmed, false, "connection reset"},
		{"timeout", nil, fmt.Errorf("call: %w", context.DeadlineExceeded), store.ReportStateUnconfirmed, false, "deadline exceeded"},
		{"invalid_argument", nil, spv2.ErrCode(spv2.CodeInvalidArgument, "坏载荷", false, nil), store.ReportStateFailed, false, "invalid_argument"},
		{"not_found", nil, spv2.ErrCode(spv2.CodeNotFound, "任务不存在", false, nil), store.ReportStateFailed, false, "not_found"},
		{"conflict", nil, spv2.ErrCode(spv2.CodeConflict, "seq 占用", false, nil), store.ReportStateFailed, true, "conflict"},
		{"permission_denied", nil, spv2.ErrCode(spv2.CodePermissionDenied, "不是受理方", false, nil), store.ReportStateFailed, false, "permission_denied"},
		{"not_supported", nil, spv2.ErrCode(spv2.CodeNotSupported, "不支持", false, nil), store.ReportStateFailed, false, "not_supported"},
		{"stalled", nil, spv2.ErrCode(spv2.CodeStalled, "停住", false, nil), store.ReportStateFailed, false, "stalled"},
		{"wrapped hard rejection", nil, fmt.Errorf("wrapped: %w", spv2.ErrCode(spv2.CodeInvalidArgument, "坏", false, nil)), store.ReportStateFailed, false, "invalid_argument"},
		{"retryable unavailable", nil, spv2.ErrCode(spv2.CodeUnavailable, "稍后", true, nil), store.ReportStateUnconfirmed, false, "unavailable"},
		{"retryable internal", nil, spv2.ErrCode(spv2.CodeInternal, "内部", true, nil), store.ReportStateUnconfirmed, false, "internal"},
		{"retryable hard-code flag wins", nil, spv2.ErrCode(spv2.CodeInvalidArgument, "可重试标记", true, nil), store.ReportStateUnconfirmed, false, "invalid_argument"},
		{"nonretryable unavailable unknown", nil, spv2.ErrCode(spv2.CodeUnavailable, "不可用", false, nil), store.ReportStateUnconfirmed, false, "unavailable"},
		{"nonretryable internal unknown", nil, spv2.ErrCode(spv2.CodeInternal, "内部", false, nil), store.ReportStateUnconfirmed, false, "internal"},
		{"deadline unknown", nil, spv2.ErrCode(spv2.CodeDeadlineExceeded, "超时", false, nil), store.ReportStateUnconfirmed, false, "deadline_exceeded"},
		{"resource unknown", nil, spv2.ErrCode(spv2.CodeResourceExhausted, "满", false, nil), store.ReportStateUnconfirmed, false, "resource_exhausted"},
		{"cancelled unknown", nil, spv2.ErrCode(spv2.CodeCancelled, "取消", false, nil), store.ReportStateUnconfirmed, false, "cancelled"},
		{"unknown outer code", nil, spv2.ErrCode("verification_pending", "未定语义", false, nil), store.ReportStateUnconfirmed, false, "verification_pending"},
		{"key error never failed", nil, spv2.ErrCode("key_unknown", "未知发送方", false, nil), store.ReportStateUnconfirmed, false, "key_unknown"},
		{"unknown class overrides known code", nil, spv2.ErrCode(spv2.CodePermissionDenied, "核验未定", false, map[string]any{"class": "unknown"}), store.ReportStateUnconfirmed, false, "permission_denied"},
		{"unknown reason overrides known code", nil, spv2.ErrCode(spv2.CodePermissionDenied, "核验未定", false, map[string]any{"reason": "signer_unknown"}), store.ReportStateUnconfirmed, false, "permission_denied"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := classifyReportReply(tc.raw, tc.err)
			if got.State != tc.wantState || got.Conflict != tc.wantConflict {
				t.Fatalf("分类不符: got=%+v want state=%s conflict=%v", got, tc.wantState, tc.wantConflict)
			}
			if tc.wantReason != "" && !strings.Contains(got.Reason, tc.wantReason) {
				t.Fatalf("原因应包含 %q，实际 %q", tc.wantReason, got.Reason)
			}
			if tc.wantState == store.ReportStateConfirmed && got.Reason != "" {
				t.Fatalf("明确成功不应带错误原因: %+v", got)
			}
		})
	}
}

func TestEncodeSignedReportMatchesPayloadAndVerifies(t *testing.T) {
	s := New(Config{Name: "batch", DBPath: t.TempDir() + "/unused.db", KeyFile: "-"}, log.New(io.Discard, "", 0))
	meta := reportMeta{
		jobID: "job-1", work: "w-report", callID: "call-1", target: "session",
		phase: "failed", text: "批量失败：1 项\n第一行\n第二行", final: true,
	}
	raw, body, err := s.encodeSignedReport(meta, 7)
	if err != nil {
		t.Fatalf("签一次编码一次失败: %v", err)
	}
	var p protocol.AsyncResultPayload
	if err := protocol.DecodeRaw(body, &p); err != nil {
		t.Fatalf("固定字节不是合法 AsyncResultPayload: %v", err)
	}
	if p.ReportID != raw || raw == "" || p.ReportSeq != 7 || p.ItemID != meta.jobID || p.Phase != meta.phase ||
		p.Text != meta.text || p.Final != meta.final {
		t.Fatalf("签名字段与最终载荷不一致: id=%s seq=%d payload=%+v", raw, 7, p)
	}
	pub, err := base64.RawURLEncoding.DecodeString(s.PublicKey())
	if err != nil {
		t.Fatal(err)
	}
	env := reportsig.Envelope{SigAlg: p.SigAlg, SignerKeyFP: p.SignerKeyFP, Sig: p.Sig}
	if err := reportsig.Verify(pub, reportsig.RawFields{
		Work: meta.work, CallID: meta.callID, SourceService: s.cfg.Name,
		ReportID: p.ReportID, ReportSeq: int64(p.ReportSeq), RemoteItemID: p.ItemID,
		RawPhase: p.Phase, Final: p.Final, Text: p.Text, Data: p.Data,
	}, reportsig.RoleOwnerTool, env); err != nil {
		t.Fatalf("批服务自签载荷验签失败: %v", err)
	}
	bad := meta
	bad.callID = "other-call"
	if err := reportsig.Verify(pub, reportsig.RawFields{
		Work: bad.work, CallID: bad.callID, SourceService: s.cfg.Name,
		ReportID: p.ReportID, ReportSeq: int64(p.ReportSeq), RemoteItemID: p.ItemID,
		RawPhase: p.Phase, Final: p.Final, Text: p.Text, Data: p.Data,
	}, reportsig.RoleOwnerTool, env); err == nil {
		t.Fatal("换 call_id 后同一签名必须验不过")
	}

	otherID, otherBody, err := s.encodeSignedReport(meta, 7)
	if err != nil {
		t.Fatal(err)
	}
	if otherID == raw || string(otherBody) == string(body) {
		t.Fatalf("即使载荷字段相同，不同报告的 report_id 与编码字节也不应复用: id=%s", otherID)
	}
}
