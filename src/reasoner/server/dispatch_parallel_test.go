package server

import (
	"context"
	"fmt"
	"log"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/reasoner/llm"
	"github.com/NouSart/sump/spv2"
)

func TestDispatchSlowAcceptance(t *testing.T) {
	for _, recovering := range []bool{false, true} {
		t.Run(map[bool]string{false: "first", true: "redispatch"}[recovering], func(t *testing.T) {
			const total = 64
			const limit = 4
			env := startStepEnv(t, stepEnvOpts{})
			env.s.setToolConcurrency(limit)
			open := stepReasonOpen()
			var calls []llm.ToolCall
			for i := 1; i <= total; i++ {
				name, action := "worker", "run"
				if i == total {
					name, action = "files", "save"
				}
				tc := stepToolCall(name+"__"+action, `{}`)
				tc.ID = fmt.Sprintf("tc-%d", i)
				calls = append(calls, tc)
				if recovering {
					open.Phase = "redispatch"
					item := protocol.RedispatchItem{CallID: fmt.Sprintf("call-%d", i), Service: name, Action: action, Input: []byte{0x80}, Sync: i == total}
					if !item.Sync {
						item.RetrySinceMS = time.Now().Add(-time.Second).UnixMilli()
						item.RetryUntilMS = time.Now().Add(time.Minute).UnixMilli()
					}
					open.Redispatch = append(open.Redispatch, item)
				}
			}
			env.fake.Replies = []llm.Message{{Role: "assistant", ToolCalls: calls}}
			env.sess.mu.Lock()
			env.sess.openResp = open
			if recovering {
				env.sess.prepaid = map[string]bool{}
				for _, item := range open.Redispatch {
					if !item.Sync {
						env.sess.prepaid[item.CallID] = true
					}
				}
			}
			env.sess.remaining = spv2.Remaining{ToolCalls: total}
			env.sess.mu.Unlock()
			var active, peak atomic.Int32
			slow := make(chan struct{})
			release := make(chan struct{})
			var once sync.Once
			unblock := sync.OnceFunc(func() { close(release) })
			defer unblock()
			env.worker.mu.Lock()
			env.worker.beforeReply = func(ctx context.Context, id string) {
				n := active.Add(1)
				defer active.Add(-1)
				for p := peak.Load(); p < n && !peak.CompareAndSwap(p, n); p = peak.Load() {
				}
				if id == "call-1" {
					once.Do(func() { close(slow) })
					select {
					case <-release:
					case <-ctx.Done():
					}
				}
			}
			env.worker.mu.Unlock()
			end := make(chan error, 1)
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			go func() {
				out, err := env.s.stepRun(ctx, "w-step", protocol.Trigger{Kind: "user", Item: "msg-1"})
				if err == nil && out["status"] != "calls" {
					err = fmt.Errorf("单步结果 %v", out)
				}
				end <- err
			}()
			select {
			case <-slow:
			case err := <-end:
				t.Fatalf("首项未进入受理等待: %v", err)
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			deadline := time.Now().Add(4 * time.Second)
			for time.Now().Before(deadline) {
				if len(env.worker.framesSnapshot()) == total-1 && len(env.sess.snapshot().reports) == 1 {
					break
				}
				time.Sleep(5 * time.Millisecond)
			}
			fast := len(env.worker.framesSnapshot()) - 1
			syncReports := len(env.sess.snapshot().reports)
			t.Logf("首项未回执时: 其他异步已抵达 %d/%d, 同步补报 %d/1, 峰值 %d (上限 %d)", fast, total-2, syncReports, peak.Load(), limit)
			unblock()
			select {
			case err := <-end:
				if err != nil {
					t.Fatal(err)
				}
			case <-ctx.Done():
				t.Fatal("解除慢受理后本步没有收口")
			}
			snap := env.sess.snapshot()
			wantCharges := total
			if recovering {
				wantCharges = 1 // 异步项已扣过，仅同步项需要首次扣减。
				if len(snap.completes) != 1 {
					t.Fatalf("恢复收口次数 = %d", len(snap.completes))
				}
			}
			if len(snap.charges) != wantCharges || len(snap.reports) != 1 || snap.reports[0].CallID != "call-64" {
				t.Fatalf("租约扣减 %d/%d, 同步补报 %d/1", len(snap.charges), wantCharges, len(snap.reports))
			}
			if fast != total-2 || syncReports != 1 || peak.Load() > limit {
				t.Error("慢回执阻塞独立调用，或派发超过并发上限")
			}
			seen := map[string]bool{}
			for _, f := range append(env.worker.framesSnapshot(), env.files.framesSnapshot()...) {
				if seen[f.CallID] || f.IdempotencyKey != f.CallID || f.Work != "w-step" || f.ReportTo == nil || f.ReportTo.ID != "session" {
					t.Fatalf("调用重复或帧头错配: %q", f.CallID)
				}
				seen[f.CallID] = true
			}
			if len(seen) != total {
				t.Fatalf("实际派发 %d/%d", len(seen), total)
			}
		})
	}
}

// 用屏障占满全部名额再取消。独立的另一步仍能收口，取消后排队项不会被启动。
func TestToolBatchBoundAndCancel(t *testing.T) {
	for _, tc := range []struct{ limit, want int }{{1, 1}, {4, 4}, {0, 10}, {-1, 16}} {
		t.Run(fmt.Sprint(tc.limit), func(t *testing.T) {
			const count = 16
			s := &Server{logger: log.Default()}
			s.setToolConcurrency(tc.limit)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			var started atomic.Int32
			full, done := make(chan struct{}), make(chan struct{})
			go func() {
				defer close(done)
				s.runToolBatch(ctx, "blocked", count, func(int) {
					if started.Add(1) == int32(tc.want) {
						close(full)
					}
					<-ctx.Done()
				})
			}()
			select {
			case <-full:
			case <-ctx.Done():
				t.Fatalf("名额未用满: %d/%d", started.Load(), tc.want)
			}
			var other atomic.Int32
			s.runToolBatch(ctx, "independent", count, func(i int) {
				if i == 0 {
					panic("模拟单项异常")
				}
				other.Add(1)
			})
			cancel()
			<-done
			if int(started.Load()) != tc.want || other.Load() != count-1 {
				t.Fatalf("已启动 %d/%d，独立批次完成 %d/%d", started.Load(), tc.want, other.Load(), count-1)
			}
		})
	}
}
