package server

// message（spec §7.1）：统一的人类/agent 消息入口。
//
// 授权只看「连接身份 + 账本事实」（第四步 B4），帧里自带的 authority 不再参与任何判定：
//   - human / service（入口服务代人类发言）：发送方必须是这条链路的入口——账本事实
//     「work.entry == 身份」。首次消息时 work 还不存在，入口由 work_open 按既有约定
//     （boss = 发送方身份）登记，所以判定放在 work_open 之后按**登记结果**核对；
//     不符则本轮不启动（消息不落库），并按既有入口失败口径通知结果归属方。
//   - agent：A2A 消息入队并唤醒目标 work（身份必须非匿名）。
//
// 群聊「只记录不推理」等策略在入口服务侧，本入口不重复判断。

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/spv2"
)

// message 是 message method 的共享实现：from 是帧头归属（kind 说明代谁发言），
// ident 是连接身份（骨架 s.Caller 给的 id：严格模式下由 hello 验签得到），
// token 是入站帧 cap 的原文（s.Caller(call).Token；没有令牌就是空串）。
//
// 令牌只在「reasoner 替调用方写会话」的那几跳上原样转发（第四步 D3-2 收口）：
// work_open / store（用户消息）/ A2A 入队；reasoner 自己的账本操作（step_* / wake /
// trigger_complete / report_result …）仍不带令牌，见 step_run.go 的转发范围说明。
func (s *Server) message(ctx context.Context, from spv2.Ref, ident, token, trace string, body []byte) (any, error) {
	var p protocol.MessagePayload
	if err := protocol.DecodeRaw(body, &p); err != nil {
		return nil, err
	}
	if strings.TrimSpace(p.Text) == "" {
		return nil, errors.New("message: text 必填")
	}
	ident = strings.TrimSpace(ident)
	if ident == "" {
		return nil, &permissionError{msg: fmtMessageDenied(from, "调用方身份为空，拒绝受理")}
	}
	switch from.Kind {
	case "human":
		// 人类消息走唯一主链（没有第二套入口）。
		return s.entryMessage(ctx, from, ident, token, trace, p)
	case "service":
		// 入口服务是人类的代理：service + sender 必填，才能进人类主链；
		// 结果归属方 = 入口服务（from），deliver 沿 from 回去。
		if p.Sender == nil {
			return nil, &permissionError{msg: fmtMessageDenied(from, "service 必须带 sender（入口不能冒充人类）")}
		}
		return s.entryMessage(ctx, from, ident, token, trace, p)
	case "agent":
		// A2A（M2 S2-2）：经 session 队列入队，并 wake{kind:message} 唤醒目标 work
		// （原来只在开任务时领取、从不唤醒）。目标 work 为空时落到当前链路的 work。
		target := p.Work
		if target == "" {
			target = trace
		}
		bodyRef, err := s.postA2AMessage(ctx, target, p.Text, trace, token)
		if err != nil {
			return nil, err
		}
		s.wakeA2A(ctx, target, bodyRef)
		return map[string]any{"status": "accepted", "queued": true}, nil
	default:
		return nil, &permissionError{msg: fmtMessageDenied(from, "message 只接受 human/service/agent")}
	}
}

// entryMessage 处理入口服务代人类发言的两条分支（human / service）：先按账本事实
// 核对「发送方是这条链路的入口」（work.entry == 身份），通过后走唯一主链。
//
// 三道边界：
//   - work 尚未登记：首次消息会由 work_open 把发送方登记成入口，放行；
//   - 已登记但入口不符：拒绝，并按既有入口失败口径把原因通知结果归属方（不落消息）；
//   - 账本读不到（会话服务不可用）：无法核对归属，交给创建路径——work_open 会当场
//     失败并按既有口径通知结果归属方；消息是否落库仍由会话服务自己的 work 归属判定把关。
func (s *Server) entryMessage(ctx context.Context, from spv2.Ref, ident, token, trace string, p protocol.MessagePayload) (any, error) {
	entry, registered, err := s.entryOfWork(ctx, trace)
	if err != nil {
		if s.logger != nil {
			s.logger.Printf("message: 入口归属校验读账本失败（%v），交给 work_open 判定", err)
		}
		return s.humanMessage(ctx, ident, trace, token, p)
	}
	if err := entrySenderAuthorized(registered, entry, ident); err != nil {
		cid := p.Conversation
		if cid == "" {
			cid = "default"
		}
		s.notifyEntryFailure(ident, trace, cid, err)
		return nil, &permissionError{msg: err.Error()}
	}
	return s.humanMessage(ctx, ident, trace, token, p)
}

// entrySenderAuthorized 是入口发送方判定的纯函数形态（便于单测）：
// registered=false 表示 work 还没登记——首次消息会把它登记成以 identity 为 entry 的 work，
// 所以不否决；已登记则要求 identity 就是这个 entry。
func entrySenderAuthorized(registered bool, entry, ident string) error {
	ident = strings.TrimSpace(ident)
	if ident == "" {
		return fmt.Errorf("message: 调用方身份为空，拒绝受理")
	}
	if !registered {
		return nil
	}
	if strings.TrimSpace(entry) != ident {
		return fmt.Errorf("message: 发送方不是这条链路的入口（work.entry 与身份不符），本轮不启动")
	}
	return nil
}

// entryOfWork 经会话服务 work_get 读目标 work 的入口（账本事实的唯一来源）。
// work 尚未登记时 registered=false（不是错误：首次消息由 work_open 登记入口）；
// 其它错误原样返回，由调用方 fail-closed。
func (s *Server) entryOfWork(ctx context.Context, work string) (entry string, registered bool, err error) {
	work = strings.TrimSpace(work)
	if work == "" {
		return "", false, nil
	}
	cctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	data, err := s.Call(cctx, s.sessionName(), "work_get", map[string]any{"work": work}, work)
	if err != nil {
		if spv2.IsCode(err, spv2.CodeNotFound) {
			return "", false, nil
		}
		return "", false, err
	}
	var res struct {
		Work spv2.Work `msgpack:"work"`
	}
	if err := protocol.DecodeRaw(data, &res); err != nil {
		return "", false, fmt.Errorf("work_get 回执无法解码: %w", err)
	}
	return strings.TrimSpace(res.Work.Entry.ID), true, nil
}

func fmtMessageDenied(from spv2.Ref, why string) string {
	return fmt.Sprintf("message: 拒绝来源 %s:%s（%s）", from.Kind, from.ID, why)
}
