package service

import (
	"context"
	"errors"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/spv2"
)

// 在第二次拨号时交付新名册，避免靠定时器猜两端的执行顺序。
func TestPoolRosterHandshake(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		limit                int
		wantDials, wantCalls int
	}{
		{"converged", 0, 2, 1},
		{"still_missing", 0, 2, 0},
		{"bounded", 5, 2, 0},
		{"one_attempt", 1, 1, 0},
		{"caller_not_listed", 0, 1, 0},
		{"caller_replaced", 0, 1, 0},
		{"key_mismatch", 0, 1, 0},
		{"business_denial", 0, 1, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			caller := newPoolCaller(t, Config{PoolDialAttempts: tc.limit})
			peer := New(Config{Name: "peer", KeyFile: "-", SecretFile: "-"})
			var calls atomic.Int32
			peer.HandleNative(spv2.Method{Name: "echo"}, func(_ context.Context, call *spv2.Call) error {
				calls.Add(1)
				if !peer.Caller(call).Authenticated || call.Peer() != caller.cfg.Name {
					t.Error("处理器未取得真实调用身份")
				}
				if tc.name == "business_denial" {
					return call.ReplyError(spv2.CodePermissionDenied, "业务拒绝", false, map[string]any{"reason": "peer_key_not_in_roster"})
				}
				return call.Reply("ok")
			})
			if err := peer.buildSPv2(); err != nil {
				t.Fatal(err)
			}
			server := httptest.NewServer(peer.spv2Srv.Handler())
			t.Cleanup(server.Close)
			t.Cleanup(peer.Shutdown)
			callerRoster(caller, "peer", "ws"+strings.TrimPrefix(server.URL, "http"))
			if tc.name != "caller_not_listed" {
				registerCaller(t, caller)
			}
			if tc.name == "caller_replaced" {
				trustKey(caller, caller.cfg.Name, peer.PublicKey())
			}
			switch tc.name {
			case "key_mismatch":
				trustKey(peer, caller.cfg.Name, peer.PublicKey())
			case "business_denial":
				trustSkeleton(t, peer, caller)
			}
			dial := caller.pool.dial
			dials := 0
			caller.pool.dial = func(ctx context.Context, addr string) (*spv2.Client, error) {
				dials++
				if dials == 2 && tc.name == "converged" {
					trustSkeleton(t, peer, caller)
				}
				return dial(ctx, addr)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			_, err := caller.Call(ctx, "peer", "echo", "hi", "first")
			if dials != tc.wantDials || int(calls.Load()) != tc.wantCalls {
				t.Fatalf("尝试 %d 次，业务执行 %d 次，错误 %v", dials, calls.Load(), err)
			}
			if tc.name == "converged" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			var denied *spv2.Error
			if !errors.As(err, &denied) || denied.Code != spv2.CodePermissionDenied || denied.Retryable {
				t.Fatalf("未保留对端的拒绝 %v", err)
			}
			if tc.name == "still_missing" && denied.Details["reason"] != "peer_key_not_in_roster" {
				t.Fatal("缺少名册未同步的原因")
			}
			if tc.name == "key_mismatch" && denied.Details != nil {
				t.Fatal("签名不符不应公开更多理由")
			}
		})
	}
}

func TestRosterHelloRequiresExplicitReason(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  *spv2.Error
	}{
		{"message_only", spv2.ErrCode(spv2.CodePermissionDenied, ErrPeerKeyNotInRosterText, false, nil)},
		{"wrong_type", spv2.ErrCode(spv2.CodePermissionDenied, "", false, map[string]any{"reason": []string{reasonPeerKeyNotInRoster}})},
		{"wrong_code", spv2.ErrCode(spv2.CodeInvalidArgument, "", false, map[string]any{"reason": reasonPeerKeyNotInRoster})},
		{"retryable_denial", spv2.ErrCode(spv2.CodePermissionDenied, "", true, map[string]any{"reason": reasonPeerKeyNotInRoster})},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if missingPeerKey(tc.err) || unsentFailure(tc.err) {
				t.Fatal("不能根据拒绝文案、错误标记或格式不符的详情重拨")
			}
		})
	}
}

func registerCaller(t *testing.T, s *Service) {
	t.Helper()
	s.selfURL = "ws://127.0.0.1:12345/spv2"
	s.lifeCtx, s.lifeCancel = context.WithCancel(t.Context())
	s.roster[s.cfg.Name] = protocol.ServiceCard{Name: s.cfg.Name, Addr: s.selfURL, Pubkey: s.PublicKey()}
}

func TestRosterHelloWaitStops(t *testing.T) {
	for _, step := range []string{"cancel", "shutdown", "unlisted", "replaced", "timeout"} {
		t.Run(step, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := newPoolCaller(t, Config{})
				registerCaller(t, s)
				denied := spv2.ErrCode(spv2.CodePermissionDenied, "拒绝", false, nil)
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				done := make(chan error, 1)
				start := time.Now()
				go func() { done <- s.waitRosterHello(ctx, denied) }()
				synctest.Wait()
				switch step {
				case "cancel":
					cancel()
				case "shutdown":
					s.Shutdown()
				case "unlisted":
					s.storeRoster(protocol.RosterPayload{})
				case "replaced":
					s.storeRoster(protocol.RosterPayload{Services: []protocol.ServiceCard{
						{Name: s.cfg.Name, Addr: "ws://127.0.0.1:12346/spv2", Pubkey: s.PublicKey()},
					}})
				}
				err := <-done
				switch step {
				case "cancel":
					if !errors.Is(err, context.Canceled) || time.Since(start) != 0 {
						t.Fatalf("取消没有立即生效 %v", err)
					}
				case "shutdown":
					if !spv2.IsCode(err, spv2.CodeUnavailable) || time.Since(start) != 0 {
						t.Fatalf("关停没有立即生效 %v", err)
					}
				case "timeout":
					if err != nil || time.Since(start) != 25*time.Millisecond {
						t.Fatalf("退避期不符合预期 %v %v", err, time.Since(start))
					}
				default:
					if err != denied {
						t.Fatalf("身份变化后应停止重拨 %v", err)
					}
				}
			})
		})
	}
}
