package session

// wake（第三步 M2 S1b）：把一次触发持久化为待处理，并尽力通知该 work 的 agent。
//
//   - 持久化：EnsureTriggerPending 幂等建 pending 触发——已存在不重复建，completed
//     不重新打开，running / completing 的既有认领围栏不动。
//   - 通知：向 works.agent 的服务发一帧 resume（经名册解析，不硬编码服务名），载荷
//     {work, trigger, phase:"reason"}。通知是 best-effort：失败只记日志与低基数指标，
//     **不影响触发已持久化的事实**（下一小块的对账会兜底重新唤醒）。
//   - 回执 {pending}：pending=true 表示触发已登记为待处理（新建或既有）并已尽力通知；
//     pending=false 表示触发已 completed，不重开、不通知。
//
// 鉴权：调用方必须是该 work 的 agent / 入口 / owner / runtime（authorizeTargetWork，
// 与 store / context 同口径）——入口投递用户消息后要能 wake，所以入口也算。
// 授权先于任何读写，越权零副作用。work 已终态 → conflict（唤醒一个已收口的 work 无意义）。
//
// 重复唤醒不会重复派发：那是 step_open 的认领围栏 + 开账去重键保证的，不是靠抑制通知。
// 同一触发被重复 wake 时照常通知，agent 的 step_open 会因租约被占而 conflict，不会重开一步。

import (
	"context"
	"reflect"
	"strings"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/session/store"
	"github.com/NouSart/sump/spv2"
)

// wakeNotifyFailureMetric 统计「wake 触发已持久化但通知 agent 失败」的次数（低基数：不带标签）。
const wakeNotifyFailureMetric = "sump_wake_notify_failures_total"

// registerWake 注册 wake（在 registerNative 里调用；不是工具）。
func (s *Server) registerWake() {
	s.HandleNative(wakeMethod(), s.nativeWake)
}

// wakePendingKey 从 protocol.WakeResult 的 msgpack tag 取回执键名：键名只在载荷类型上
// 定义一次（单一真相），名片 Schema 不另抄一份字面量，避免两处漂移。
func wakePendingKey() string {
	f, _ := reflect.TypeOf(protocol.WakeResult{}).FieldByName("Pending")
	return strings.Split(f.Tag.Get("msgpack"), ",")[0]
}

// wakeMethod 是 wake 的服务卡声明。
func wakeMethod() spv2.Method {
	pending := wakePendingKey()
	return spv2.Method{
		Name:        "wake",
		Description: "把触发持久化为待处理并尽力通知 work 的 agent（已存在不重复建；completed 不重开；通知失败不丢唤醒）",
		Input: withDesc(objectSchema(map[string]any{
			"work": stringSchema(),
			"trigger": objectSchema(map[string]any{
				"kind": stringSchema(),
				"item": stringSchema(),
			}, "kind", "item"),
		}, "work", "trigger"), "{work, trigger:{kind,item}}（kind=user|retry|reflect|report…；item 须已落库且属于该 work）"),
		Output: withDesc(objectSchema(map[string]any{
			pending: booleanSchema(),
		}, pending), "{pending}（pending=false = 触发已 completed，不重开、不通知；不暴露给模型）"),
		Tool: false,
	}
}

// nativeWake 是 /spv2 入口：解码 / 鉴权 / 持久化 / 通知都在 wake 里。
func (s *Server) nativeWake(ctx context.Context, call *spv2.Call) error {
	out, err := s.wake(ctx, call.Frame.Body, s.callerOf(call))
	if err != nil {
		return replyContextBaseError(call, err)
	}
	return call.Reply(out)
}

// wake 是共享实现（单测直接构造 body + caller 打这里）。
func (s *Server) wake(ctx context.Context, body []byte, c caller) (any, error) {
	var req protocol.WakePayload
	if err := protocol.DecodeRaw(body, &req); err != nil {
		return nil, v2Error(spv2.CodeInvalidArgument, "wake body 无效: %v", err)
	}
	work := strings.TrimSpace(req.Work)
	kind := strings.TrimSpace(req.Trigger.Kind)
	item := strings.TrimSpace(req.Trigger.Item)
	if work == "" || kind == "" || item == "" {
		return nil, v2Error(spv2.CodeInvalidArgument, "wake: work / trigger.kind / trigger.item 必填")
	}
	// 授权先于触发存在性 / 持久化：越权请求不改任何状态。
	w, err := s.authorizeTargetWork(ctx, work, c, "wake", protocol.CapSessionWrite)
	if err != nil {
		return nil, err
	}
	if spv2.IsTerminal(w.Status) {
		return nil, v2Error(spv2.CodeConflict, "wake: work %s 已终态（%s），不能再唤醒", work, w.Status)
	}
	exists, err := s.cfg.Store.TriggerItemExists(ctx, work, kind, item)
	if err != nil {
		return nil, v2Error(spv2.CodeInternal, "wake: %v", err)
	}
	if !exists {
		return nil, v2Error(spv2.CodeInvalidArgument, "wake: trigger.item %s 未落库或不属于 work %s", item, work)
	}
	state, err := s.cfg.Store.EnsureTriggerPending(ctx, work, kind, item, time.Now())
	if err != nil {
		return nil, v2Error(spv2.CodeInternal, "wake: %v", err)
	}
	if state == store.TriggerStateCompleted {
		// 已完成的触发不重新打开、不再通知（要开始新一轮请换 trigger.item）。
		return protocol.WakeResult{Pending: false}, nil
	}
	s.notifyAgentWake(w, work, kind, item)
	return protocol.WakeResult{Pending: true}, nil
}

// notifyAgentWake 向 works.agent 的服务发一帧 resume（phase=reason，不带 report 摘要）。
// 同步发送、独立超时：触发已持久化，通知是 best-effort——失败只记日志与低基数指标。
func (s *Server) notifyAgentWake(w spv2.Work, work, kind, item string) {
	s.notifyAgentPhase(w, work, kind, item, "reason")
}

// safeNotifyAgentWake 与 notifyAgentWake 相同，但对「服务骨架未启动」的直调场景容错
// （共享实现单测不起骨架，s.Call 会 panic）：通知是 best-effort，绝不能反过来打断落账。
func (s *Server) safeNotifyAgentWake(w spv2.Work, work, kind, item string) {
	defer func() {
		if r := recover(); r != nil {
			if s.logger != nil {
				s.logger.Printf("wake: 通知 agent 跳过（服务未就绪）: work=%s trigger=%s/%s: %v", work, kind, item, r)
			}
		}
	}()
	s.notifyAgentWake(w, work, kind, item)
}

// notifyAgentPhase 是带 phase 的同一帧通知（M2 S1c-2）：reason = 单步推理
// （step_open 回执的 phase 决定 reason / redispatch）；deliver = 交付重发
// （对账对 completing 超时的触发用，reasoner 经 step_open 取同一 deliver_id）。
func (s *Server) notifyAgentPhase(w spv2.Work, work, kind, item, phase string) {
	payload := protocol.ResumePayload{
		Work:    work,
		Trigger: protocol.Trigger{Kind: kind, Item: item},
		Phase:   phase,
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := s.Call(ctx, w.Agent.ID, "resume", payload, work); err != nil {
		s.logger.Printf("wake: 通知 agent %s 失败（触发已持久化，不受影响）: work=%s trigger=%s/%s: %v",
			w.Agent.ID, work, kind, item, err)
		if reg := s.Metrics(); reg != nil {
			reg.Counter(wakeNotifyFailureMetric, "wake 触发持久化后通知 agent 失败的次数", nil, 1)
		}
	}
}

// wakeAfterUserStore 是 store(wake:true) 落库 kind=user 消息后的唤醒：创建 user 触发
// 并尽力通知 agent。work 已终态只入账不唤醒；通知失败不影响落库回执。
func (s *Server) wakeAfterUserStore(work, itemID string) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	w, err := s.cfg.Store.GetWork(ctx, work)
	if err != nil {
		s.logger.Printf("store(wake): 读 work %s 失败（消息已落库，不唤醒）: %v", work, err)
		return
	}
	if spv2.IsTerminal(w.Status) {
		s.logger.Printf("store(wake): work %s 已终态（%s），用户消息只入账不唤醒", work, w.Status)
		return
	}
	if _, err := s.cfg.Store.EnsureTriggerPending(ctx, work, "user", itemID, time.Now()); err != nil {
		s.logger.Printf("store(wake): 持久化 user 触发失败（消息已落库，对账兜底）: work=%s item=%s: %v", work, itemID, err)
	}
	s.notifyAgentWake(w, work, "user", itemID)
}
