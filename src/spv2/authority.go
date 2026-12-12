package spv2

// 交付 / 控制 / 消息的参考授权助手（第四步 B4）。
//
// 判定只看「调用方身份 + 账本事实」：Kind 说明这一帧是代人类还是智能体发言
// （协议既有的 kind 规则），ID 是身份本身（严格模式下由 hello 验签得到，等于
// 帧的 from.id）。帧里自带的 authority 一律不读——它只是发送方自己填的字符串，
// 任何本机进程都能自称 runtime / owner。
//
// 身份为空（匿名）一律拒绝：没有身份就没有归属。

// AuthorizeDeliver 校验 deliver：只有 work 的 agent 或 owner 可以。
func AuthorizeDeliver(w Work, from Ref) error {
	if from.Kind == "agent" && from.ID != "" && from.ID == w.Agent.ID {
		return nil
	}
	if from.Kind == "human" && from.ID != "" && from.ID == w.Owner.ID {
		return nil
	}
	return ErrCode(CodePermissionDenied, "只有 work 的 agent 或 owner 可以 deliver", false, map[string]any{
		"work": w.ID, "actor": from.ID,
	})
}

// AuthorizeControl 校验 cancel/renew：work 的 owner 或 agent。
func AuthorizeControl(w Work, from Ref) error {
	if from.Kind == "human" && from.ID != "" && from.ID == w.Owner.ID {
		return nil
	}
	if from.Kind == "agent" && from.ID != "" && from.ID == w.Agent.ID {
		return nil
	}
	return ErrCode(CodePermissionDenied, "只有 work 的 owner 或 agent 可以控制 work", false, nil)
}

// AuthorizeMessage 校验 message：owner 或 work 的参与者（agent / participant）。
// authority 不参与判定（帧里自报的值不构成任何权限）。
func AuthorizeMessage(w Work, from Ref) error {
	if from.ID == "" {
		return ErrCode(CodePermissionDenied, "调用方身份为空", false, nil)
	}
	if from.Kind == "human" {
		if from.ID == w.Owner.ID {
			return nil
		}
		return ErrCode(CodePermissionDenied, "human 不是 work owner", false, nil)
	}
	if from.Kind != "agent" {
		return ErrCode(CodePermissionDenied, "只有 human/agent 可以 message", false, nil)
	}
	if from.ID == w.Agent.ID || IsParticipant(w, from) {
		return nil
	}
	return ErrCode(CodePermissionDenied, "agent 不是 work participant", false, nil)
}

// IsParticipant 判断 actor 是否在 participants 中。
func IsParticipant(w Work, actor Ref) bool {
	for _, p := range w.Participants {
		if p.Actor.Kind == actor.Kind && p.Actor.ID == actor.ID && p.Status != "left" {
			return true
		}
	}
	return false
}
