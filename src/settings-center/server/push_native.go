package server

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/settings-center/hub"
	"github.com/NouSart/sump/spv2"
)

// pushAttemptSPv2 只返回尚未尝试下发的键。进入 Call 后无法排除服务已执行。
func (s *Server) pushAttemptSPv2(service string, card protocol.ServiceCard, items []hub.Push, idxs []int, results []protocol.SettingResult) ([]int, error) {
	ctx, cancel := context.WithTimeout(s.lifeCtx, 5*time.Second)
	defer cancel()
	c, err := spv2.Dial(ctx, spv2PushAddr(card.Addr),
		// 中心主动发起的每一条连接（下发设置等）都给 hello 签名：strict 下的服务
		// 用名册里 settings-center 的公钥验签，通过才把连接身份当成设置中心。
		spv2.WithHelloAuthSigner(s.signHello),
	)
	if err != nil {
		return idxs, fmt.Errorf("拨号失败: %v", err)
	}
	defer c.Close()
	// 取消等待的同时打断可能阻塞的写入，不依赖对端继续读写。
	stop := context.AfterFunc(ctx, func() { _ = c.Close() })
	defer stop()

	// 连接的第一次 Call 会等待 hello。先完成握手，才检查等待期间有无新值。
	from, to := spv2.ServiceRef(selfServiceName), spv2.ServiceRef(service)
	if _, err := c.Hello(ctx, from, to); err != nil {
		if retryHandshake(err) {
			return idxs, err
		}
		for _, i := range idxs {
			results[i].Error = err.Error()
		}
		return nil, nil
	}

	for pos, i := range idxs {
		select {
		case <-ctx.Done():
			return idxs[pos:], ctx.Err()
		case <-c.Done():
			return idxs[pos:], spv2.ErrConnClosed
		default:
		}
		it := &items[i]
		if !s.settings.BeginPush(service, it) {
			continue
		}
		call, err := spv2.NewCall(spv2.NewID(), from, to, "configure",
			protocol.ConfigurePayload{Key: it.Key, Value: it.Value, Default: it.Default, Overridden: it.Overridden})
		if err != nil {
			results[i].Error = "编码失败: " + err.Error()
			continue
		}
		if reply, err := c.Call(ctx, call); err != nil {
			if configureRejected(reply.Error) {
				results[i].Error = err.Error()
				continue
			}
			it.Unconfirmed = true
			results[i].Error = "设置结果未确认，可能已执行，请核对目标服务"
			if reply.Error == nil {
				return idxs[pos+1:], err
			}
			continue
		}
		results[i].OK = true
		if !it.Secret {
			results[i].Value = it.Value
		}
	}
	return nil, nil
}

func configureRejected(e *spv2.Error) bool {
	if e == nil {
		return false
	}
	switch e.Code {
	case spv2.CodeInvalidArgument, spv2.CodePermissionDenied, spv2.CodeNotFound, spv2.CodeConflict, spv2.CodeNotSupported:
		return true
	}
	return false
}

func retryHandshake(err error) bool {
	return errors.Is(err, spv2.ErrConnClosed) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled)
}

func spv2PushAddr(addr string) string {
	if strings.HasSuffix(addr, "/spv2") {
		return addr
	}
	return strings.TrimSuffix(addr, "/") + "/spv2"
}
