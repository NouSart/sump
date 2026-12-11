// facade 模块本地载荷定义：InjectPayload / InjectResult。
// 门面不 import session 或 experience 的包（架构红线），只经网络转发。
// 这些类型与 experience/payloads 里的定义字段相同，msgpack 标签照抄。
package facade

// InjectPayload 是门面 → experience 的内部请求：只带查询与来源。
type InjectPayload struct {
	Viewer string `msgpack:"viewer,omitempty"`
	Origin string `msgpack:"origin,omitempty"`
	Query  string `msgpack:"query,omitempty"`
}

// InjectResult 是 experience 负责的四节记忆（不含最近对话）。
type InjectResult struct {
	Core       []string `msgpack:"core,omitempty"`
	Relevant   []string `msgpack:"relevant,omitempty"`
	Experience []string `msgpack:"experience,omitempty"`
	Others     []string `msgpack:"others,omitempty"`
}
