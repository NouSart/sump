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

// RetryPayload 是 reasoner.retry 的 payload：只带会话号，任务由黑板里那个进行中的实例决定。
type RetryPayload struct {
	ConversationID string `msgpack:"conversation_id"`
}

// RetryResult 是重试被受理的回执。真正是否跑起来由后续 progress/deliver 体现。
type RetryResult struct {
	Retried        bool   `msgpack:"retried"`
	ConversationID string `msgpack:"conversation_id"`
}
