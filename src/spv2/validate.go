package spv2

import "fmt"

const reasonUnsupportedContentType = "unsupported_content_type"

func validFromKind(k string) bool {
	switch k {
	case "human", "agent", "service", "system":
		return true
	}
	return false
}

func validToKind(k string) bool {
	switch k {
	case "service", "agent", "work", "capability":
		return true
	}
	return false
}

func validReplyToKind(k string) bool {
	switch k {
	case "human", "agent", "service", "system":
		return true
	}
	return false
}

// Validate 校验帧的结构与语义。
func (f Frame) Validate() error {
	if f.V != ProtocolVersion {
		return ErrCode(CodeInvalidArgument, fmt.Sprintf("v 必须是 %s，收到 %q", ProtocolVersion, f.V), false, nil)
	}
	if f.ID == "" {
		return ErrCode(CodeInvalidArgument, "id 必填", false, nil)
	}
	switch f.Type {
	case TypeCall, TypeReply, TypeEvent, TypeStream:
	default:
		return ErrCode(CodeInvalidArgument, "type 非法: "+f.Type, false, nil)
	}
	if f.Work == "" {
		return ErrCode(CodeInvalidArgument, "work 必填", false, nil)
	}
	switch f.ContentType {
	case "", ContentTypeMsgPack, ContentTypeJSON, ContentTypeText, ContentTypeBinary:
	default:
		return ErrCode(CodeInvalidArgument, "不支持的 content_type: "+f.ContentType, false, map[string]any{"reason": reasonUnsupportedContentType})
	}
	if err := f.validateRefs(); err != nil {
		return err
	}
	// call_id / report_to 是调用账本的两个可选帧头（只增不改，见 Frame 的注释）：
	//   - 都可省略；未设置时编码后不出现该键（omitempty），旧实现照旧互通；
	//   - report_to 非空时自身必须自洽：id 必填、kind 取与 from 相同的集合（补报发给调用方一侧）；
	//   - call_id 不限制格式（非空字符串即可）：它是账本标识，取值空间由账本拥有者决定。
	// 只有 call 帧会填它们；出现在 reply / event / stream 上按未知字段忽略，不因此拒绝帧——
	// 协议已有「未知字段必须忽略」的约定（spec §14），拒绝会打断只增不改的互通（例如新实现
	// 把 call_id 带在进度 event 上），而旧实现根本不会发这两个键，所以不按 type 设限更保守。
	if f.ReportTo != nil {
		if !validReplyToKind(f.ReportTo.Kind) || f.ReportTo.ID == "" {
			return ErrCode(CodeInvalidArgument, "report_to 非法：kind 必须是 human/agent/service/system 且 id 必填", false, nil)
		}
	}
	if f.Error != nil && f.Error.Code == "" {
		return ErrCode(CodeInvalidArgument, "error.code 必填", false, nil)
	}
	// cap（能力令牌）只在 spv2 的帧头里"过路"：格式、签发者与是否过期都由服务骨架
	// 拿名册验签时判断，spv2 不解析它，也不按 type 设限（未知字段必须忽略；
	// 旧实现不认识 cap 时照旧读帧）。因此这里没有校验分支——空串即不上线。
	switch f.Type {
	case TypeCall:
		if f.Method == "" {
			return ErrCode(CodeInvalidArgument, "call.method 必填", false, nil)
		}
		if f.ReplyTo != "" || f.Status != "" || f.Error != nil || f.Stream != nil {
			return ErrCode(CodeInvalidArgument, "call 不得带 reply_to/status/error/stream", false, nil)
		}
	case TypeReply:
		if f.Method != "" || f.Stream != nil {
			return ErrCode(CodeInvalidArgument, "reply 不得带 method/stream", false, nil)
		}
		if f.ReplyTo == "" {
			return ErrCode(CodeInvalidArgument, "reply.reply_to 必填", false, nil)
		}
		if f.Status != StatusOK && f.Status != StatusError {
			return ErrCode(CodeInvalidArgument, "reply.status 必须是 ok/error", false, nil)
		}
		if f.Status == StatusError && f.Error == nil {
			return ErrCode(CodeInvalidArgument, "error reply 必须带 error", false, nil)
		}
		if f.Status == StatusOK && f.Error != nil {
			return ErrCode(CodeInvalidArgument, "ok reply 不得带 error", false, nil)
		}
	case TypeEvent:
		if f.Method == "" {
			return ErrCode(CodeInvalidArgument, "event.method 必填", false, nil)
		}
		if f.ReplyTo != "" || f.Status != "" || f.Error != nil || f.Stream != nil {
			return ErrCode(CodeInvalidArgument, "event 不得带 reply_to/status/error/stream", false, nil)
		}
	case TypeStream:
		if f.Method != "" {
			return ErrCode(CodeInvalidArgument, "stream 不得带 method", false, nil)
		}
		if f.ReplyTo == "" || f.Stream == nil {
			return ErrCode(CodeInvalidArgument, "stream 必须带 reply_to 与 stream", false, nil)
		}
		if f.Stream.ID == "" {
			return ErrCode(CodeInvalidArgument, "stream.id 必填", false, nil)
		}
		if f.Stream.Seq < 1 {
			return ErrCode(CodeInvalidArgument, "stream.seq 必须 >=1", false, nil)
		}
		if f.Stream.End {
			if f.Status != StatusOK && f.Status != StatusError {
				return ErrCode(CodeInvalidArgument, "stream.end 必须带 status", false, nil)
			}
			if f.Status == StatusError && f.Error == nil {
				return ErrCode(CodeInvalidArgument, "error stream.end 必须带 error", false, nil)
			}
			if f.Status == StatusOK && f.Error != nil {
				return ErrCode(CodeInvalidArgument, "ok stream.end 不得带 error", false, nil)
			}
		} else if f.Status != "" || f.Error != nil {
			return ErrCode(CodeInvalidArgument, "非终态 stream 不得带 status/error", false, nil)
		}
	}
	return nil
}

// notDesignedMethods 是 spec §18 明确"未设计"的 method：必须回 not_supported，不能静默成功
// 或退化成 not_found（那会让调用方以为只是拼错了名字）。
var notDesignedMethods = map[string]bool{"spawn": true, "drain": true, "retire": true}

func (f Frame) validateRefs() error {
	if !validFromKind(f.From.Kind) || f.From.ID == "" {
		return ErrCode(CodeInvalidArgument, "from 非法", false, nil)
	}
	if f.Type == TypeReply || f.Type == TypeStream {
		if !validReplyToKind(f.To.Kind) || f.To.ID == "" {
			return ErrCode(CodeInvalidArgument, "reply/stream 的 to 必须是调用方", false, nil)
		}
	} else if !validToKind(f.To.Kind) || f.To.ID == "" {
		return ErrCode(CodeInvalidArgument, "to 非法", false, nil)
	}
	if f.To.Kind == "capability" {
		return ErrCode(CodeNotSupported, "capability 在 v2.1 未设计", false, nil)
	}
	// spec §18：tenant 未设计，字段只保留不依赖——带了 tenant 就明确 not_supported，不能静默忽略。
	if f.From.Tenant != "" || f.To.Tenant != "" {
		return ErrCode(CodeNotSupported, "tenant 在 v2.1 未设计", false, nil)
	}
	return validateAuthority(f.From)
}

func validateAuthority(from Ref) error {
	switch from.Kind {
	case "human":
		if from.Authority != AuthorityOwner && from.Authority != AuthorityNone {
			return ErrCode(CodeInvalidArgument, "human authority 只能是 owner/none", false, nil)
		}
	case "agent":
		switch from.Authority {
		case AuthorityNone, AuthorityRuntime:
		case AuthorityDelegated:
			return ErrCode(CodeNotSupported, "delegated 在 v2.1 未设计", false, nil)
		default:
			return ErrCode(CodePermissionDenied, "agent authority 只能是 none/runtime", false, nil)
		}
	case "service", "system":
		if from.Authority != AuthorityNone {
			return ErrCode(CodePermissionDenied, "service/system authority 必须是 none", false, nil)
		}
	}
	return nil
}

// ValidateTo 校验目标是否就是本服务。
func ValidateTo(f Frame, self Ref) error {
	if f.To.Kind == "service" && f.To.ID != self.ID {
		return ErrCode(CodeInvalidArgument, fmt.Sprintf("消息目标 %s 不是本服务 %s", f.To.ID, self.ID), false, nil)
	}
	return nil
}
