package service

import (
	"context"

	"github.com/NouSart/sump/spv2"
)

// InboundStamp 是入站守卫为当次调用铸出的进程内凭据。
// 字段全部未导出，外部只能通过只读访问器读取；唯一铸造点是 guardHandler 调用的包内函数。
type InboundStamp struct {
	authMode      string
	authenticated bool
	peerID        string
	claimedID     string
	method        string
	frameID       string
	workID        string
	callID        string
}

type inboundStampContextKey struct{}

// InboundStampFrom 只读取守卫经不可导出 context key 交付的入站凭据。
// 没有章时返回零值与 false；零值章不代表任何已认证身份。
func InboundStampFrom(ctx context.Context) (InboundStamp, bool) {
	if ctx == nil {
		return InboundStamp{}, false
	}
	stamp, ok := ctx.Value(inboundStampContextKey{}).(InboundStamp)
	return stamp, ok
}

// AuthMode 返回铸章时生效的连接认证模式（strict/off）。
func (s InboundStamp) AuthMode() string { return s.authMode }

// Authenticated 仅在 strict 下由已验签连接身份铸章时为真；off 恒为假。
func (s InboundStamp) Authenticated() bool { return s.authenticated }

// PeerID 返回 strict 下经 hello 验签得到的连接身份名；off 为空串。
func (s InboundStamp) PeerID() string { return s.peerID }

// ClaimedID 返回 strict 下与 PeerID 相同的已验签身份名，或 off 下的帧自称 from.id 原值。
func (s InboundStamp) ClaimedID() string { return s.claimedID }

// Method 返回当次调用的注册方法名。
func (s InboundStamp) Method() string { return s.method }

// FrameID 返回铸章时 call.Frame.ID 的原始值。
func (s InboundStamp) FrameID() string { return s.frameID }

// WorkID 返回铸章时 call.Frame.Work 的原始值。
func (s InboundStamp) WorkID() string { return s.workID }

// CallID 返回铸章时 call.Frame.CallID 的原始值。
func (s InboundStamp) CallID() string { return s.callID }

func mintInboundStamp(authMode, method string, call *spv2.Call) (InboundStamp, bool) {
	if call == nil || !call.HasLiveConn() {
		return InboundStamp{}, false
	}
	stamp := InboundStamp{
		authMode: authMode,
		method:   method,
		frameID:  call.Frame.ID,
		workID:   call.Frame.Work,
		callID:   call.Frame.CallID,
	}
	switch authMode {
	case AuthModeStrict:
		peer := call.Peer()
		if peer == "" || call.Frame.From.ID != peer {
			return InboundStamp{}, false
		}
		stamp.authenticated = true
		stamp.peerID = peer
		stamp.claimedID = peer
	case AuthModeOff:
		stamp.claimedID = call.Frame.From.ID
	default:
		return InboundStamp{}, false
	}
	return stamp, true
}
