package server

// 入站 report_result（M2 S2-3 起为无状态回执）：
//
// 新流程里 reasoner 的每次工具派发都带帧头 call_id / report_to（step_commit(calls)
// 一定先开账），工具的受理与补报按 report_to 直报会话服务入账，再由 session 以
// resume 唤醒无状态单步——补报不再经过本服务，本服务也不持有任何在途受理登记。
//
// method 保留（协议只增不改，下线属破坏性变更；与 user_hold 同一处理口径），但
// 旧的内存衔接实现（asyncJobs 匹配 / 早到缓冲 / 代写账本 relay）已整体删除：
// 没有登记可对上，任何入站补报都如实回 ignored 并记日志——不缓冲、不注入、不代写。
// 误路由到这里的补报（旧工具 / 配置错误）由日志可见；正确路径是按帧头 report_to
// 直报会话服务。

import (
	"errors"

	"github.com/NouSart/sump/protocol"
)

// reportResult 校验入站补报的形状后如实回 ignored：本服务不再持有在途受理登记。
// 形状校验保持原口径（载荷上限 / item_id / phase / 来源 / trace / 目标），
// 非法载荷仍明确报错，不静默。
func (s *Server) reportResult(from, to, trace string, body []byte) (any, error) {
	const maxReportBytes = 256 << 10
	if len(body) > maxReportBytes {
		return nil, errors.New("report_result: 载荷超限")
	}
	var p protocol.AsyncResultPayload
	if err := protocol.DecodeRaw(body, &p); err != nil {
		return nil, err
	}
	if p.ItemID == "" || len(p.ItemID) > 512 || len(p.Phase) > 128 {
		return nil, errors.New("report_result: item_id 或 phase 无效")
	}
	if from == "" || trace == "" || to != s.cfg.Name {
		return nil, errors.New("report_result: 来源、trace 或目标无效")
	}
	s.logger.Printf("report_result: 无状态单步不持有在途受理登记，补报请按帧头 report_to 直报会话服务（from=%s work=%s item=%s phase=%s）→ ignored",
		from, trace, p.ItemID, p.Phase)
	return map[string]any{"status": "ignored"}, nil
}
