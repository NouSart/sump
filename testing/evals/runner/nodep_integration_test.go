package runner

// 这一条钉住评测器对「入口动作当场报错」的处理（真进程，-short 可跳过）。
//
// nodep（testing/evals/dataset/nodep.jsonl）故意不起 session：reasoner 在 message 上
// 立刻回错误，同时把「本轮推理失败（未能开始）」deliver 给结果归属方。评测器若因为
// message 报错就提前 return，就既采不到这条告知、也不跑终态断言——failure_notified
// 永远是假。断言本身没错，错的是采集半途而废。
//
// 判定口径不变：failure_notified 仍由 boss 收到的文本里是否出现失败通知决定
// （isFailureNotice），delivered 仍只看"是否有正常答复"。

import (
	"path/filepath"
	"testing"

	"github.com/NouSart/sump/evals/dataset"
	"github.com/NouSart/sump/evals/fakeopenai"
)

func TestNodepEntryFailureStillJudged(t *testing.T) {
	if testing.Short() {
		t.Skip("-short：跳过需要真进程的用例")
	}
	root := repoRootForTest(t)
	bins, err := BuildBinariesCached(root, filepath.Join(root, "data", "evals", "bin"),
		[]string{"settings-center", "session", "experience", "reasoner"}, false)
	if err != nil {
		t.Fatalf("编译服务失败: %v", err)
	}

	tasks, err := dataset.Load(filepath.Join(root, "testing", "evals", "dataset", "nodep.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if len(tasks) != 1 {
		t.Fatalf("nodep 数据集应有 1 条任务，实际 %d", len(tasks))
	}
	task := tasks[0]

	// 剧本是空的：入口就失败，一轮 LLM 都不该被调到。
	fake, err := fakeopenai.New(fakeopenai.Script{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer fake.Close()

	stack, err := StartStack(StackOptions{
		Dir:         t.TempDir(),
		Bin:         bins,
		LLMBase:     fake.URL(),
		SkipSession: true,
	})
	if err != nil {
		t.Fatalf("起栈失败: %v", err)
	}
	defer stack.Close()

	res := RunTask(stack, fake, task, 1, "nodep-session-t1-selftest")

	// 入口报错是预期事实，且必须留作证据（不能静默吞掉）。
	if res.EntryError == "" {
		t.Fatalf("session 缺席时入口应报错，实际没记下错误: %+v", res)
	}
	if res.Hops != 0 {
		t.Fatalf("入口失败时不该调用 LLM，实际 %d 跳", res.Hops)
	}
	// 失败告知不是交付：两者必须分开统计，否则一次失败会被记成"成功交付"。
	if res.Delivered {
		t.Fatalf("失败通知不该算成交付，实际答复: %v", res.Answer)
	}
	if !res.FailureNotified {
		t.Fatalf("入口方应收到失败告知，实际交付=%v 原因=%q", res.Deliver, res.FailReason)
	}
	if !res.Success {
		t.Fatalf("nodep（delivered=false + failure_notified=true）应判通过: %+v", res)
	}
	if res.WallMS > int64(task.Budget.MaxWallMS) {
		t.Fatalf("采集超出用例预算：%dms > %dms", res.WallMS, task.Budget.MaxWallMS)
	}
}
