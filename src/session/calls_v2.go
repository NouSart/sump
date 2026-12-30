package session

// 调用账本的原生入口（S-001 §3.0.2 / §3.4 / §3.5 / §3.6）：call_open / call_control /
// call_status / resident_list 的服务卡声明与共享实现。
//
// 与源 af6cfc8:src/memory/server/calls_v2.go 的差异（R-023 P3/P4）：
//   - image_note 不搬（D7：image_index 不在本架构），image 相关行一并剥离；
//   - 授权（R-023 P4）：call_open 走 authorizeTargetWork（帧头 work + 载荷 work + 身份），
//     call_control / call_status 走 authorizeCallOp（按目标 call 的 work 归属，含更严的
//     owner/runtime 档）；resident_list 走 authorizeWork，匿名 from.id 一律拒绝；
//   - call_status 单次读（只回答「现在是什么」；周期推进在 reconcile.go）：未注入 owner
//     时 owner_recovery_complete 恒 false；注入后按 calls.remote_item_id 分批问，问不到
//     不算 orphaned（§3.5 规则 1：问不到 ≠ 不存在）；本地查不到的 id 只回 id；
//   - origin_session 回填 conversation_id：它是 memory 自己的不透明会话标识，居民列表的
//     消费者（门户 / owner）不需要 experience 的路径脱敏；session 仍不 import experience。
//
// pause / resume 需要 owner 确认（见 owner_client.go）：未注入客户端时明确回 unavailable
// 且不改状态；注入后以 owner 的回答为准（空串 = 已确认但未带状态维）。cancel 始终可本地
// 执行；可暂停调用注入客户端后会先问 owner，未确认时标 remote_may_continue。
// 任何情况下都不得静默写成 paused / running / cancelled 之类的假状态。

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/session/store"
	"github.com/NouSart/sump/spv2"
)

// registerCallsV2 注册调用账本 / 常驻目录的原生 method（都不是工具）。
// Name 一律写成字面量：名片门禁按字面量比对「名片承诺的动作」与「真的注册了」。
func (s *Server) registerCallsV2() {
	s.HandleNative(callOpenMethod(), s.nativeCallOpen)
	s.HandleNative(callControlMethod(), s.nativeCallControl)
	s.HandleNative(callStatusMethod(), s.nativeCallStatus)
	s.HandleNative(residentListMethod(), s.nativeResidentList)
	// 工具直报补报入账（第三步 M1；实现在 report_result.go）。
	s.HandleNative(reportResultMethod(), s.nativeReportResult)
}

// callOpenMethod 是 call_open 的服务卡声明。
func callOpenMethod() spv2.Method {
	return spv2.Method{
		Name:        "call_open",
		Description: "派发前分配 call_id（本地意图：observe=waiting、exec=created）",
		Input: withDesc(objectSchema(map[string]any{
			"work":             stringSchema(),
			"service":          stringSchema(),
			"action":           stringSchema(),
			"mode":             stringSchema(),
			"pausable":         booleanSchema(),
			"ttl_ms":           integerSchema(),
			"exec_deadline_ms": integerSchema(),
			"wake":             stringSchema(),
			"sync":             booleanSchema(),
			// input 是派发载荷原样（msgpack 透传字节），不限定形状——
			// 与 report_result 的 data 声明同口径（空 Schema = 任意类型）。
			"input": map[string]any{},
		}, "work", "service"), "{work, service, action?, mode?, pausable?, ttl_ms?, exec_deadline_ms?, wake?, sync?, input?}（派发前分配 call_id；本地意图 observe=waiting / exec=created；wake=each|batch 缺省 each，input 原样保存供补派发）"),
		Output: withDesc(objectSchema(map[string]any{"call_id": stringSchema()}, "call_id"), "{call_id}（不暴露给模型）"),
	}
}

// callControlMethod 是 call_control 的服务卡声明。
func callControlMethod() spv2.Method {
	return spv2.Method{
		Name:        "call_control",
		Description: "控制一次调用（cancel 可本地执行；pause/resume 需 owner 确认，未接入 owner 客户端时回 unavailable）",
		Input: withDesc(objectSchema(map[string]any{
			"id":         stringSchema(),
			"control_id": stringSchema(),
			"op":         stringSchema(),
			"ttl_ms":     integerSchema(),
		}, "id", "control_id", "op"), "{id, control_id, op, ttl_ms?}（op=pause|resume|cancel；control_id 幂等；pause/resume 需 owner 确认）"),
		Output: withDesc(objectSchema(map[string]any{
			"id":         stringSchema(),
			"control_id": stringSchema(),
			"observe":    stringSchema(),
			"exec":       stringSchema(),
			"reason":     stringSchema(),
		}, "id", "control_id", "observe", "exec"), "{id, control_id, observe, exec, reason}（不暴露给模型）"),
	}
}

// callStatusMethod 是 call_status 的服务卡声明。
func callStatusMethod() spv2.Method {
	return spv2.Method{
		Name:        "call_status",
		Description: "按 ids 读调用状态（对账；未接入 owner 客户端时 owner_recovery_complete 恒 false，不判 orphaned）",
		Input: withDesc(objectSchema(map[string]any{
			"ids": map[string]any{"type": "array", "items": stringSchema()},
		}, "ids"), "{ids}(≤100)（对账读取；按 calls.remote_item_id 问 owner，未注入客户端时只读本地账本）"),
		Output: withDesc(objectSchema(map[string]any{
			"owner_recovery_complete": booleanSchema(),
			"items":                   map[string]any{"type": "array", "items": map[string]any{"type": "object"}},
		}, "owner_recovery_complete", "items"), "{owner_recovery_complete, items:[{id, observe, exec, phase, owner_service, updated_at}]}（不暴露给模型）"),
	}
}

// residentListMethod 是 resident_list 的服务卡声明。
func residentListMethod() spv2.Method {
	return spv2.Method{
		Name:        "resident_list",
		Description: "列当前 owner 的常驻调用（按 work 解析 owner；owner 不同不可见）",
		Input: withDesc(objectSchema(map[string]any{
			"work":   stringSchema(),
			"limit":  integerSchema(),
			"cursor": stringSchema(),
		}), "{work?, limit?, cursor?}（列该 work 所属 owner 的常驻调用）"),
		Output: withDesc(objectSchema(map[string]any{
			"items": map[string]any{"type": "array", "items": map[string]any{"type": "object"}},
			"next":  stringSchema(),
		}, "items"), "{items:[{id, kind, title, observe, exec, phase, owner_service, origin_session, created_at, updated_at}], next?}（不暴露给模型）"),
	}
}

// ---------- 请求结构（线路键名即契约） ----------

// residentListRequest 是 resident_list 的入参。
//
// protocol.ResidentListPayload 里没有 work 字段（协议只承诺 limit + 不透明游标），
// 而常驻目录要按调用方 work 解析 owner（S-001 §9），所以这里用本地结构接收可选的 work：
// 缺省时回退到帧头 frame.work。
type residentListRequest struct {
	Work   string `msgpack:"work,omitempty" json:"work,omitempty"`
	Limit  int    `msgpack:"limit,omitempty" json:"limit,omitempty"`
	Cursor string `msgpack:"cursor,omitempty" json:"cursor,omitempty"`
}

// ---------- 错误翻译 ----------

func callsError(code, msg string) error {
	return spv2.ErrCode(code, msg, spv2.RetryableByCode(code), nil)
}

// mapCallError 把 store 的哨兵错误翻成协议错误码；已是 *spv2.Error 的原样返回。
func mapCallError(err error) error {
	if err == nil {
		return nil
	}
	var e *spv2.Error
	if errors.As(err, &e) {
		return err
	}
	switch {
	case errors.Is(err, store.ErrCallConflict):
		return callsError(spv2.CodeConflict, err.Error())
	case errors.Is(err, store.ErrCallNotFound), errors.Is(err, store.ErrWorkNotFound):
		return callsError(spv2.CodeNotFound, err.Error())
	case errors.Is(err, store.ErrControlNotFound):
		return callsError(spv2.CodeConflict, err.Error())
	default:
		return callsError(spv2.CodeInternal, err.Error())
	}
}

func replyCallsError(call *spv2.Call, err error) error {
	var e *spv2.Error
	if errors.As(err, &e) {
		return call.ReplyError(e.Code, e.Message, e.Retryable, e.Details)
	}
	return call.ReplyError(spv2.CodeInternal, err.Error(), true, nil)
}

// isTerminalExec 判断执行维是否已经结束（终态不允许再 cancel）。
func isTerminalExec(exec string) bool {
	switch exec {
	case store.CallExecDone, store.CallExecFailed, store.CallExecCancelled:
		return true
	default:
		return false
	}
}

// ---------- 逻辑层（单测直接调；handler 只做解码 / 回包） ----------

// openCall 校验参数后落一条本地意图（S-001 §3.0.2）。
//
// task / owner 不需要调用方声明：它们由 works 行联表解析（store.CreateCall 只查 work 存在）。
// 旧实现的「work 关联 task 是否存在」检查是给 image_note 解析会话用的，本架构没有这条链路，
// 也就没有可验证的入口，不搬。
func (s *Server) openCall(ctx context.Context, body []byte, c caller) (protocol.CallOpenResult, error) {
	var req protocol.CallOpenPayload
	if err := protocol.DecodeRaw(body, &req); err != nil {
		return protocol.CallOpenResult{}, callsError(spv2.CodeInvalidArgument, "call_open body 无效: "+err.Error())
	}
	work := strings.TrimSpace(req.Work)
	service := strings.TrimSpace(req.Service)
	if work == "" {
		return protocol.CallOpenResult{}, callsError(spv2.CodeInvalidArgument, "call_open: work 必填")
	}
	if service == "" {
		return protocol.CallOpenResult{}, callsError(spv2.CodeInvalidArgument, "call_open: service 必填")
	}
	if req.TTLMS < 0 || req.ExecDeadlineMS < 0 {
		return protocol.CallOpenResult{}, callsError(spv2.CodeInvalidArgument,
			fmt.Sprintf("call_open: ttl_ms / exec_deadline_ms 不能为负（收到 %d / %d）", req.TTLMS, req.ExecDeadlineMS))
	}
	mode := strings.TrimSpace(req.Mode)
	if mode == "" {
		mode = store.CallModeOnce
	}
	if mode != store.CallModeOnce && mode != store.CallModeResident {
		return protocol.CallOpenResult{}, callsError(spv2.CodeInvalidArgument,
			fmt.Sprintf("call_open: mode %q 非法（once|resident）", mode))
	}
	wake := strings.TrimSpace(req.Wake)
	if wake != "" && wake != store.CallWakeEach && wake != store.CallWakeBatch {
		return protocol.CallOpenResult{}, callsError(spv2.CodeInvalidArgument,
			fmt.Sprintf("call_open: wake %q 非法（each|batch）", req.Wake))
	}

	// 授权先于落库：跨 work / 匿名请求不产生 call 行。
	if _, err := s.authorizeTargetWork(ctx, work, c, "call_open", protocol.CapSessionWrite); err != nil {
		return protocol.CallOpenResult{}, err
	}

	callID, err := s.cfg.Store.CreateCallWithOptions(ctx, work, service, strings.TrimSpace(req.Action),
		mode, req.Pausable, req.TTLMS, req.ExecDeadlineMS,
		store.CallOptions{Wake: wake, Sync: req.Sync, Input: req.Input})
	if err != nil {
		return protocol.CallOpenResult{}, mapCallError(err)
	}
	if s.logger != nil {
		s.logger.Printf("call_open: %s (%s/%s, mode=%s)", callID, service, req.Action, mode)
	}
	return protocol.CallOpenResult{CallID: callID}, nil
}

// controlCall 执行 call_control（S-001 §3.4）。
//
// 幂等：同 control_id 重放直接返回首次结果（call_controls 表）；结果还没落库时回 conflict。
// 归属：先按目标 call 的 work + 帧头 from 授权（authorizeCallOp），且授权在读控制记录之前，
// 避免通过 control_id 探知别的 work 的调用细节。
// 控制语义：未注入 owner 客户端时 pause / resume 回 unavailable 且不改状态；cancel 可本地执行
// （可暂停 → cancelled；不可暂停 → unknown + remote_may_continue）。
func (s *Server) controlCall(ctx context.Context, body []byte, c caller) (protocol.CallControlResult, error) {
	var req protocol.CallControlPayload
	if err := protocol.DecodeRaw(body, &req); err != nil {
		return protocol.CallControlResult{}, callsError(spv2.CodeInvalidArgument, "call_control body 无效: "+err.Error())
	}
	id := strings.TrimSpace(req.ID)
	controlID := strings.TrimSpace(req.ControlID)
	op := strings.ToLower(strings.TrimSpace(req.Op))
	if id == "" || controlID == "" || op == "" {
		return protocol.CallControlResult{}, callsError(spv2.CodeInvalidArgument, "call_control: id / control_id / op 必填")
	}
	switch op {
	case "pause", "resume", "cancel":
	default:
		return protocol.CallControlResult{}, callsError(spv2.CodeInvalidArgument,
			fmt.Sprintf("call_control: op %q 非法（pause|resume|cancel）", op))
	}
	if c.anonymous() {
		return protocol.CallControlResult{}, authDenied("call_control", "调用方身份为空，拒绝操作")
	}

	callRow, err := s.cfg.Store.GetCallMeta(ctx, id)
	if err != nil {
		return protocol.CallControlResult{}, mapCallError(err)
	}
	// 跨 work 的 id（含 control_id 重放路径）一律拒绝，且拒绝发生在读控制记录之前。
	if err := s.authorizeCallOp(ctx, callRow, c, "call_control", protocol.CapSessionWrite); err != nil {
		return protocol.CallControlResult{}, err
	}

	// 先按目标 work 授权，再重放首次结果。重放不要求当前调用仍可控制。
	if first, ok, err := s.replayControl(ctx, controlID, callRow.ID, op); ok || err != nil {
		return first, err
	}

	if callRow.Observe == store.CallObserveClosed {
		return protocol.CallControlResult{}, callsError(spv2.CodeConflict,
			fmt.Sprintf("call_control: call %s 已关闭", id))
	}
	if callRow.HandleAmbiguous && (callRow.Pausable || op == "resume") {
		return protocol.CallControlResult{}, callsError(spv2.CodeConflict, "call_control: 执行服务的受理句柄无法唯一定位调用")
	}

	switch op {
	case "pause":
		if !callRow.Pausable {
			return protocol.CallControlResult{}, callsError(spv2.CodeConflict,
				fmt.Sprintf("call_control: call %s 不可暂停（pausable=false）", id))
		}
		return s.pauseCall(ctx, controlID, callRow, req.TTLMS)
	case "resume":
		if callRow.Exec != store.CallExecPaused {
			return protocol.CallControlResult{}, callsError(spv2.CodeConflict,
				fmt.Sprintf("call_control: resume 只能从 paused → running（当前 exec=%s）", callRow.Exec))
		}
		return s.resumeCall(ctx, controlID, callRow, req.TTLMS)
	case "cancel":
		if isTerminalExec(callRow.Exec) {
			return protocol.CallControlResult{}, callsError(spv2.CodeConflict,
				fmt.Sprintf("call_control: call %s 已结束（exec=%s），不能再取消", id, callRow.Exec))
		}
		return s.cancelCall(ctx, controlID, callRow, req.TTLMS)
	}
	return protocol.CallControlResult{}, callsError(spv2.CodeInternal, "call_control: 未处理的分支 "+op)
}

// pauseCall 向 owner 发起暂停握手（S-001 §3.4 / §5.1）。
//
// 只有 owner 明确回答 paused（或空串确认）才写 paused。报错 / 超时 / 非预期回答都只把
// 观察维置为 not_waiting 并记 pause_failed：执行维与 phase 保持原值——ACK 丢失时
// owner 可能其实已经暂停，但 session 不能据此写 paused，更不能写终态 phase。
func (s *Server) pauseCall(ctx context.Context, controlID string, row store.CallRow, ttlMS int64) (protocol.CallControlResult, error) {
	client := s.owner()
	if client == nil {
		// 没有 owner：没有谁能确认暂停，不能本地假装成功（否则会误导调用方与恢复逻辑）。
		return protocol.CallControlResult{}, callsError(spv2.CodeUnavailable,
			"call_control: pause 需要 owner 确认；当前未注入执行服务客户端，不能标记 paused")
	}
	// pause 只对「已受理」的调用有意义：created 是本地意图，还没派发（§3.0.2）。
	if row.Exec != store.CallExecRunning && row.Exec != store.CallExecUnknown {
		return protocol.CallControlResult{}, callsError(spv2.CodeConflict,
			fmt.Sprintf("call_control: pause 只能作用于已受理的调用（当前 exec=%s）", row.Exec))
	}
	if strings.TrimSpace(row.RemoteItemID) == "" {
		return protocol.CallControlResult{}, callsError(spv2.CodeUnavailable,
			fmt.Sprintf("call_control: pause %s 没有 owner 受理句柄（remote_item_id 未回填），无法向 owner 确认", row.ID))
	}
	if first, claimed, err := s.claimControl(ctx, controlID, row, "pause"); err != nil || !claimed {
		return first, err
	}
	cctx, cancel := ownerControlContext(ctx, ttlMS)
	defer cancel()
	confirmedExec, err := client.Pause(cctx, row.Service, row.RemoteItemID)
	if err != nil || !ownerConfirmed(confirmedExec, store.CallExecPaused) {
		if s.logger != nil {
			s.logger.Printf("call_control: pause %s 未获 owner 确认（err=%v exec=%q），保持 exec=%s",
				row.ID, err, confirmedExec, row.Exec)
		}
		return s.finishControl(ctx, controlID, row, "pause", store.ControlChange{
			ControlResult: store.ControlResult{Observe: store.CallObserveNotWaiting, Exec: row.Exec, Reason: "pause_failed"}, Phase: row.Phase,
		})
	}
	return s.finishControl(ctx, controlID, row, "pause", store.ControlChange{
		ControlResult: store.ControlResult{Observe: store.CallObserveNotWaiting, Exec: store.CallExecPaused, Reason: "pause_confirmed"},
		Phase:         phaseAfterOwnerConfirmation(row.Phase),
	})
}

// resumeCall 向 owner 发起恢复握手（S-001 §3.4）。
// 成功（owner 确认在跑）才写 running + waiting；失败保持原状态，只记 resume_failed。
func (s *Server) resumeCall(ctx context.Context, controlID string, row store.CallRow, ttlMS int64) (protocol.CallControlResult, error) {
	client := s.owner()
	if client == nil {
		return protocol.CallControlResult{}, callsError(spv2.CodeUnavailable,
			"call_control: resume 需要 owner 确认；当前未注入执行服务客户端，不能标记 running")
	}
	if strings.TrimSpace(row.RemoteItemID) == "" {
		return protocol.CallControlResult{}, callsError(spv2.CodeUnavailable,
			fmt.Sprintf("call_control: resume %s 没有 owner 受理句柄（remote_item_id 未回填），无法向 owner 确认", row.ID))
	}
	if first, claimed, err := s.claimControl(ctx, controlID, row, "resume"); err != nil || !claimed {
		return first, err
	}
	cctx, cancel := ownerControlContext(ctx, ttlMS)
	defer cancel()
	confirmedExec, err := client.Resume(cctx, row.Service, row.RemoteItemID)
	if err != nil || !ownerConfirmed(confirmedExec, store.CallExecRunning) {
		if s.logger != nil {
			s.logger.Printf("call_control: resume %s 未获 owner 确认（err=%v exec=%q），保持 exec=%s",
				row.ID, err, confirmedExec, row.Exec)
		}
		return s.finishControl(ctx, controlID, row, "resume", store.ControlChange{
			ControlResult: store.ControlResult{Observe: row.Observe, Exec: row.Exec, Reason: "resume_failed"}, Phase: row.Phase,
		})
	}
	return s.finishControl(ctx, controlID, row, "resume", store.ControlChange{
		ControlResult: store.ControlResult{Observe: store.CallObserveWaiting, Exec: store.CallExecRunning, Reason: "resume_confirmed"},
		Phase:         phaseAfterOwnerConfirmation(row.Phase),
	})
}

// cancelCall 执行取消（S-001 §3.4）。
//
// 取消生效时观察维为 closed。若执行状态未知，批次仍需等待执行端的最终报告。
//   - 未注入 owner（本地语义）：可暂停 → cancelled；不可暂停 → unknown + remote_may_continue；
//   - 注入 owner 且不可暂停：不发控制（发了也停不下来），closed/unknown + remote_may_continue，
//     reason=cancelled_local；
//   - 注入 owner 且可暂停、但没有受理句柄（remote_item_id 未回填）：没有对象可问，
//     不假发控制帧，closed/unknown + remote_may_continue，reason=cancel_unconfirmed；
//   - 注入 owner 且可暂停、有受理句柄：问 owner；确认 → closed/cancelled；未确认（报错/超时/ACK 丢失/回答还在跑）→
//     closed/unknown + remote_may_continue，reason=cancel_unconfirmed，不写 phase。
func (s *Server) cancelCall(ctx context.Context, controlID string, row store.CallRow, ttlMS int64) (protocol.CallControlResult, error) {
	if first, claimed, err := s.claimControl(ctx, controlID, row, "cancel"); err != nil || !claimed {
		return first, err
	}
	client := s.owner()
	var exec, phase, reason string
	remoteMayContinue := false

	switch {
	case client == nil:
		// 没有 owner 可问：保留本地取消语义。
		if row.Pausable {
			exec, phase, reason = store.CallExecCancelled, store.CallPhaseCancelled, "cancelled"
		} else {
			exec, phase, reason = store.CallExecUnknown, "", "remote_may_continue"
			remoteMayContinue = true
		}
	case !row.Pausable:
		// 不可暂停调用：取消只能保证 session 不再等，远端可能还在继续（S-001 §3.4）。
		exec, phase, reason = store.CallExecUnknown, "", "cancelled_local"
		remoteMayContinue = true
	case strings.TrimSpace(row.RemoteItemID) == "":
		// 可暂停但还没回填受理句柄：也许已派发、只是回填丢了；不能凭「本地没有句柄」
		// 断言远端已停，也不猜一个 id 去发控制帧。
		exec, phase, reason = store.CallExecUnknown, "", "cancel_unconfirmed"
		remoteMayContinue = true
	default:
		cctx, cancel := ownerControlContext(ctx, ttlMS)
		defer cancel()
		confirmedExec, err := client.Cancel(cctx, row.Service, row.RemoteItemID)
		if err != nil || !ownerConfirmed(confirmedExec, store.CallExecCancelled) {
			// 取消未获确认：不能假装执行侧已停，也不写终态 phase。
			// owner 明确回答「还在跑」（exec=running）同样是未确认——把它记成 cancelled 是造假。
			if s.logger != nil {
				s.logger.Printf("call_control: cancel %s 未获 owner 确认（err=%v exec=%q），标 remote_may_continue",
					row.ID, err, confirmedExec)
			}
			exec, phase, reason = store.CallExecUnknown, "", "cancel_unconfirmed"
			remoteMayContinue = true
		} else {
			exec, phase, reason = store.CallExecCancelled, store.CallPhaseCancelled, "cancelled"
		}
	}

	return s.finishControl(ctx, controlID, row, "cancel", store.ControlChange{
		ControlResult: store.ControlResult{Observe: store.CallObserveClosed, Exec: exec, Reason: reason},
		Phase:         phase, RemoteMayContinue: remoteMayContinue,
	})
}

func (s *Server) replayControl(ctx context.Context, controlID, callID, op string) (protocol.CallControlResult, bool, error) {
	first, ok, err := s.cfg.Store.GetControl(ctx, controlID)
	if err != nil || !ok {
		return protocol.CallControlResult{}, false, mapCallError(err)
	}
	// 冲突时不能回显其他调用的参数。
	if first.CallID != callID || first.Op != op {
		return protocol.CallControlResult{}, true, callsError(spv2.CodeConflict, "call_control: control_id 已被其它调用或操作使用")
	}
	if first.Reason == store.ControlSuperseded {
		return protocol.CallControlResult{}, true, callsError(spv2.CodeConflict, "call_control: 控制返回前调用状态已变化")
	}
	if first.Result == "" {
		return protocol.CallControlResult{}, true, callsError(spv2.CodeConflict, "call_control: 控制结果待核实，请查询调用状态")
	}
	return protocol.CallControlResult{ID: callID, ControlID: controlID, Observe: first.Observe, Exec: first.Exec, Reason: first.Reason}, true, nil
}

// 首次读取与下发之间可能已有并发请求抢先占位。未取得占位时只允许读回。
func (s *Server) claimControl(ctx context.Context, controlID string, row store.CallRow, op string) (protocol.CallControlResult, bool, error) {
	claimed, err := s.cfg.Store.ClaimControl(ctx, controlID, op, row)
	if err != nil || claimed {
		return protocol.CallControlResult{}, claimed, mapCallError(err)
	}
	first, ok, err := s.replayControl(ctx, controlID, row.ID, op)
	if err == nil && !ok {
		err = callsError(spv2.CodeConflict, "call_control: 下发前调用状态已变化")
	}
	return first, false, err
}

func (s *Server) finishControl(ctx context.Context, controlID string, row store.CallRow, op string, next store.ControlChange) (protocol.CallControlResult, error) {
	// 请求可能随 owner 超时而结束。仅给本地落账留出有限时间，不延长网络调用。
	commitCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := s.cfg.Store.CommitControl(commitCtx, controlID, op, row, next); err != nil {
		return protocol.CallControlResult{}, mapCallError(err)
	}
	return protocol.CallControlResult{ID: row.ID, ControlID: controlID, Observe: next.Observe, Exec: next.Exec, Reason: next.Reason}, nil
}

// callStatus 按 ids 读调用状态（对账读取；S-001 §3.5 / §5.4）。
//
// 未注入 OwnerClient 时 owner_recovery_complete 恒 false，items 只回本地账本；
// 注入后按 owner service 分批询问，**问的是 calls.remote_item_id（owner 的受理句柄），
// 不是 memory 的 call_id**：
//   - owner 报错 / 超时（离线）：整体 recovery_complete=false，本地观测原样返回，
//     **不**把「问不到」判 orphaned（§3.5 规则 1）；
//   - owner 恢复完整（recoveryComplete=true）但明确不认识某个本地已知 call：
//     执行真相丢失（§5.4 灾难路径），报告 exec=unknown、phase=orphaned；
//   - 还没有受理句柄的 call（remote_item_id 为空，多半是 created）：没有对象可问，
//     保持本地观测，**不**判 orphaned——「没回填句柄」不是「owner 不认识」；
//   - 本地账本完全查不到的 id：没有 service 可问，保持 unknown（不回 exec/phase，
//     更不判 orphaned）——这是「问不到 ≠ 不存在」的硬边界；
//   - owner 认识的 call 按其返回的 exec 上报（只读对账，本地账本不动）。
//
// 等待期间不占用数据库连接。收到回答后复核归属与状态，周期对账在 reconcile.go。
// 归属：与 call_control 同口径（authorizeCallOp）逐 id 校验；任一本地已知 id
// 跨 work / 身份不符即整体 permission_denied，不通过 items 泄漏别的 work 的调用。
func (s *Server) callStatus(ctx context.Context, body []byte, c caller) (protocol.CallStatusResult, error) {
	var req protocol.CallStatusPayload
	if err := protocol.DecodeRaw(body, &req); err != nil {
		return protocol.CallStatusResult{}, callsError(spv2.CodeInvalidArgument, "call_status body 无效: "+err.Error())
	}
	out := protocol.CallStatusResult{OwnerRecoveryComplete: false, Items: []protocol.CallStatusItem{}}
	if len(req.IDs) == 0 {
		return out, callsError(spv2.CodeInvalidArgument, "call_status: ids 不能为空")
	}
	if len(req.IDs) > 100 {
		return out, callsError(spv2.CodeInvalidArgument,
			fmt.Sprintf("call_status: 单批最多 100 个 id（收到 %d）", len(req.IDs)))
	}
	if c.anonymous() {
		return out, authDenied("call_status", "调用方身份为空，拒绝操作")
	}

	// 查询前先整体检查归属，任一项无权访问时不向任何执行服务发请求。
	ids := make([]string, 0, len(req.IDs))
	for _, raw := range req.IDs {
		if id := strings.TrimSpace(raw); id != "" {
			ids = append(ids, id)
		}
	}
	rows, err := s.cfg.Store.StatusRows(ctx, ids)
	if err != nil {
		return out, mapCallError(err)
	}
	client := s.owner()
	type statusBatch struct {
		ids      []string
		states   map[string]string
		complete bool
	}
	byService := map[string]*statusBatch{}
	queued := make(map[string]bool, len(rows))
	for _, id := range ids {
		row, ok := rows[id]
		if !ok || queued[id] {
			continue
		}
		queued[id] = true
		if err := s.authorizeCallOp(ctx, row, c, "call_status", protocol.CapSessionRead); err != nil {
			return out, err
		}
		if client == nil || !canQueryOwner(row) {
			continue
		}
		batch := byService[row.Service]
		if batch == nil {
			batch = &statusBatch{}
			byService[row.Service] = batch
		}
		batch.ids = append(batch.ids, row.RemoteItemID)
	}
	forEachOwner(ctx, byService, func(service string, batch *statusBatch) {
		got, complete, err := queryOwner(ctx, client, service, batch.ids)
		if err != nil {
			if s.logger != nil {
				s.logger.Printf("call_status: owner %s 对账失败（%v），保持本地观测", service, err)
			}
			return
		}
		batch.states, batch.complete = got, complete
	})
	complete := len(byService) > 0
	for _, batch := range byService {
		complete = complete && batch.complete
	}

	// 等待期间可能收到真实回报或同一服务复用了句柄。已改变的项只读回本地状态，
	// 此时整批不能承诺恢复完整。只处理最初授权过的记录。
	current := rows
	if len(byService) > 0 {
		current, err = s.cfg.Store.StatusRows(ctx, ids)
		if err != nil {
			return out, mapCallError(err)
		}
	}
	for id, before := range rows {
		if !sameStatusTarget(before, current[id]) || before.HandleAmbiguous {
			complete = false
		}
	}
	for _, id := range ids {
		before, known := rows[id]
		row, present := current[id]
		if !known || !present || before.Work != row.Work {
			out.Items = append(out.Items, protocol.CallStatusItem{ID: id})
			continue
		}
		item := callStatusItemFor(row)
		if row.HandleAmbiguous && row.Observe != store.CallObserveClosed && !isTerminalExec(row.Exec) {
			item.Exec, item.Phase = store.CallExecUnknown, ""
		} else if batch := byService[row.Service]; batch != nil && canQueryOwner(row) && sameStatusTarget(before, row) {
			if exec, found := batch.states[row.RemoteItemID]; found {
				item.Exec = exec
				if exec != protocol.OwnerExecUnknown {
					item.Phase = phaseAfterOwnerConfirmation(item.Phase)
				}
			} else if complete && row.Observe != store.CallObserveClosed {
				item.Exec, item.Phase = store.CallExecUnknown, store.CallPhaseOrphaned
			}
		}
		out.Items = append(out.Items, item)
	}
	out.OwnerRecoveryComplete = complete
	return out, nil
}

func phaseAfterOwnerConfirmation(phase string) string {
	if phase == store.CallPhaseOrphaned {
		return ""
	}
	return phase
}

func sameStatusTarget(a, b store.CallRow) bool {
	return a.Work == b.Work && a.Service == b.Service && a.RemoteItemID == b.RemoteItemID &&
		a.UpdatedAt == b.UpdatedAt && a.Exec == b.Exec && a.Observe == b.Observe && a.Phase == b.Phase &&
		a.RemoteMayContinue == b.RemoteMayContinue && a.HandleAmbiguous == b.HandleAmbiguous
}

func canQueryOwner(row store.CallRow) bool {
	// 结束等待后，远端可能还在跑。允许用户主动核实，不改写已确认的终态。
	return row.Service != "" && strings.TrimSpace(row.RemoteItemID) != "" && !row.HandleAmbiguous &&
		(row.Observe != store.CallObserveClosed || row.RemoteMayContinue) && !isTerminalExec(row.Exec)
}

// callStatusItemFor 把本地 call 行投影成对账项（owner 的答案覆盖 exec 之前在调用方处做）。
func callStatusItemFor(row store.CallRow) protocol.CallStatusItem {
	return protocol.CallStatusItem{
		ID:           row.ID,
		Observe:      row.Observe,
		Exec:         row.Exec,
		Phase:        row.Phase,
		OwnerService: row.Service,
		UpdatedAt:    row.UpdatedAt,
	}
}

// residentListFor 是 resident_list 的实现（handler 解码后直接调；单测也可直接调）。
// owner 来自载荷 work（缺省 frame.work）对应的 works 行；解析不到 work 即 not_found。
// 授权与 authorizeWork 同口径（第四步 B4）：身份必须是该 work 的 agent / owner / entry；
// 匿名一律拒绝，帧里自带的 authority 不参与判定。
func (s *Server) residentListFor(ctx context.Context, req residentListRequest, c caller) (protocol.ResidentListResult, error) {
	out := protocol.ResidentListResult{Items: []protocol.ResidentItem{}}
	work := strings.TrimSpace(req.Work)
	if work == "" {
		return out, callsError(spv2.CodeInvalidArgument,
			"resident_list: work 必填（payload.work 与 frame.work 都为空，无法解析常驻目录归属）")
	}
	if c.anonymous() {
		return out, authDenied("resident_list", "调用方身份为空，拒绝操作")
	}
	w, err := s.cfg.Store.GetWork(ctx, work)
	if err != nil {
		return out, mapCallError(err)
	}
	if err := authorizeWork(w, c.identity()); err != nil {
		return out, authDenied("resident_list", "无权查看该 work 的常驻目录")
	}
	owner := strings.TrimSpace(w.Owner.ID)
	if owner == "" {
		return out, callsError(spv2.CodeInvalidArgument,
			fmt.Sprintf("resident_list: work %s 没有 owner，无法解析常驻目录归属", work))
	}
	limit := req.Limit
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}
	rows, err := s.cfg.Store.ListResident(ctx, owner, limit, req.Cursor)
	if err != nil {
		return out, mapCallError(err)
	}
	for _, row := range rows {
		title := row.Action
		if title == "" {
			title = row.Service
		}
		out.Items = append(out.Items, protocol.ResidentItem{
			ID:           row.ID,
			Kind:         "call",
			Title:        title,
			Observe:      row.Observe,
			Exec:         row.Exec,
			Phase:        row.Phase,
			OwnerService: row.Service,
			// conversation_id 是 memory 自己的不透明会话标识；不做路径脱敏，
			// 路径脱敏属于 experience。
			OriginSession: row.ConversationID,
			CreatedAt:     row.CreatedAt,
			UpdatedAt:     row.UpdatedAt,
		})
	}
	if len(rows) == limit {
		out.Next = rows[len(rows)-1].ID
	}
	return out, nil
}

// ---------- 原生 handler（解码 / 回包） ----------

func (s *Server) nativeCallOpen(ctx context.Context, call *spv2.Call) error {
	out, err := s.openCall(ctx, call.Frame.Body, s.callerOf(call))
	if err != nil {
		return replyCallsError(call, err)
	}
	return call.Reply(out)
}

func (s *Server) nativeCallControl(ctx context.Context, call *spv2.Call) error {
	out, err := s.controlCall(ctx, call.Frame.Body, s.callerOf(call))
	if err != nil {
		return replyCallsError(call, err)
	}
	return call.Reply(out)
}

func (s *Server) nativeCallStatus(ctx context.Context, call *spv2.Call) error {
	out, err := s.callStatus(ctx, call.Frame.Body, s.callerOf(call))
	if err != nil {
		return replyCallsError(call, err)
	}
	return call.Reply(out)
}

func (s *Server) nativeResidentList(ctx context.Context, call *spv2.Call) error {
	var req residentListRequest
	if err := call.Frame.DecodeBody(&req); err != nil {
		return call.ReplyError(spv2.CodeInvalidArgument, "resident_list body 无效: "+err.Error(), false, nil)
	}
	// payload 没带 work 时回退到帧头 work（调用方 work）。
	if strings.TrimSpace(req.Work) == "" {
		req.Work = call.WorkID()
	}
	out, err := s.residentListFor(ctx, req, s.callerOf(call))
	if err != nil {
		return replyCallsError(call, err)
	}
	return call.Reply(out)
}
