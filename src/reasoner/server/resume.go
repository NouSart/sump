package server

// resume：session 的账本唤醒（第三步 M2 S2-2 起切换为无状态单步）。
//
// session 在「新输入入账」或「在途调用到达终态 / 到期超时」时向 work.agent 发一帧
// resume（载荷 {work, trigger:{kind,item}, phase?, report?}）。本处理器据此走无状态
// 单步 stepRun：step_open 认领 → 按回执 phase 分派 →（reason 时）调一次模型 →
// step_commit 落账 → 派发 / 交付 → 返回。处理完一步即释放全部上下文，不读写黑板。
//
// M1 的 report 摘要不再注入内存黑板：上下文一律由 step_open 从账本活组装，通知本身
// 不是第二份真相。trigger.kind 不限于 report——user / retry / reflect / reminder /
// continue 等账本触发词汇都经同一条无状态路径推进。
//
// 鉴权口径保持 M1：来源必须是会话服务（from.ID == s.sessionName()），其它来源一律
// permission_denied；帧头 work 必须等于载荷 Work。授权先于任何动作。
//
// M2 S2-3：旧的 M1 黑板衔接实现（resumeReportLegacy / resumeUnmatched）已删除。

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/NouSart/sump/protocol"
)

// resumeStep 是无状态单步的 resume 共享实现（原生入口与单测都打这里）。
// from / frameWork 取自帧头：from.ID 与 work。
func (s *Server) resumeStep(ctx context.Context, from, frameWork string, body []byte) (any, error) {
	// 鉴权先于解码与任何动作：只有会话服务能发账本唤醒（身份取自帧头，不信载荷自报）。
	if from != s.sessionName() {
		return nil, &permissionError{msg: fmt.Sprintf("resume: 只有会话服务（%s）可以发送账本唤醒，收到来自 %q 的请求", s.sessionName(), from)}
	}
	var p protocol.ResumePayload
	if err := protocol.DecodeRaw(body, &p); err != nil {
		return nil, fmt.Errorf("resume: 载荷无效: %w", err)
	}
	if p.Work == "" || p.Work != frameWork {
		return nil, errors.New("resume: 帧头 work 必须与载荷 work 一致")
	}
	if strings.TrimSpace(p.Trigger.Kind) == "" || strings.TrimSpace(p.Trigger.Item) == "" {
		return nil, errors.New("resume: trigger.kind / trigger.item 必填")
	}
	// report 摘要 / phase 提示都不在这里消费：step_open 回执才是权威（上下文与 phase）。
	return s.stepRun(ctx, p.Work, p.Trigger)
}
