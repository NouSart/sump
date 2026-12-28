// Package spv2 是 SPv2.1（SUMP Protocol v2.1）的参考实现。
//
// 线协议只有一个帧：header + 不透明 body。work 是唯一的工作名词；
// lease 是预算；from.authority 表达权限；memory 是唯一 work 登记处。
package spv2

import (
	"time"
)

// ProtocolVersion 是 SPv2.1 的线协议版本。
const ProtocolVersion = "spv2.1"

// 帧类型。
const (
	TypeCall   = "call"
	TypeReply  = "reply"
	TypeEvent  = "event"
	TypeStream = "stream"
)

// 状态。
const (
	StatusOK    = "ok"
	StatusError = "error"
)

// 默认内容类型。
const (
	ContentTypeMsgPack = "application/msgpack"
	ContentTypeJSON    = "application/json"
	ContentTypeText    = "text/plain"
	ContentTypeBinary  = "application/octet-stream"
)

// Ref 是通用引用：来源或目标。
type Ref struct {
	Kind      string `msgpack:"kind" json:"kind"`
	ID        string `msgpack:"id" json:"id"`
	Authority string `msgpack:"authority,omitempty" json:"authority,omitempty"`
	Tenant    string `msgpack:"tenant,omitempty" json:"tenant,omitempty"`
}

// Authority 取值。
const (
	AuthorityOwner     = "owner"
	AuthorityRuntime   = "runtime"
	AuthorityNone      = "none"
	AuthorityDelegated = "delegated"
)

// Ref 构造器。
func HumanRef(id string) Ref   { return Ref{Kind: "human", ID: id, Authority: AuthorityOwner} }
func AgentRef(id string) Ref   { return Ref{Kind: "agent", ID: id, Authority: AuthorityNone} }
func ServiceRef(id string) Ref { return Ref{Kind: "service", ID: id, Authority: AuthorityNone} }
func SystemRef(id string) Ref  { return Ref{Kind: "system", ID: id, Authority: AuthorityNone} }
func WorkRef(id string) Ref    { return Ref{Kind: "work", ID: id} }
func CapabilityRef(id string) Ref {
	return Ref{Kind: "capability", ID: id}
}

// WithAuthority 返回带 authority 的副本。
func (r Ref) WithAuthority(a string) Ref {
	r.Authority = a
	return r
}

// Stream 是流式响应块的位置。
type Stream struct {
	ID  string `msgpack:"id" json:"id"`
	Seq int64  `msgpack:"seq" json:"seq"`
	End bool   `msgpack:"end" json:"end"`
}

// Error 是结构化错误。
type Error struct {
	Code      string         `msgpack:"code" json:"code"`
	Message   string         `msgpack:"message" json:"message"`
	Retryable bool           `msgpack:"retryable" json:"retryable"`
	Details   map[string]any `msgpack:"details,omitempty" json:"details,omitempty"`
}

func (e *Error) Error() string {
	if e == nil {
		return ""
	}
	return e.Code + ": " + e.Message
}

// Frame 是 SPv2.1 的唯一线上单元。
//
// 三个与调用方身份相关的可选帧头（未设置时不出现在线上，不破坏与旧实现的互通）：
//   - CallID（键 call_id）：调用账本标识。发起方在派发工具调用时填入，受理方在补报帧头原样带回；
//   - ReportTo（键 report_to）：补报目标。受理方应把 report_result 发给它；nil 表示发给原调用方（From）。
//   - Cap（键 cap）：能力令牌。入口服务签发的 base64url(payload).base64url(sig) 文本，
//     认证过的调用方带上它表达「我可以做什么」，中间服务逐跳原样透传，不能改写或增权。
//     格式由签发与验签方（protocol 包 + 服务骨架）判断，spv2 不解析、不验签、不设长度上限
//     （令牌长度受帧头 max_header 限额约束）。
//
// 三者都不是 ReplyTo：reply_to 关联「请求与它的响应」，call_id 关联「一次调用与它后续的补报」，
// cap 表达「调用方能做什么」，语义不同，不复用同一字段。
type Frame struct {
	V              string  `msgpack:"v" json:"v"`
	ID             string  `msgpack:"id" json:"id"`
	Type           string  `msgpack:"type" json:"type"`
	Work           string  `msgpack:"work" json:"work"`
	From           Ref     `msgpack:"from" json:"from"`
	To             Ref     `msgpack:"to" json:"to"`
	Method         string  `msgpack:"method,omitempty" json:"method,omitempty"`
	ReplyTo        string  `msgpack:"reply_to,omitempty" json:"reply_to,omitempty"`
	CallID         string  `msgpack:"call_id,omitempty" json:"call_id,omitempty"`
	ReportTo       *Ref    `msgpack:"report_to,omitempty" json:"report_to,omitempty"`
	ContentType    string  `msgpack:"content_type,omitempty" json:"content_type,omitempty"`
	Schema         string  `msgpack:"schema,omitempty" json:"schema,omitempty"`
	IdempotencyKey string  `msgpack:"idempotency_key,omitempty" json:"idempotency_key,omitempty"`
	Cap            string  `msgpack:"cap,omitempty" json:"cap,omitempty"`
	Stream         *Stream `msgpack:"stream,omitempty" json:"stream,omitempty"`
	Status         string  `msgpack:"status,omitempty" json:"status,omitempty"`
	Error          *Error  `msgpack:"error,omitempty" json:"error,omitempty"`
	Body           []byte  `msgpack:"body,omitempty" json:"body,omitempty"`
}

// Normalize 补齐默认值（版本、id、内容类型、authority）。
func (f *Frame) Normalize() {
	if f.V == "" {
		f.V = ProtocolVersion
	}
	if f.ID == "" {
		f.ID = NewID()
	}
	f.normalizeOptional()
}

// 入站帧不能补写 v 或 id，否则回执会指向调用方从未发出的请求。
func (f *Frame) normalizeOptional() {
	if f.ContentType == "" {
		f.ContentType = ContentTypeMsgPack
	}
	if f.From.Authority == "" {
		switch f.From.Kind {
		case "human":
			f.From.Authority = AuthorityOwner
		case "agent":
			f.From.Authority = AuthorityNone
		default:
			f.From.Authority = AuthorityNone
		}
	}
}

// NewCall 构造一个 call 帧。
func NewCall(work string, from, to Ref, method string, body any) (Frame, error) {
	raw, err := EncodeBody(body)
	if err != nil {
		return Frame{}, err
	}
	f := Frame{
		V: ProtocolVersion, ID: NewID(), Type: TypeCall,
		Work: work, From: from, To: to, Method: method,
		ContentType: ContentTypeMsgPack, Body: raw,
	}
	f.Normalize()
	return f, f.Validate()
}

// NewReply 构造成功 reply。
func NewReply(req Frame, from Ref, body any) (Frame, error) {
	raw, contentType, err := encodeResponse(req.ContentType, body)
	if err != nil {
		return Frame{}, err
	}
	f := Frame{
		V: ProtocolVersion, ID: NewID(), Type: TypeReply,
		Work: req.Work, From: from, To: req.From, ReplyTo: req.ID,
		Status: StatusOK, ContentType: contentType, Body: raw,
	}
	f.Normalize()
	return f, f.Validate()
}

// NewErrorReply 构造失败 reply。
func NewErrorReply(req Frame, from Ref, code, msg string, retryable bool, details map[string]any) Frame {
	f := Frame{
		V: ProtocolVersion, ID: NewID(), Type: TypeReply,
		Work: req.Work, From: from, To: req.From, ReplyTo: req.ID,
		Status: StatusError,
		Error:  &Error{Code: code, Message: msg, Retryable: retryable, Details: details},
	}
	f.To.Tenant = ""
	f.Normalize()
	return f
}

// NewEvent 构造一个 event。
func NewEvent(work string, from, to Ref, method string, body any) (Frame, error) {
	raw, err := EncodeBody(body)
	if err != nil {
		return Frame{}, err
	}
	f := Frame{
		V: ProtocolVersion, ID: NewID(), Type: TypeEvent,
		Work: work, From: from, To: to, Method: method,
		ContentType: ContentTypeMsgPack, Body: raw,
	}
	f.Normalize()
	return f, f.Validate()
}

// NewStreamFrame 构造一个流式块。
func NewStreamFrame(call Frame, from Ref, streamID string, seq int64, end bool, body any, status string) (Frame, error) {
	raw, contentType, err := encodeResponse(call.ContentType, body)
	if err != nil {
		return Frame{}, err
	}
	f := Frame{
		V: ProtocolVersion, ID: NewID(), Type: TypeStream,
		Work: call.Work, From: from, To: call.From, ReplyTo: call.ID,
		ContentType: contentType, Stream: &Stream{ID: streamID, Seq: seq, End: end},
		Body: raw,
	}
	if end {
		f.Status = status
		if f.Status == "" {
			f.Status = StatusOK
		}
	}
	f.Normalize()
	return f, f.Validate()
}

// NewErrorStreamFrame 构造一个错误终态的流式块。
func NewErrorStreamFrame(call Frame, from Ref, streamID string, seq int64, e *Error) (Frame, error) {
	if e == nil {
		e = ErrCode(CodeInternal, "stream error", false, nil)
	}
	f := Frame{
		V: ProtocolVersion, ID: NewID(), Type: TypeStream,
		Work: call.Work, From: from, To: call.From, ReplyTo: call.ID,
		ContentType: call.ContentType,
		Stream:      &Stream{ID: streamID, Seq: seq, End: true},
		Status:      StatusError, Error: e,
	}
	f.Normalize()
	return f, f.Validate()
}

// DeadlineFromLease 解析 lease 的 deadline。
func DeadlineFromLease(l Lease) (time.Time, bool) {
	if l.DeadlineAt == "" {
		return time.Time{}, false
	}
	t, err := time.Parse(time.RFC3339, l.DeadlineAt)
	if err != nil {
		return time.Time{}, false
	}
	return t, true
}
