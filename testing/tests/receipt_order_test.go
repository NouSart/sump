package tests

import (
	"testing"
	"time"
)

// 用模型入口的屏障固定顺序。入口必须在放行模型前拿到受理回执。
func TestMessageAcknowledgedBeforeInference(t *testing.T) {
	r := newTraceRun(t, "trace-receipt")
	const marker = "已具备最终答案"
	const final = "测试答复"
	llm := s4StartLLM(t, "", "", marker, final, true)
	agent, _ := s4StartReasoner(t, r.h, r.center, llm.URL(), "")
	r.h.WaitRosterHas(t, "reasoner", 30*time.Second)
	done := s4SendMessageAsync(t, r.h.DialAs(t, "e2e-boss", agent), r.work, r.work+"-conv", marker, r.h.OwnerCap(t, "e2e-boss"))
	select {
	case <-llm.arrived:
	case <-time.After(15 * time.Second):
		t.Fatal("首轮推理未开始")
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("已落账的用户消息被判失败: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("受理回执仍在等待模型结果")
	}
	r.count(t, `SELECT COUNT(*) FROM messages WHERE work_id=? AND kind='user'`, 1)
	r.count(t, `SELECT COUNT(*) FROM trigger_states WHERE work=? AND trigger_kind='user' AND state='running'`, 1)
	if r.portal.calls() != 0 {
		t.Fatal("尚未出结果，入口已收到答复")
	}
	llm.releaseGate()
	if got := s4WaitDeliver(t, r.portal, 15*time.Second, "模型放行后交付"); got != final {
		t.Fatalf("入口答复异常，长度=%d", len(got))
	}
	s4WaitDeliveryState(t, r.db, r.work, "sent", 10*time.Second)
	s4WaitWorkDone(t, r.db, r.work, 10*time.Second)
	r.count(t, `SELECT COUNT(*) FROM deliveries WHERE work=?`, 1)
	if r.portal.calls() != 1 {
		t.Fatal("入口被重复通知")
	}
}
