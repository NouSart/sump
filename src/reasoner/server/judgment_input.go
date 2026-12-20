package server

import (
	"fmt"
	"strings"

	"github.com/NouSart/sump/protocol"
)

const judgmentSuggestionMarker = "【L4 建议｜session 本地判断】"

func formatJudgmentSuggestion(view *protocol.LocalJudgmentView) (string, bool) {
	if view == nil {
		return "", false
	}

	var facts strings.Builder
	writeFact := func(label, value string) {
		if value = strings.TrimSpace(value); value != "" {
			fmt.Fprintf(&facts, "%s：%s\n", label, value)
		}
	}
	writeFact("判断 ID（judgment_id）", view.JudgmentID)
	writeFact("工作（work）", view.Work)
	writeFact("调用（call_id）", view.CallID)
	writeFact("判断类别（kind）", view.Kind)
	writeFact("生成方（producer）", view.Producer)
	writeFact("策略键（policy_key）", view.PolicyKey)
	writeFact("策略值（policy_value）", view.PolicyValue)
	writeFact("修订自（revises_id）", view.RevisesID)
	writeFact("创建时间（created_at）", view.CreatedAt)

	var basis strings.Builder
	for _, item := range view.Basis {
		category := strings.TrimSpace(item.Category)
		summary := strings.TrimSpace(item.Summary)
		ref := strings.TrimSpace(item.Ref)
		at := strings.TrimSpace(item.At)
		if category == "" && summary == "" && ref == "" && at == "" {
			continue
		}
		if category == "" {
			category = "未分类"
		}
		fmt.Fprintf(&basis, "- 类别（category）：%s", category)
		if summary != "" {
			fmt.Fprintf(&basis, "；说明（summary）：%s", summary)
		}
		if ref != "" {
			fmt.Fprintf(&basis, "；引用（ref）：%s", ref)
		}
		if at != "" {
			fmt.Fprintf(&basis, "；时间（at）：%s", at)
		}
		basis.WriteString("\n")
	}

	if facts.Len() == 0 && basis.Len() == 0 {
		return "", false
	}

	uncertainty := strings.TrimSpace(view.Uncertainty)
	if uncertainty == "" {
		uncertainty = "未提供"
	}
	action := strings.TrimSpace(view.RecommendedAction)
	if action == "" {
		action = "未提供（请仅依据已核实的证据决定下一步）"
	}

	var b strings.Builder
	b.WriteString(judgmentSuggestionMarker)
	b.WriteString("\n性质：这是 session 的本地判断，只是供参考的 L4 建议，不是工具终态或工具报告，也不是执行失败或结果不会再送达的证明。\n")
	b.WriteString(facts.String())
	fmt.Fprintf(&b, "不确定性（uncertainty）：%s\n", uncertainty)
	fmt.Fprintf(&b, "建议动作（recommended_action）：%s\n", action)
	b.WriteString("依据来源（basis）：\n")
	if basis.Len() > 0 {
		b.WriteString(basis.String())
	} else {
		b.WriteString("- 未提供依据条目\n")
	}
	b.WriteString("边界：不要仅凭本建议把调用当成工具已失败，也不要自动重试或重放有副作用的操作；可根据已核实的证据正常回复、等待查证或请求人工。")
	return b.String(), true
}
