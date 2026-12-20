package session

import (
	"context"
	"testing"

	"github.com/NouSart/sump/session/store"
	"github.com/NouSart/sump/spv2"
)

// 单测不经过原生网络入口，模拟回执后的同步收尾，便于核对通知与失败计数。
func finishReceipt[T any](out T, notify func(), err error) (T, error) {
	if err == nil && notify != nil {
		notify()
	}
	return out, err
}

func (s *Server) wake(ctx context.Context, body []byte, c caller) (any, error) {
	return finishReceipt(s.prepareWake(ctx, body, c))
}

func (s *Server) reportResult(ctx context.Context, call *spv2.Call) (reportResultReceipt, error) {
	return finishReceipt(s.prepareReport(ctx, call))
}

func TestUserReceiptRollbackAndReplay(t *testing.T) {
	env := startReportEnv(t, "agent-r")
	const work = "user-receipt"
	seedReportWork(t, env.st, work, "agent-r")
	ctx, db := context.Background(), env.st.DB()
	if err := env.st.SetWorkCapToken(ctx, work, testCapTokenA); err != nil {
		t.Fatal(err)
	}
	body := userWakePayload(work, "frontend:u1", "测试入账")
	c := testCaller(work, spv2.ServiceRef("frontend"))
	c.token = testCapTokenB
	before := countStoreV2Rows(t, env.st, "SELECT count(*) FROM messages")
	if _, err := db.Exec(`CREATE TRIGGER deny_user_trigger BEFORE INSERT ON trigger_states
		WHEN NEW.trigger_kind='user' BEGIN SELECT RAISE(ABORT,'test user trigger failure'); END`); err != nil {
		t.Fatal(err)
	}
	if _, notify, err := env.srv.prepareStore(&body, c); err == nil || notify != nil {
		t.Fatal("用户触发登记失败时不应确认受理或通知推理服务")
	}
	if countStoreV2Rows(t, env.st, "SELECT count(*) FROM messages") != before ||
		countStoreV2Rows(t, env.st, "SELECT count(*) FROM trigger_states") != 0 ||
		capTokenOf(t, env.srv, work) != testCapTokenA {
		t.Fatal("回滚后仍有部分用户消息、触发或授权变更")
	}
	assertNoResume(t, env)
	if _, err := db.Exec("DROP TRIGGER deny_user_trigger"); err != nil {
		t.Fatal(err)
	}
	out, notify, err := env.srv.prepareStore(&body, c)
	if err != nil || out.Deduped || out.ItemID == "" || notify == nil {
		t.Fatalf("重提未成功: %+v, %v", out, err)
	}
	state, _, err := env.st.GetTriggerState(ctx, work, "user", out.ItemID)
	if err != nil || state != store.TriggerStatePending || capTokenOf(t, env.srv, work) != testCapTokenB {
		t.Fatalf("发送通知前，消息和触发应已提交: %q, %v", state, err)
	}
	assertNoResume(t, env)
	notify()
	if got := waitResume(t, env); got.Trigger.Item != out.ItemID {
		t.Fatal("唤醒未指向刚提交的消息")
	}
	c.token = testCapTokenA
	again, resend, err := env.srv.prepareStore(&body, c)
	if err != nil || !again.Deduped || again.ItemID != out.ItemID || resend != nil ||
		capTokenOf(t, env.srv, work) != testCapTokenB ||
		countStoreV2Rows(t, env.st, "SELECT count(*) FROM messages") != before+1 {
		t.Fatalf("重复请求不应再次入账、唤醒或替换授权: %+v, %v", again, err)
	}
}
