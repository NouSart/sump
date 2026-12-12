package server

// 旧 M1 resume 处理器（resumeReportLegacy）的纯逻辑测试：来源鉴权、帧头 work 一致性、
// accepted 无事可做、对不上任务时 ignored + 低基数指标、call_id 交叉核对、交付时不分配
// 代写幂等键。S2-2 起原生入口已切换到无状态单步 resumeStep（新路径测试见
// step_resume_test.go）；本文件保留对旧实现的覆盖，供下一小块删除清单核对。

import (
	"errors"
	"strings"
	"testing"

	"github.com/NouSart/sump/protocol"
)

func resumeBody(t *testing.T, p protocol.ResumePayload) []byte {
	t.Helper()
	raw, err := protocol.EncodePayload(p)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func resumePayload(work, item, callID, phase string, final bool) protocol.ResumePayload {
	return protocol.ResumePayload{
		Work:    work,
		Trigger: protocol.Trigger{Kind: "report", Item: "msg-1"},
		Report: &protocol.ResumeReport{
			SourceService: "worker", RemoteItemID: item, CallID: callID,
			Phase: phase, Text: "结果文本", Final: final,
		},
	}
}

// TestResumeRejectsNonSession：来源不是会话服务一律 permission_denied，零副作用。
func TestResumeRejectsNonSession(t *testing.T) {
	s := asyncTestServer()
	st := asyncTestTask(s, "c", "w")
	j := reserveAsync(t, s, st, "call")
	j.memCallID = "call-1"
	if err := s.finishAsync(j, "item", ""); err != nil {
		t.Fatal(err)
	}
	body := resumeBody(t, resumePayload("w", "item", "call-1", "done", true))
	for _, from := range []string{"worker", "frontend", "intruder", ""} {
		out, err := s.resumeReportLegacy(from, "w", body)
		var perm *permissionError
		if out != nil || !errors.As(err, &perm) {
			t.Fatalf("来源 %q 应回 permission_denied: out=%v err=%v", from, out, err)
		}
	}
	if len(st.messages) != 0 || j.final {
		t.Fatal("被拒绝的 resume 产生了副作用")
	}
}

// TestResumeValidatesShape：帧头 work 与载荷不一致、缺 report、非 report 触发都明确报错。
func TestResumeValidatesShape(t *testing.T) {
	s := asyncTestServer()
	good := resumePayload("w", "item", "call-1", "done", true)
	if _, err := s.resumeReportLegacy("session", "other-work", resumeBody(t, good)); err == nil {
		t.Fatal("帧头 work 与载荷不一致应报错")
	}
	noReport := good
	noReport.Report = nil
	if _, err := s.resumeReportLegacy("session", "w", resumeBody(t, noReport)); err == nil {
		t.Fatal("缺 report 摘要应报错")
	}
	wrongKind := good
	wrongKind.Trigger.Kind = "user"
	if _, err := s.resumeReportLegacy("session", "w", resumeBody(t, wrongKind)); err == nil {
		t.Fatal("非 report 触发应报错（M1 只接受补报唤醒）")
	}
}

// TestResumeAcceptedIsNoop：accepted 通知无事可做——不注入、不唤醒、不改任务状态。
func TestResumeAcceptedIsNoop(t *testing.T) {
	s := asyncTestServer()
	st := asyncTestTask(s, "c", "w")
	j := reserveAsync(t, s, st, "call")
	j.memCallID = "call-1"
	if err := s.finishAsync(j, "item", ""); err != nil {
		t.Fatal(err)
	}
	out, err := s.resumeReportLegacy("session", "w", resumeBody(t, resumePayload("w", "item", "call-1", "accepted", false)))
	if err != nil {
		t.Fatal(err)
	}
	m := out.(map[string]any)
	if m["status"] != "accepted" {
		t.Fatalf("accepted 通知应直接回 accepted: %+v", m)
	}
	if _, hasDelivery := m["delivery"]; hasDelivery {
		t.Fatalf("accepted 通知不应有交付动作: %+v", m)
	}
	if len(st.messages) != 0 || j.final || st.gen != 1 {
		t.Fatal("accepted 通知不应注入或推进任务")
	}
}

// TestResumeUnmatchedIgnored：对不上任务（如刚重启）→ ignored，零副作用。
// 低基数指标 +1 的断言在 tests/resume_test.go（指标注册表要服务 Start 后才存在）。
func TestResumeUnmatchedIgnored(t *testing.T) {
	s := asyncTestServer()
	out, err := s.resumeReportLegacy("session", "w", resumeBody(t, resumePayload("w", "no-such-item", "call-1", "done", true)))
	if err != nil {
		t.Fatal(err)
	}
	if out.(map[string]any)["status"] != "ignored" {
		t.Fatalf("对不上任务应回 ignored: %+v", out)
	}
	if len(s.board) != 0 || len(s.asyncJobs) != 0 {
		t.Fatal("ignored 的 resume 不应开任务或造登记")
	}
}

// TestResumeCallIDMismatchIgnored：通知的 call_id 与登记不符 → ignored，不拿别人的结果推进。
func TestResumeCallIDMismatchIgnored(t *testing.T) {
	s := asyncTestServer()
	st := asyncTestTask(s, "c", "w")
	j := reserveAsync(t, s, st, "call")
	j.memCallID = "call-1"
	if err := s.finishAsync(j, "item", ""); err != nil {
		t.Fatal(err)
	}
	out, err := s.resumeReportLegacy("session", "w", resumeBody(t, resumePayload("w", "item", "call-other", "done", true)))
	if err != nil {
		t.Fatal(err)
	}
	if out.(map[string]any)["status"] != "ignored" {
		t.Fatalf("call_id 不符应回 ignored: %+v", out)
	}
	if len(st.messages) != 0 || j.final {
		t.Fatal("call_id 不符的 resume 产生了副作用")
	}
}

// TestResumeDeliversWithoutRelayKeys：终态通知注入黑板；不分配代写幂等键
// （新路径不 relay、不 record——零 store 的端到端断言在 tests/resume_test.go）。
func TestResumeDeliversWithoutRelayKeys(t *testing.T) {
	s := asyncTestServer()
	st := asyncTestTask(s, "c", "w")
	j := reserveAsync(t, s, st, "call")
	j.memCallID = "call-1"
	if err := s.finishAsync(j, "item", ""); err != nil {
		t.Fatal(err)
	}
	out, err := s.resumeReportLegacy("session", "w", resumeBody(t, resumePayload("w", "item", "call-1", "done", true)))
	if err != nil {
		t.Fatal(err)
	}
	m := out.(map[string]any)
	if m["status"] != "accepted" || m["delivery"] != "injected" {
		t.Fatalf("终态通知应注入在跑任务: %+v", m)
	}
	if len(st.messages) != 1 || !strings.Contains(st.messages[0].Content, "结果文本") {
		t.Fatalf("注入内容不符: %+v", st.messages)
	}
	if len(j.reports) != 0 || j.reportSeq != 0 {
		t.Fatalf("新路径不应分配代写幂等键: reports=%v seq=%d", j.reports, j.reportSeq)
	}
	if !j.final {
		t.Fatal("终态通知应标记任务终态")
	}
	// 终态重放：duplicate，不再注入。
	out, err = s.resumeReportLegacy("session", "w", resumeBody(t, resumePayload("w", "item", "call-1", "done", true)))
	if err != nil || out.(map[string]any)["status"] != "duplicate" {
		t.Fatalf("终态重放应回 duplicate: %+v err=%v", out, err)
	}
	if len(st.messages) != 1 {
		t.Fatal("重放不应重复注入")
	}
}
