package session

import (
	"context"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/session/store"
)

// judgmentViewFor 按 (work, trigger.kind, trigger.item) 从 local_judgments 权威表现场读取
// 并组装只读投影：仅 kind=="judgment" 且该 work 存在对应 judgment_id 时返回投影，其余
// （非 judgment、未知、空、别 work）一律 nil（省略字段）。修订按 R7 取该 (work, call_id)
// 最新未被取代判断；call_id 为空的判断沿 revises_id 链取链头。读或依据解析失败显式报错。
func (s *Server) judgmentViewFor(ctx context.Context, work, triggerKind, triggerItem string) (*protocol.LocalJudgmentView, error) {
	if triggerKind != protocol.TriggerKindJudgment {
		return nil, nil
	}
	row, found, err := s.cfg.Store.GetJudgment(ctx, work, triggerItem)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, nil
	}
	latest := row
	if row.CallID != "" {
		if l, ok, err := s.cfg.Store.LatestJudgmentForCall(ctx, work, row.CallID); err != nil {
			return nil, err
		} else if ok {
			latest = l
		}
	} else if l, ok, err := s.cfg.Store.LatestJudgmentInChain(ctx, work, row.JudgmentID); err != nil {
		return nil, err
	} else if ok {
		latest = l
	}
	items, err := store.ParseJudgmentBasis(latest.BasisJSON)
	if err != nil {
		return nil, err
	}
	basis := make([]protocol.LocalJudgmentBasis, 0, len(items))
	for _, it := range items {
		basis = append(basis, protocol.LocalJudgmentBasis{
			Category: it.Category, Summary: it.Summary, Ref: it.Ref, At: it.At,
		})
	}
	return &protocol.LocalJudgmentView{
		JudgmentID:        latest.JudgmentID,
		Work:              latest.Work,
		CallID:            latest.CallID,
		Kind:              latest.Kind,
		Producer:          latest.Producer,
		PolicyKey:         latest.PolicyKey,
		PolicyValue:       latest.PolicyValue,
		Basis:             basis,
		Uncertainty:       latest.Uncertainty,
		RecommendedAction: latest.RecommendedAction,
		RevisesID:         latest.RevisesID,
		CreatedAt:         latest.CreatedAt,
	}, nil
}

func (s *Server) attachStepOpenJudgment(ctx context.Context, work, kind, item string, resp *protocol.StepOpenResponse) error {
	view, err := s.judgmentViewFor(ctx, work, kind, item)
	if err != nil {
		return err
	}
	resp.Judgment = view
	return nil
}

func (s *Server) attachContextJudgment(ctx context.Context, work, kind, item string, resp *protocol.ContextResponse) error {
	view, err := s.judgmentViewFor(ctx, work, kind, item)
	if err != nil {
		return err
	}
	resp.Judgment = view
	return nil
}
