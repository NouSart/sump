// Package payloads 是 reasoner 服务的线载荷：只在本进程内构造与解码。
// 契约以名册 methods 上的 Schema 为准；不是跨服务契约，其它服务不应 import 本包。

package payloads

import "github.com/NouSart/sump/protocol"

// A2AClaimResult 是 message_claim 的回执。
type A2AClaimResult struct {
	Message protocol.A2AMessage `msgpack:"message" json:"message"`
}

// ProgressPayload 是 progress 的 payload：任务进行中的一条实况（思考 / 命令 / 输出），
// 推给**名册里声明了 progress 且 tool 为 false** 的入口方（门户）。收到即渲染，不必等最终答复。
// 与 store 同源同 seq：落库是真相，progress 只是让界面不必等到最后。
type ProgressPayload struct {
	ConversationID string `msgpack:"conversation_id"`
	TaskID         string `msgpack:"task_id,omitempty"`
	Seq            int64  `msgpack:"seq"`
	Kind           string `msgpack:"kind"` // reasoning / tool_call / tool_result
	Content        string `msgpack:"content"`
	Meta           string `msgpack:"meta,omitempty"`
	At             string `msgpack:"at,omitempty"`
}

// RetryPayload 是 reasoner.retry 的 payload（M2 S2-2 账本事实版）：带会话号，可选直接指定
// work。目标 work 由账本解析（work_latest / 显式 work），来源校验按 work_get 的 entry/owner，
// 通过后向会话服务发 wake{kind:retry}；上一轮失败原文已在 stalled 时落账，由后续单步读取。
type RetryPayload struct {
	ConversationID string `msgpack:"conversation_id"`
	Work           string `msgpack:"work,omitempty"`
}

// RetryResult 是重试被受理的回执。真正是否跑起来由后续 progress/deliver 体现。
type RetryResult struct {
	Retried        bool   `msgpack:"retried"`
	ConversationID string `msgpack:"conversation_id"`
}

// InjectPayload 是 reasoner → experience 的内部请求：只带查询与来源，不带会话原文。
// 字段与 experience/payloads 的同名结构一致（不 import 别的服务的包，只经 SPv2 通信）；
// viewer 是结果归属方，origin 是会话号，query 是基座里最后一条 user 消息。
type InjectPayload struct {
	Viewer string `msgpack:"viewer,omitempty" json:"viewer,omitempty"`
	Origin string `msgpack:"origin,omitempty" json:"origin,omitempty"`
	Query  string `msgpack:"query,omitempty" json:"query,omitempty"`
}

// InjectResult 是 experience 负责的四节记忆（不含最近对话）。
type InjectResult struct {
	Core       []string `msgpack:"core,omitempty" json:"core,omitempty"`
	Relevant   []string `msgpack:"relevant,omitempty" json:"relevant,omitempty"`
	Experience []string `msgpack:"experience,omitempty" json:"experience,omitempty"`
	Others     []string `msgpack:"others,omitempty" json:"others,omitempty"`
}
