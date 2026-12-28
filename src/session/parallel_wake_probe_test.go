package session

import (
	"fmt"
	"github.com/NouSart/sump/protocol"
	"sync"
	"testing"

	"github.com/NouSart/sump/session/store"
	"github.com/NouSart/sump/spv2"
)

// 两个受理句柄同时提交有效终态，检查一组 batch 只产生一次唤醒。
func TestTogetherBatchProbe(t *testing.T) {
	const rounds = 25
	env := startReportEnv(t, "agent-r")
	counts := make(map[int]int)
	for round := 0; round < rounds; round++ {
		work := fmt.Sprintf("trace-same-batch-%02d", round)
		seedReportWork(t, env.st, work, "agent-r")
		var frames [2]struct {
			callID string
			p      protocol.AsyncResultPayload
		}
		for i := range frames {
			callID := seedV2CallWithWake(t, env.st, work, "timer", store.CallWakeBatch)
			item := fmt.Sprintf("ticket-%d", i)
			p := acceptedReport(fmt.Sprintf("a-%d", i), 1)
			p.ItemID = item
			if ack, err := doReport(t, env, work, callID, spv2.ServiceRef("timer"), p); err != nil || !ack.Ledgered {
				t.Fatalf("受理失败: %v", err)
			}
			done := doneReport(fmt.Sprintf("b-%d", i), 2)
			done.ItemID = item
			frames[i].callID, frames[i].p = callID, done
		}
		var wg sync.WaitGroup
		gate := make(chan struct{})
		for _, f := range frames {
			wg.Go(func() {
				<-gate
				if ack, err := doReport(t, env, work, f.callID, spv2.ServiceRef("timer"), f.p); err != nil || !ack.Ledgered {
					t.Errorf("补报失败: %v", err)
				}
			})
		}
		close(gate)
		wg.Wait()
		if t.Failed() {
			return
		}
		var n int
		if err := env.st.DB().QueryRow(`SELECT count(*) FROM trigger_states WHERE work=? AND trigger_kind='report'`, work).Scan(&n); err != nil {
			t.Fatal(err)
		}
		counts[n]++
		for len(env.resumes) > 0 {
			<-env.resumes
		}
		for len(env.resumeCaps) > 0 {
			<-env.resumeCaps
		}
	}
	t.Logf("BATCH rounds=%d none=%d single=%d double=%d", rounds, counts[0], counts[1], counts[2])
	if counts[1] != rounds {
		t.Errorf("预期每轮 batch 只建一个触发，实际分布=%v", counts)
	}
}
