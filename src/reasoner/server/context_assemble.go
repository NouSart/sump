package server

// 上下文本地拼装：session 的 context_base 只回**基座**（messages / task / work），
// experience 只产生四节记忆（core / relevant / experience / others）——拼成一条 system
// 记忆块、以及它插在基座消息链的哪里，都由 reasoner 自己决定。
//
// 下面的 BuildText / BuildMemory / Inject 与 memory/facade/compose 的逻辑等价（本服务的
// 上下文本来由门面注入，现在自己拼）；唯一改动的文案是「经验线头」里深挖工具名
// memory__dig → experience__dig（reasoner 侧工具全名是「服务__动作」）。
// reasoner 不 import memory… 的任何包：跨服务只有 SPv2 协议（架构红线）。
//
// experience 是**软依赖**：名册里没有 / 调用出错 / 超时都只降级（记日志 + 指标 + 一条
// system 提示），本轮照常调 LLM；session 仍是硬依赖——拿不到基座本轮不启动（见 fetchContext）。

import (
	"context"
	"fmt"
	"strings"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/reasoner/payloads"
)

// MemoryPrefix 是记忆消息的内容前缀（用于识别并替换自己的旧注入）。
const MemoryPrefix = "【记忆】"

// MemoryDegradedNotice 是长期记忆不可用时插进上下文的 system 提示。
// 不伪造空的记忆块：模型看到的是「这次没有记忆」，而不是一份空记忆。
const MemoryDegradedNotice = "（长期记忆本次不可用）"

// experience 降级原因：指标 reason 标签的取值域只有这三档（低基数）。
const (
	experienceDegradedAbsent  = "absent"  // 名册里没有经验服务
	experienceDegradedError   = "error"   // 调用失败 / 回执无法解码
	experienceDegradedTimeout = "timeout" // 过了 experience.timeout_ms 还没回来
)

// BuildText 把历史消息拼成“用户: … / 助手: …”的记忆文本。
func BuildText(history []protocol.Message) string {
	var b strings.Builder
	for _, m := range history {
		switch m.Role {
		case "user":
			b.WriteString("用户: ")
		case "assistant":
			b.WriteString("助手: ")
		default:
			continue
		}
		b.WriteString(strings.TrimSpace(m.Content))
		b.WriteString("\n")
	}
	return strings.TrimSpace(b.String())
}

// BuildMemory 组装记忆文本：最近对话（可选）+ 核心记忆 + 相关记忆 + 经验线头 + 其他会话。
// 基座消息链里已经带着历史，reasoner 传 nil history，只拼 experience 四节。
func BuildMemory(history []protocol.Message, core, relevant, experience, others []string) string {
	var sections []string
	if text := BuildText(history); text != "" {
		sections = append(sections, "（最近对话）\n"+text)
	}
	if len(core) > 0 {
		sections = append(sections, "（核心记忆）\n"+strings.Join(core, "\n"))
	}
	if len(relevant) > 0 {
		sections = append(sections, "（相关记忆）\n"+strings.Join(relevant, "\n"))
	}
	if len(experience) > 0 {
		sections = append(sections, "（经验线头）\n"+
			"以下是以前干过的同类事，每条一行；想深挖就调 experience__dig（按 id）。\n"+
			strings.Join(experience, "\n"))
	}
	if len(others) > 0 {
		sections = append(sections, "（其他会话）\n"+
			"这些是别的会话**在做什么**的摘要；你看不到它们的对话、工具输出与文件。\n"+
			strings.Join(others, "\n"))
	}
	return strings.Join(sections, "\n\n")
}

// Inject 将记忆文本注入消息链：替换已有记忆块，否则插到第一条 system 之后。
// 入参 / 出参都是 session 的基座投影（LLMMessage），不经过旧 Message 形状。
func Inject(messages []protocol.LLMMessage, memoryText string) []protocol.LLMMessage {
	out := make([]protocol.LLMMessage, 0, len(messages)+1)
	placed := false
	for _, m := range messages {
		if m.Role == "system" && strings.HasPrefix(m.Content, MemoryPrefix) {
			if memoryText != "" && !placed {
				out = append(out, protocol.LLMMessage{Role: "system", Content: MemoryPrefix + "\n" + memoryText})
				placed = true
			}
			continue
		}
		out = append(out, m)
		if memoryText != "" && !placed && m.Role == "system" {
			out = append(out, protocol.LLMMessage{Role: "system", Content: MemoryPrefix + "\n" + memoryText})
			placed = true
		}
	}
	if memoryText != "" && !placed {
		out = append([]protocol.LLMMessage{{Role: "system", Content: MemoryPrefix + "\n" + memoryText}}, out...)
	}
	return out
}

// assembleMemory 在基座消息链上拼装 experience 四节：成功时结果与原来经门面得到的上下文
// 等价（记忆块紧跟第一条 system 之后）；experience 缺席 / 出错 / 超时只降级，不改变本轮能否启动。
// viewer 是结果归属方（帧头 from），origin 是会话号，trace 原样作为链路 id 传下去。
func (s *Server) assembleMemory(ctx context.Context, messages []protocol.LLMMessage, viewer, origin, trace string) []protocol.LLMMessage {
	name := s.experienceName()
	// 名册里没有 experience：跳过（不调、不伪造空记忆块）。
	if _, _, err := s.Resolve(name); err != nil {
		s.degradeExperience(experienceDegradedAbsent, fmt.Errorf("经验服务 %s 不在名册里: %w", name, err))
		return injectSystemAfterFirst(messages, MemoryDegradedNotice)
	}
	callCtx, cancel := context.WithTimeout(ctx, s.experienceTimeout())
	defer cancel()
	raw, err := s.Call(callCtx, name, "inject", payloads.InjectPayload{
		Viewer: viewer,
		Origin: origin,
		Query:  recallQuery(messages),
	}, trace)
	if err != nil {
		reason := experienceDegradedError
		if callCtx.Err() == context.DeadlineExceeded {
			reason = experienceDegradedTimeout
		}
		s.degradeExperience(reason, fmt.Errorf("经验服务 %s 的 inject 失败: %w", name, err))
		return injectSystemAfterFirst(messages, MemoryDegradedNotice)
	}
	var injected payloads.InjectResult
	if err := protocol.DecodeRaw(raw, &injected); err != nil {
		s.degradeExperience(experienceDegradedError, fmt.Errorf("inject 回执无法解码: %w", err))
		return injectSystemAfterFirst(messages, MemoryDegradedNotice)
	}
	memoryText := BuildMemory(nil, injected.Core, injected.Relevant, injected.Experience, injected.Others)
	return Inject(messages, memoryText)
}

// recallQuery 取最后一条非空 user 消息作为召回查询（基座里历史已按 seq 排好）。
// 与门面同口径：查询就是用户刚说的那句话的投影。
func recallQuery(messages []protocol.LLMMessage) string {
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i].Role == "user" && strings.TrimSpace(messages[i].Content) != "" {
			return messages[i].Content
		}
	}
	return ""
}

// injectSystemAfterFirst 把一条 system 消息插到第一条 system 之后（基座没有 system 就放最前）：
// 降级提示与记忆块同位置，模型看到的上下文结构不因 experience 是否可用而变。
func injectSystemAfterFirst(messages []protocol.LLMMessage, content string) []protocol.LLMMessage {
	out := make([]protocol.LLMMessage, 0, len(messages)+1)
	placed := false
	for _, m := range messages {
		out = append(out, m)
		if !placed && m.Role == "system" {
			out = append(out, protocol.LLMMessage{Role: "system", Content: content})
			placed = true
		}
	}
	if !placed {
		out = append([]protocol.LLMMessage{{Role: "system", Content: content}}, out...)
	}
	return out
}

// degradeExperience 记一条日志与一个低基数指标：降级必须看得见，不能悄悄没有记忆。
func (s *Server) degradeExperience(reason string, err error) {
	if s.logger != nil {
		s.logger.Printf("长期记忆本次不可用（%s）：%v", reason, err)
	}
	if m := s.metricsRegistry(); m != nil {
		m.Counter("sump_experience_degraded_total", "Experience (long-term memory) degradations",
			map[string]string{"reason": reason}, 1)
	}
}
