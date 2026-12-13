// 会话轨迹：把"思考 / 终端命令 / 终端输出"写进记忆，并顺手推给能显示的入口方。
//
// 记忆是真相（历史回填、跨端一致）；progress 只是让界面不必等到最终答复。
// 写记忆走同步 Call：载荷带 Work 与 ClientItemID，回执里的 item_id 才能被调用方记账
// （用户消息的 item_id 就是本轮 context 的 trigger.item）。progress 仍走 Fire：
// 它是展示面，失败只记日志，不影响推理本身。
package server

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/NouSart/sump/protocol"
	"github.com/NouSart/sump/reasoner/llm"
	"github.com/NouSart/sump/reasoner/payloads"
	"github.com/NouSart/sump/service"
	"github.com/NouSart/sump/spv2"
)

// recordMaxChars 是单条轨迹记录的落库上限：终端输出上限是 256KB，
// 原样存会把库和界面一起撑爆（超出部分标 truncated + 原始字数）。
const recordMaxChars = 8000

// 记录类型（与门户的渲染分支一一对应）。
const (
	kindReasoning  = "reasoning"
	kindToolCall   = "tool_call"
	kindToolResult = "tool_result"
)

// clampRecord 截断过长的记录（按字符切，不切坏 UTF-8）。
func clampRecord(text string) (string, bool) {
	runes := []rune(text)
	if len(runes) <= recordMaxChars {
		return text, false
	}
	return string(runes[:recordMaxChars]), true
}

// recordNamedWake 落一条会话记录：写记忆 + （入口方声明了 progress 时）推一条实况。
// meta 只放**给人看**的附加信息（工具名、命令、call_id…），不放正文。
// wake=true 时 store 载荷带 Wake：会话服务落库 kind=user 消息后创建 user 触发并唤醒
// work.agent（M2 S2-2 入口只登记+唤醒，由账本驱动后续步骤）。
// token 是调用方（入口）的令牌原文：入口代用户讲话的那一跳原样转发，会话服务据此刷新
// works.cap_token（第四步 D3-2）；空串不带。reasoner 自己的账本写入（step 轨迹）不走这里。
// 返回 store 回执里的 item_id；落库失败时返回错误（调用方决定是否中断）。
// （M2 S2-3：旧 record / recordTask / recordNamed 包装已随黑板删除——单步轨迹走 stepRecord。）
func (s *Server) recordNamedWake(cid, boss, trace, taskID, kind, role, content string, meta map[string]any, wake bool, token string) (string, error) {
	if strings.TrimSpace(content) == "" {
		return "", nil
	}
	clamped, truncated := clampRecord(content)
	metaJSON := ""
	if len(meta) > 0 || truncated {
		m := make(map[string]any, len(meta)+2)
		for k, v := range meta {
			m[k] = v
		}
		if truncated {
			m["truncated"] = true
			m["full_chars"] = len([]rune(content))
		}
		if raw, err := json.Marshal(m); err == nil {
			metaJSON = string(raw)
		}
	}

	// seq 用微秒时间戳（与 stepRecord 同口径）：重启后不倒流；不用纳秒是因为门户经
	// JSON 读它，JS number 只能精确表示 2^53，纳秒级会被抹平。进程内单调计数器
	// （memSeq）已随无状态化删除——跨请求不留任何会话状态。
	seq := time.Now().UnixMicro()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	data, err := s.CallWithHeader(ctx, s.sessionName(), "store", protocol.StorePayload{
		ConversationID: cid, Work: trace, TaskID: taskID, Boss: boss, Role: role,
		Content: clamped, Kind: kind, Meta: metaJSON, Seq: seq,
		ClientItemID: s.clientItemID(boss, kind), Wake: wake,
	}, trace, service.CallHeader{Cap: token})
	if err != nil {
		s.logger.Printf("会话 %s：store(%s/%s) 失败: %v", cid, kind, role, err)
		return "", fmt.Errorf("store(%s/%s) 失败: %w", kind, role, err)
	}
	var res protocol.StoreResult
	if err := protocol.DecodeRaw(data, &res); err != nil {
		s.logger.Printf("会话 %s：store(%s/%s) 回执无法解码: %v", cid, kind, role, err)
		return "", fmt.Errorf("store(%s/%s) 回执无法解码: %w", kind, role, err)
	}
	if s.bossWantsProgress(boss) {
		s.Fire(boss, "progress", payloads.ProgressPayload{
			ConversationID: cid, TaskID: taskID, Seq: seq, Kind: kind, Content: clamped, Meta: metaJSON,
			At: time.Now().Format(time.RFC3339Nano),
		}, trace)
	}
	return res.ItemID, nil
}

// clientItemID 生成 store 幂等键（S-001 §3.0 规则 5）：
//   - 用户 / 助手消息：<entry_service>:<entry_item_id>；reasoner 代入口写时 entry_item_id
//     由 reasoner 生成（同一个任务内的每条记录各不相同）；
//   - 其它（reasoning / tool_call / tool_result）：调用方生成的 ULID。
//
// boss 为空或 "self" 时 entry 记 reasoner 自己（结果归属方语义）。
func (s *Server) clientItemID(boss, kind string) string {
	if kind == "user" || kind == "assistant" {
		entry := boss
		if entry == "" || entry == "self" {
			entry = s.cfg.Name
		}
		return entry + ":" + spv2.NewID()
	}
	return spv2.NewID()
}

// bossWantsProgress 判断入口方要不要实况：**只认它自己声明过的 progress**。
// 没声明（比如 QQ）就不推——否则对方只会回一个 unknown action，白报一次失败。
// 名册 method 上的声明是唯一来源；没有 methods 的卡一律视为没声明。
func (s *Server) bossWantsProgress(boss string) bool {
	if boss == "" || boss == "self" {
		return false
	}
	for _, card := range s.Roster() {
		if card.Name != boss {
			continue
		}
		return cardDeclaresProgress(card)
	}
	return false
}

// cardDeclaresProgress 判断一张卡是否声明了 progress 动作：只读 methods。
func cardDeclaresProgress(card protocol.ServiceCard) bool {
	for _, m := range card.Methods {
		if m.Name == "progress" {
			return true
		}
	}
	return false
}

// toolCallTrace 把一次工具调用变成"给人看的命令"：
// 带 command 参数的工具（shell）直接拎出来，其余工具显示 工具名 + 参数原文。
func toolCallTrace(call llm.ToolCall) (string, map[string]any) {
	name := call.Function.Name
	args := strings.TrimSpace(call.Function.Arguments)
	meta := map[string]any{"tool": name, "call_id": call.ID}
	if args != "" {
		var parsed struct {
			Command string `json:"command"`
		}
		if err := json.Unmarshal([]byte(args), &parsed); err == nil && strings.TrimSpace(parsed.Command) != "" {
			return parsed.Command, meta
		}
		return name + " " + args, meta
	}
	return name, meta
}
