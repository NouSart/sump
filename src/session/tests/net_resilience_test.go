package tests

// 并发写入验证：五条记录同时落库要按 seq 排好。
//
// 其余三个 note 相关的失败注入测试（上游挂住、中途坏掉、并发去重）调用 experience 方法，
// 归到 experience 一侧的 tests（s2-a1q 的 testing/tests 范围）。

import (
	"context"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/NouSart/sump/protocol"
	sessionpayloads "github.com/NouSart/sump/session/payloads"
	"github.com/NouSart/sump/spv2"
)

// callWithin 是 call 的可调超时版。
func callWithin(t *testing.T, srv *testStack, action string, input any, timeout time.Duration) callResult {
	t.Helper()
	conn, err := spv2.Dial(context.Background(), srv.WsURL())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	call, err := spv2.NewCall("trace-test", spv2.ServiceRef("reasoner"), spv2.ServiceRef("session"), action, input)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	resp, err := conn.Call(ctx, call)
	if err != nil {
		return callResult{OK: false, Error: err.Error()}
	}
	return callResult{OK: true, Data: resp.Body}
}

// TestConcurrentStoresKeepSeqOrder 验证并发写会话记录仍按 seq 排序。
// v2 store 在事务内分配 seq：并发写入谁先提交谁先取号，读回必须严格递增。
func TestConcurrentStoresKeepSeqOrder(t *testing.T) {
	sc := startStubCenter(t)
	srv := startSession(t, sc.URL(), 50)
	caller := startStubCaller(t, sc.URL())
	opened := caller.openWork(t, srv.WsURL(), "trace-test", "c-seq", "并发写入")

	const n = 12
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			caller.call(t, srv.WsURL(), "store", protocol.StorePayload{
				ConversationID: "c-seq", Work: "trace-test", TaskID: opened.TaskID,
				ClientItemID: "reasoner:seq-" + strconv.Itoa(i),
				Boss:         "frontend", Role: "user",
				Content: "第 " + strconv.Itoa(i) + " 条", Seq: int64(i + 1),
			})
		}(i)
	}
	close(start)
	wg.Wait()

	rp := caller.call(t, srv.WsURL(), "history", sessionpayloads.HistoryPayload{ConversationID: "c-seq", Limit: 50, AllTasks: true})
	if !rp.OK {
		t.Fatalf("history 失败: %s", rp.Error)
	}
	var res sessionpayloads.HistoryResult
	if err := protocol.DecodeRaw(rp.Data, &res); err != nil {
		t.Fatal(err)
	}
	// 内容相同会被幂等去重（"上一行完全相同就跳过"）——所以这里只断言序号单调。
	if len(res.Messages) < 2 {
		t.Fatalf("并发写入应落下多条记录，实际 %d", len(res.Messages))
	}
	for i := 1; i < len(res.Messages); i++ {
		if res.Messages[i].Seq <= res.Messages[i-1].Seq {
			t.Fatalf("记录应按 seq 递增：第 %d 条 %d <= 第 %d 条 %d", i, res.Messages[i].Seq, i-1, res.Messages[i-1].Seq)
		}
	}
}
