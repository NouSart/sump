package server

// message（spec §7.1）：统一的人类/agent 消息入口。
// 权限矩阵（§6.5）：human 必须 authority=owner；agent 必须 authority=none，且只能回复
// 已有进行中的任务（同 work/participant）；runtime/owner 不能冒充 agent 发消息。

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/spv2"
)

func (s *Server) message(ctx context.Context, from spv2.Ref, trace string, body []byte) (any, error) {
	var p protocol.MessagePayload
	if err := protocol.DecodeRaw(body, &p); err != nil {
		return nil, err
	}
	if strings.TrimSpace(p.Text) == "" {
		return nil, errors.New("message: text 必填")
	}
	switch from.Kind {
	case "human":
		if from.Authority != spv2.AuthorityOwner {
			return nil, &permissionError{msg: fmtMessageDenied(from, "human 必须带 authority=owner")}
		}
		// 人类消息走唯一主链（没有第二套入口）。
		return s.humanMessage(ctx, from.ID, trace, p)
	case "service":
		// 入口服务是人类的代理：service + authority=none + sender 必填，才能进人类主链；
		// 结果归属方 = 入口服务（from），deliver 沿 from 回去。
		if from.Authority != spv2.AuthorityNone {
			return nil, &permissionError{msg: fmtMessageDenied(from, "service authority 必须是 none")}
		}
		if p.Sender == nil {
			return nil, &permissionError{msg: fmtMessageDenied(from, "service 必须带 sender（入口不能冒充人类）")}
		}
		return s.humanMessage(ctx, from.ID, trace, p)
	case "agent":
		if from.Authority != spv2.AuthorityNone {
			return nil, &permissionError{msg: fmtMessageDenied(from, "agent 的 message 永远 authority=none")}
		}
		// A2A（M2 S2-2）：经 session 队列入队，并 wake{kind:message} 唤醒目标 work
		// （原来只在开任务时领取、从不唤醒）。目标 work 为空时落到当前链路的 work。
		target := p.Work
		if target == "" {
			target = trace
		}
		bodyRef, err := s.postA2AMessage(ctx, target, p.Text, trace)
		if err != nil {
			return nil, err
		}
		s.wakeA2A(ctx, target, bodyRef)
		return map[string]any{"status": "accepted", "queued": true}, nil
	default:
		return nil, &permissionError{msg: fmtMessageDenied(from, "message 只接受 human/service/agent")}
	}
}

func fmtMessageDenied(from spv2.Ref, why string) string {
	return fmt.Sprintf("message: 拒绝来源 %s:%s（%s）", from.Kind, from.ID, why)
}
