package session

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/session/store"
	"github.com/NouSart/sump/spv2"
)

// owner_status 可以比 report_result 先到。执行端说已经完成，不能替代实际结果。
func TestOwnerStatusBeforeBatchResults(t *testing.T) {
	for _, arrived := range []int{0, 1, 2} {
		t.Run(fmt.Sprintf("arrived_%d", arrived), func(t *testing.T) {
			const work = "status-first"
			ctx := context.Background()
			env := startReportEnv(t, "agent-r")
			seedReportWork(t, env.st, work, "agent-r")
			owner := spv2.ServiceRef("timer")
			var rows []store.CallRow
			for i := 0; i < 2; i++ {
				id := seedV2CallWithWake(t, env.st, work, owner.ID, store.CallWakeBatch)
				start := acceptedReport(fmt.Sprintf("start-%d", i), 1)
				start.ItemID = fmt.Sprintf("remote-%d", i)
				if _, err := doReport(t, env, work, id, owner, start); err != nil {
					t.Fatal(err)
				}
				row, err := env.st.GetCall(ctx, id)
				if err != nil {
					t.Fatal(err)
				}
				rows = append(rows, row)
				env.srv.mergeOwnerExec(ctx, row, protocol.OwnerExecDone, nil)
			}
			check := func(refs, triggers, missing int) {
				t.Helper()
				for query, want := range map[string]int{
					`SELECT count(*) FROM calls WHERE exec_state='done'`:                                                     2,
					`SELECT count(*) FROM calls WHERE result_ref<>''`:                                                        refs,
					`SELECT count(*) FROM report_receipts WHERE final=1`:                                                     refs,
					`SELECT count(*) FROM trigger_states WHERE trigger_kind='report'`:                                        triggers,
					`SELECT count(*) FROM messages WHERE json_valid(meta) AND json_extract(meta,'$.phase')='report_missing'`: 0,
					`SELECT count(*) FROM local_judgments WHERE revises_id IS NULL AND kind='wait_expired'`:                  missing,
					`SELECT count(*) FROM trigger_states WHERE trigger_kind='judgment'`:                                      missing,
				} {
					if got := countStoreV2Rows(t, env.st, query); got != want {
						t.Fatalf("%s: 得到 %d，期望 %d", query, got, want)
					}
				}
			}
			send := func(i int) {
				t.Helper()
				done := doneReport(fmt.Sprintf("final-%d", i), 2)
				done.ItemID = fmt.Sprintf("remote-%d", i)
				got, err := doReport(t, env, work, rows[i].ID, owner, done)
				if err != nil || !got.Ledgered {
					t.Fatalf("结果未入账: %+v %v", got, err)
				}
				// 一次较早发出的状态查询在真正的结果之后返回。
				env.srv.mergeOwnerExec(ctx, rows[i], protocol.OwnerExecDone, nil)
			}
			check(0, 0, 0)
			for i := 0; i < arrived; i++ {
				send(i)
				check(i+1, i, 0)
			}
			env.srv.reconcileOverdueCalls(ctx, time.Now(), nil)
			check(arrived, arrived/2, 0)
			for i := 0; i < 2; i++ {
				env.srv.reconcileOverdueCalls(ctx, time.Now().Add(2*time.Hour), nil)
				check(arrived, arrived/2, 2-arrived)
			}
			// 每个未收到的结果独立登记本地判断。若全部到达，只产生一个批次通知。
			for i := 0; i < 2-arrived+arrived/2; i++ {
				waitResume(t, env)
			}
			assertNoResume(t, env)
			// 分别覆盖工作已完成和工作仍活跃时更正缺失结果。
			if arrived == 0 {
				if err := env.st.UpdateStatus(ctx, work, spv2.WorkDone); err != nil {
					t.Fatal(err)
				}
			}
			for i := arrived; i < 2; i++ {
				send(i)
			}
			check(2, arrived/2, 2-arrived)
			if n := countStoreV2Rows(t, env.st, "SELECT count(*) FROM local_judgments WHERE revises_id IS NOT NULL"); n != 2-arrived {
				t.Fatalf("修订数 %d，期望 %d", n, 2-arrived)
			}
			assertNoResume(t, env)
		})
	}
}
