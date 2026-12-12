package service

// 带调用账本帧头的出站一跳（第三步 M1）：CallWithHeader 与 Call 走同一条连接池路径，
// 只是把帧头的 call_id / report_to / idempotency_key 填上。既有 Call / CallWithRef 行为不变。

import (
	"context"
	"strings"

	"github.com/vmihailenco/msgpack/v5"

	"github.com/NouSart/sump/spv2"
)

// CallHeader 是一次调用的可选账本帧头（零值 = 三个字段都不上线，与 Call 完全一致）。
//   - CallID：调用账本标识（来自 session 的 call_open），受理方在补报帧头原样带回；
//   - ReportTo：补报目标；nil 表示不设（受理方回退发给原调用方 from）；
//   - IdempotencyKey：派发幂等键，由 SPv2 服务端的重放缓存保证同键只执行一次。
type CallHeader struct {
	CallID         string
	ReportTo       *spv2.Ref
	IdempotencyKey string
}

// CallWithHeader 与 Call 相同（from=本服务、连接按目标地址从池里借、送达后不重试），
// 但把 hdr 里的账本帧头字段填进 call 帧。ReportTo 非空时必须是合法引用（kind/id 齐全），
// 否则这一帧不发出，直接返回校验错误。
func (s *Service) CallWithHeader(ctx context.Context, to, action string, payload any, trace string, hdr CallHeader) (msgpack.RawMessage, error) {
	name, addr, err := s.Resolve(to)
	if err != nil {
		return nil, err
	}
	raw, err := encodeInput(payload)
	if err != nil {
		return nil, err
	}
	return s.callSPv2Framed(ctx, spv2.ServiceRef(s.cfg.Name), name, addr, action, raw, trace, hdr)
}

// applyCallHeader 把账本帧头填进已构造的 call 帧并重新校验（ReportTo 的 kind/id 约束
// 在 Frame.Validate 里）。零值 hdr 不改变帧：空串与 nil 都按 omitempty 不上线。
func applyCallHeader(f *spv2.Frame, hdr CallHeader) error {
	f.CallID = hdr.CallID
	if hdr.ReportTo != nil {
		rt := *hdr.ReportTo // 拷贝一份：调用方之后改自己的 Ref 不影响已构造的帧
		f.ReportTo = &rt
	}
	f.IdempotencyKey = hdr.IdempotencyKey
	return f.Validate()
}

// ReportTarget 返回一次入站调用的补报目标：补报目标由帧头决定，工具不认识任何账本服务的名字。
// call.Frame.ReportTo 非空（ID 非空）时返回它，否则回退返回原调用方 call.Frame.From。
func ReportTarget(call *spv2.Call) spv2.Ref {
	if rt := call.Frame.ReportTo; rt != nil && strings.TrimSpace(rt.ID) != "" {
		return *rt
	}
	return call.Frame.From
}
