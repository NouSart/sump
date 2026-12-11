package protocol

// payloads_unused.go — 仓库里没有任何模块引用的导出类型。只列出，不删除。

// A2AMessage 是 memory work_messages 的一行（读取视图，正文来自 messages 表）。
type A2AMessage struct {
	ID     string   `msgpack:"id" json:"id"`
	WorkID string   `msgpack:"work_id,omitempty" json:"work_id,omitempty"`
	From   ActorRef `msgpack:"from,omitempty" json:"from,omitempty"`
	Body   string   `msgpack:"body,omitempty" json:"body,omitempty"`
}

// ActorRef 是线上的 actor 引用（与 spv2.Ref 同形，避免 protocol 依赖 spv2）。
type ActorRef struct {
	Kind string `msgpack:"kind,omitempty" json:"kind,omitempty"`
	ID   string `msgpack:"id,omitempty" json:"id,omitempty"`
}

// A2AClaimResult 是 message_claim 的回执。

// DocRange 是节点文本投影上的字符区间（rune，左闭右开）。
type DocRange struct {
	Start int `msgpack:"start"`
	End   int `msgpack:"end"`
}

// DocPatchOp 是一次编辑操作。
