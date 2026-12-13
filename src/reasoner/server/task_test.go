// 任务判定的直接测试（M2 S2-3 改写为无状态单步口径）。
//
// `task_status` 是收尾门禁的输入：模型说 done 才算 done，说 continue 任务就继续。
// 判定取反会让「继续」被按「已完成」记账（task_finish 发给 session，任务被错误终结）。
// 旧 applyTaskStatus（写黑板 judged* 字段）已删除；解析与拆分等价位置是
// parseStepJudgement / splitStepCalls（step_run.go），判定落账由 step_commit 携带。
// 「已关闭任务不再接受判定」的等价行为：终态 work 的 step_open 不认领
// （TestStepRunNotClaimedNoop 与 tests 包终态闸门用例覆盖）。
package server

import (
	"strings"
	"testing"

	"github.com/NouSart/sump/reasoner/llm"
)

func statusCall(args string) llm.ToolCall {
	return llm.ToolCall{ID: "c1", Type: "function", Function: llm.FunctionCall{Name: "task_status", Arguments: args}}
}

// 判定 done：Status=done，标题跟着改（截断口径同 clampTitle）。
func TestParseStepJudgementDone(t *testing.T) {
	j := parseStepJudgement(statusCall(`{"status":"done","title":"改个名","note":"做完了","silent":true}`))
	if j == nil {
		t.Fatal("done 应算有效判定")
	}
	if j.Status != "done" || j.Title != "改个名" || j.Note != "做完了" || !j.Silent {
		t.Fatalf("判定投影不符: %+v", j)
	}
}

// 判定 continue：算「已判定」，但 Status 必须是 continue —— 这是「任务还没完」的依据。
func TestParseStepJudgementContinue(t *testing.T) {
	j := parseStepJudgement(statusCall(`{"status":"continue"}`))
	if j == nil {
		t.Fatal("continue 也要算有效判定，否则收尾门禁会一直催")
	}
	if j.Status != "continue" {
		t.Fatalf("continue 不能被当成完成: %+v", j)
	}
	if j.Title != "" {
		t.Fatalf("没给 title 时不该改名: %+v", j)
	}
}

// 非法 status / 坏 JSON：不算判定（保守）——缺判定会走 parked(missing_judgement) 催办。
func TestParseStepJudgementRejectsBadInput(t *testing.T) {
	for _, tc := range []struct{ name, args string }{
		{name: "坏 JSON", args: `{`},
		{name: "未知取值", args: `{"status":"maybe"}`},
		{name: "空取值", args: `{}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if j := parseStepJudgement(statusCall(tc.args)); j != nil {
				t.Fatalf("非法输入不能算判定: %+v", j)
			}
		})
	}
}

// splitStepCalls：判定与外部调用分开；多次判定取最后一次**有效**判定；
// 非法判定不生效也不混进外部调用。
func TestSplitStepCallsLastValidWins(t *testing.T) {
	ext := llm.ToolCall{ID: "c2", Type: "function", Function: llm.FunctionCall{Name: "files__save", Arguments: `{}`}}
	judgement, external := splitStepCalls([]llm.ToolCall{
		statusCall(`{"status":"done","title":"先判的"}`),
		ext,
		statusCall(`{"status":"maybe"}`), // 非法：不生效
		statusCall(`{"status":"continue","title":"后判的"}`),
	})
	if judgement == nil || judgement.Status != "continue" || judgement.Title != "后判的" {
		t.Fatalf("应取最后一次有效判定: %+v", judgement)
	}
	if len(external) != 1 || external[0].ID != "c2" {
		t.Fatalf("外部调用应原样分离（判定不混入）: %+v", external)
	}
}

// clampTitle：压成一行、超 24 字截断加省略号。
func TestClampTitle(t *testing.T) {
	if got := clampTitle("  多  个\n空白 "); got != "多 个 空白" {
		t.Fatalf("空白归一化不符: %q", got)
	}
	long := strings.Repeat("字", 30)
	if got := clampTitle(long); len([]rune(got)) != 25 || !strings.HasSuffix(got, "…") {
		t.Fatalf("超长标题应截到 24 字 + 省略号: %q", got)
	}
	if got := clampTitle(""); got != "" {
		t.Fatalf("空标题应保持空: %q", got)
	}
}
