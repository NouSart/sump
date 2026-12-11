package tests

// 硬门：内部服务挂掉后，门面不得假装成功。
// 改用三进程栈（startMemoryStackProcs）取 session/experience 进程句柄。

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/spv2"
)

// callerForFailure 是一个轻量调用 helper，专供 facade_failure 测试。
func callerForFailure(t *testing.T, memoryURL, work, action string, input any) callResult {
	t.Helper()
	conn, err := spv2.Dial(context.Background(), memoryURL)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	call, err := spv2.NewCall(work, spv2.ServiceRef("tester"), spv2.ServiceRef("memory"), action, input)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	resp, err := conn.Call(ctx, call)
	if err != nil {
		return callResult{OK: false, Error: err.Error()}
	}
	return callResult{OK: true, Data: resp.Body}
}

func TestFacadeFailsWhenSessionDown(t *testing.T) {
	sc := startStubCenter(t)
	dir := t.TempDir()
	facadeURL, _, _, sessCmd, _ := startMemoryStackProcs(t, sc.URL(),
		filepath.Join(dir, "memory.db"), filepath.Join(dir, "experience.db"))

	sessCmd.Process.Kill()
	_ = sessCmd.Wait()

	if rp := callerForFailure(t, facadeURL, "w-down", "store", protocol.StorePayload{
		ConversationID: "t1", Work: "w-down", ClientItemID: "tester:down",
		Role: "user", Content: "写不进去",
	}); rp.OK {
		t.Fatal("session 已挂，store 不得成功")
	}
	if rp := callerForFailure(t, facadeURL, "w-down", "context", protocol.ContextRequest{
		Work: "w-down", Trigger: protocol.Trigger{Kind: "user", Item: "1"},
	}); rp.OK {
		t.Fatal("session 已挂，context 不得成功")
	}
}

func TestFacadeFailsWhenExperienceDown(t *testing.T) {
	sc := startStubCenter(t)
	dir := t.TempDir()
	facadeURL, _, _, _, expCmd := startMemoryStackProcs(t, sc.URL(),
		filepath.Join(dir, "memory.db"), filepath.Join(dir, "experience.db"))

	// 先 work_open 登记 work + store 一条消息
	openRP := callerForFailure(t, facadeURL, "w-exp-down", "work_open", protocol.WorkOpenPayload{
		Work: "w-exp-down", ConversationID: "t2", TaskName: "经验挂掉", Boss: "tester",
	})
	if !openRP.OK {
		t.Fatalf("work_open 失败: %s", openRP.Error)
	}
	var opened protocol.WorkOpenResult
	if err := protocol.DecodeRaw(openRP.Data, &opened); err != nil {
		t.Fatalf("work_open 回执解码失败: %v", err)
	}

	storeRP := callerForFailure(t, facadeURL, "w-exp-down", "store", protocol.StorePayload{
		ConversationID: "t2", Work: "w-exp-down", TaskID: opened.TaskID,
		ClientItemID: "tester:exp", Role: "user", Content: "还有记忆吗",
	})
	if !storeRP.OK {
		t.Fatalf("store 失败: %s", storeRP.Error)
	}
	var stored protocol.StoreResult
	if err := protocol.DecodeRaw(storeRP.Data, &stored); err != nil {
		t.Fatalf("store 回执解码失败: %v", err)
	}

	expCmd.Process.Kill()
	_ = expCmd.Wait()

	if rp := callerForFailure(t, facadeURL, "w-exp-down", "context", protocol.ContextRequest{
		Work: "w-exp-down", Trigger: protocol.Trigger{Kind: "user", Item: stored.ItemID},
	}); rp.OK {
		t.Fatal("experience 已挂，context 不得成功")
	}
}
