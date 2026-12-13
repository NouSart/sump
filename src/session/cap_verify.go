package session

// 能力令牌的账本裁定（第四步 D 收口）：`cap_verify`。
//
// 为什么需要它：reasoner 是无状态单步，门户签发的令牌随 `cap_token` 落在 work 行上，
// 由 `step_open` 的回执带回、由 reasoner 原样转发给工具。执行类服务（shell / batch /
// mcp / files 写 / approval）**没有会话账本**，按骨架的 CapsFor 只看得到「调用方是谁」，
// 无法判断「这枚令牌是不是这条 work 的入口签发的」。让执行类服务自己去猜签发者
// （例如信任帧头里自称的入口名）等于把签发者判定交给发送方，中间服务可以伪造成令牌的
// 签发者——所以改由**账本**裁定：工具把这一帧的 work 与 cap 原样交回会话服务，
// 会话服务回答「这枚令牌是不是这条 work 的那一枚，且签发者确实是该 work 的入口」。
//
// 口径（三者同时成立才 ok=true）：
//  1. 帧头 work 在账本里存在，且调用方是名册里的已认证服务（工具/中间方）；
//  2. 帧头令牌与该 work 行上的 `cap_token` **逐字节相同**（令牌是凭据原文，不做规范化）；
//  3. 帧头令牌验签通过（骨架守卫已做），且 claims.iss == 该 work 的 entry。
//
// 回执只带 `{ok, caps}`：`caps` 是账本认可的那枚令牌的声明能力，由工具自己核对
// 「我需要的这项能力在不在里面」（会话服务不需要知道每个工具要什么能力）。
// 不存在的 work、空令牌、调用方不是已知服务、账本读不到 → ok=false（fail closed），
// 一条都不回显令牌内容与 work 归属，避免把回执变成探测接口。

import (
	"context"
	"strings"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/spv2"
)

// capVerifyMethod 是 cap_verify 的名片声明（内部 method：tool=false）。
// 入参取自**帧头**（work / cap），不读 body；Output 只需 ok 与 caps。
func capVerifyMethod() spv2.Method {
	return spv2.Method{
		Name:        "cap_verify",
		Tool:        false,
		LongRunning: false,
		Batchable:   false,
		Description: "由账本裁定一枚能力令牌：帧头 work 的 cap_token 与该令牌逐字节相同、且令牌签发者是该 work 的入口时回 ok=true（只回 ok 与 caps）",
		Input: withDesc(objectSchema(nil),
			"{}（入参在帧头：work = 目标 work，cap = 待裁定的令牌原文）"),
		Output: withDesc(objectSchema(map[string]any{
			"ok":   booleanSchema(),
			"caps": map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
		}, "ok", "caps"), "{ok, caps}（ok=false 时 caps 为空；不区分失败原因，避免成为探测接口）"),
	}
}

// nativeCapVerify 是 cap_verify 的处理器：只读、零副作用。
func (s *Server) nativeCapVerify(ctx context.Context, call *spv2.Call) error {
	c := s.callerOf(call)
	work := strings.TrimSpace(call.Frame.Work)
	token := call.Frame.Cap
	// 调用方必须是名册里的已认证服务：账本裁定只对「中间方 / 工具」开放，
	// 不认识的调用方连 ok=false 都不给（permission_denied 先于任何读库）。
	if err := s.authorizeInternal("cap_verify", call.Frame.From.Kind, c.identity()); err != nil {
		return err
	}
	if work == "" || token == "" || c.claims == nil {
		return call.Reply(map[string]any{"ok": false, "caps": []string{}})
	}
	w, err := s.cfg.Store.GetWork(ctx, work)
	if err != nil {
		// work 不存在 / 账本读不到：一律没确认（不把「查不到」当成「有能力」）。
		return call.Reply(map[string]any{"ok": false, "caps": []string{}})
	}
	ledgered, err := s.cfg.Store.WorkCapToken(ctx, work)
	if err != nil || ledgered == "" || ledgered != token {
		return call.Reply(map[string]any{"ok": false, "caps": []string{}})
	}
	if strings.TrimSpace(c.claims.Iss) != strings.TrimSpace(w.Entry.ID) {
		return call.Reply(map[string]any{"ok": false, "caps": []string{}})
	}
	return call.Reply(protocol.CapVerifyResult{OK: true, Caps: append([]string(nil), c.claims.Caps...)})
}
