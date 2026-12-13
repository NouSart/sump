package session

// 实况推送的会话侧唯一责任点（第三步 M2 边界 3：门户实况单一职责）。
//
// 职责划分（与 reasoner/server/step_run.go 的文件头注释同一份口径）：
//   - reasoning / tool_call / 同步工具的 tool_result：由 reasoner 经它自己的
//     pushProgress 推送（同步结果它在本步内执行、补报入账后推一次）；
//   - 异步工具的 tool_result：工具直报本服务入账，reasoner 不推——由本服务在
//     **非重复的终态补报入账成功后**向该 work 的入口推一条 tool_result 实况
//     （report_result.go 的 reportResult 与对账的 recordCallTimeout 两个入账点）。
//     中间态补报（accepted / approved）只入账供模型后续步骤读取，不推实况：
//     门户对一次调用恰好看到一条 tool_call（reasoner 派发时推）与一条终态
//     tool_result（这里推），不多不少。
//
// 两条边界：
//   - 同步调用（calls.sync=true）的补报来自 work 的 agent（reasoner），它已经
//     自己推过 tool_result——本服务**不再推**，避免重复；
//   - 目标取 work 的入口（works.entry），且入口在名册上声明了 progress 才推
//     （与 reasoner 的 bossWantsProgress 同一判定：只认名册 methods，不硬编码服务名）。
//
// 推送是入账后的 best-effort 展示面（Fire）：失败只记日志，不影响入账与唤醒；
// 权威数据在 messages / report_receipts，实况可丢可重建。

import (
	"time"

	"github.com/NouSart/sump/spv2"
)

// progressPayload 是 progress 的线载荷（与 reasoner/payloads.ProgressPayload 同形状；
// 契约以入口名册 methods 上的 Schema 为准，不 import 其它服务的包）。
type progressPayload struct {
	ConversationID string `msgpack:"conversation_id"`
	TaskID         string `msgpack:"task_id,omitempty"`
	Seq            int64  `msgpack:"seq"`
	Kind           string `msgpack:"kind"`
	Content        string `msgpack:"content"`
	Meta           string `msgpack:"meta,omitempty"`
	At             string `msgpack:"at,omitempty"`
}

// entryWantsProgress 判断入口要不要实况：只认名册里它自己声明过的 progress。
// 没声明（比如 QQ）就不推；空入口 / self 不推。
func (s *Server) entryWantsProgress(entry string) bool {
	if entry == "" || entry == "self" {
		return false
	}
	for _, card := range s.Roster() {
		if card.Name != entry {
			continue
		}
		for _, m := range card.Methods {
			if m.Name == "progress" {
				return true
			}
		}
		return false
	}
	return false
}

// pushToolResultProgress 在异步调用的终态补报入账成功后推一条 tool_result 实况。
// conversationID / taskID / seq / content / meta 都取自入账事实（与落库的消息同源），
// 不另造一份真相。调用方保证：非重复入账、终态、且不是同步调用（同步由 reasoner 推）。
func (s *Server) pushToolResultProgress(w spv2.Work, conversationID, taskID string, seq int64, content, meta string) {
	entry := w.Entry.ID
	if !s.entryWantsProgress(entry) {
		return
	}
	s.Fire(entry, "progress", progressPayload{
		ConversationID: conversationID, TaskID: taskID, Seq: seq, Kind: "tool_result",
		Content: content, Meta: meta, At: time.Now().Format(time.RFC3339Nano),
	}, w.ID)
}
