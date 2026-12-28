package server

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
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

	// 旧实现没有声明并行应用能力，继续按声明顺序调用。新骨架复用一次握手，
	// 让不同键各自等待回执。每个任务只写自己的索引，不在等待网络时持有设置锁。
	parallel := len(idxs) > 1 && items[idxs[0]].Registration != ""
	unsent := make([]error, len(idxs))
	send := func(pos int) {
		i := idxs[pos]
		select {
		case <-ctx.Done():
			unsent[pos] = ctx.Err()
			return
		case <-c.Done():
			unsent[pos] = spv2.ErrConnClosed
			return
		default:
		}
		s.configureOne(ctx, c, service, &items[i], &results[i])
		if parallel {
			// 慢项不能阻塞其他键的 list_settings；汇总事件仍按原声明顺序生成。
			s.completeSetting(service, items[i], &results[i])
		}
	}
	if parallel {
		const width = 8
		var wg sync.WaitGroup
		work := make(chan int)
		for range min(width, len(idxs)) {
			wg.Go(func() {
				for pos := range work {
					send(pos)
				}
			})
		}
		for pos := range idxs {
			work <- pos
		}
		close(work)
		wg.Wait()
	} else {
		for pos := range idxs {
			send(pos)
			if unsent[pos] != nil {
				return idxs[pos:], unsent[pos]
			}
			if items[idxs[pos]].Unconfirmed {
				return idxs[pos+1:], spv2.ErrConnClosed
			}
		}
	}
	var remaining []int
	var lastErr error
	for pos, err := range unsent {
		if err != nil {
			remaining, lastErr = append(remaining, idxs[pos]), err
		}
	}
	return remaining, lastErr
}

func (s *Server) configureOne(ctx context.Context, c *spv2.Client, service string, it *hub.Push, result *protocol.SettingResult) {
	payload := protocol.ConfigurePayload{Key: it.Key, Value: it.Value, Default: it.Default, Overridden: it.Overridden}
	if it.Registration != "" {
		payload.Registration, payload.Revision = it.Registration, it.Revision
	}
	call, err := spv2.NewCall(spv2.NewID(), spv2.ServiceRef(selfServiceName), spv2.ServiceRef(service), "configure", payload)
	if err != nil {
		result.Error = "编码失败: " + err.Error()
		return
	}
	if !s.settings.BeginPush(service, it) {
		return
	}
	reply, err := c.Call(ctx, call)
	readConfigureReply(service, it, result, reply, err)
}

func readConfigureReply(service string, it *hub.Push, result *protocol.SettingResult, reply spv2.Frame, err error) {
	if it.Registration != "" {
		it.Report = configureReport(service, it, reply)
		// 协商后只有匹配的执行快照才能证明本次操作的最终结果。
		// 即使反向调用在准入时被拒，注册后的主动拉取仍可能先执行。
		if it.Report == nil {
			it.Unconfirmed = true
			result.Error = "回执缺少匹配的设置结果，执行情况未确认"
			return
		}
	}
	if err != nil {
		if configureRejected(reply.Error) {
			result.Error = err.Error()
			return
		}
		it.Unconfirmed = true
		result.Error = "设置结果未确认，可能已执行，请核对目标服务"
		return
	}
	result.OK = true
	if !it.Secret {
		result.Value = it.Value
	}
}

// 成功与业务拒绝都能携带当前值。SPv2 已关联调用，仍须核对业务上的注册、键和版本。
func configureReport(service string, item *hub.Push, reply spv2.Frame) *protocol.ReportSettingPayload {
	var r *protocol.ReportSettingPayload
	state := protocol.SettingApplied
	if reply.Error == nil {
		var result protocol.ConfigureResult
		if err := reply.DecodeBody(&result); err != nil || result.Status != state {
			return nil
		}
		r = result.Report
	} else if configureRejected(reply.Error) {
		state = protocol.SettingRejected
		raw, err := protocol.EncodePayload(reply.Error.Details["report"])
		if err != nil || protocol.DecodeRaw(raw, &r) != nil {
			return nil
		}
	}
	if !item.Matches(service, state, r) {
		return nil
	}
	return r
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
