package server

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/myhfw003/large-model-routing-gateway/internal/config"
	"github.com/myhfw003/large-model-routing-gateway/internal/protocol/ir"
	"github.com/myhfw003/large-model-routing-gateway/internal/token"
)

// 压缩旧工具结果的参数（§4.13）。
//
// 工具输出（读文件、跑命令）动辄几万到几十万字符，是长会话上下文的大头；
// 压缩时保留开头与结尾，中间用省略标记代替。
const (
	toolResultKeepHead = 400
	toolResultKeepTail = 200
	// toolResultMinChars 是值得压缩的最小长度：短结果整条留着更省事。
	toolResultMinChars = 1024
)

// trimForContext 在请求超过候选模型上下文上限时压缩/裁剪历史，而不是直接 400（§4.13）。
//
// 固定模型按该模型上限裁剪，否则按模型池最大 context_limit 裁剪；system 永不裁剪。
// 分两步，尽量少丢东西：
//  1. 把最旧的工具结果压成「头 + 省略标记 + 尾」（保留消息与工具调用配对）；
//  2. 仍超预算时从最旧的 user 回合开始整轮丢弃，并清掉失去配对的工具结果。
func (s *Server) trimForContext(req *ir.Request, cfg *config.Config) int {
	limit := 0
	if req.Pin != nil {
		if m, ok := cfg.ModelByRef(req.Pin.Provider, req.Pin.Model); ok {
			limit = m.ContextLimit
		}
	}
	if limit <= 0 {
		for _, m := range cfg.Models {
			if m.IsEnabled() && m.ContextLimit > limit {
				limit = m.ContextLimit
			}
		}
	}
	if limit <= 0 {
		return 0
	}

	reserve := req.Params.MaxOutputTokens
	if reserve <= 0 {
		reserve = 512
	}
	if reserve >= limit {
		reserve = limit / 2
	}
	budget := limit - reserve
	if budget < 1 {
		budget = limit
	}
	est := token.EstimateRequest(req)
	// 软阈值：估算 token 超过 context_limit × compress_ratio 就先压缩旧工具结果，
	// 不等超限。长会话里工具结果占内容九成，不主动压的话每轮重发的整段上下文
	// 都会按全量扣订阅窗口（缓存命中照样扣）。
	compressTarget := budget
	if r := cfg.Context.CompressRatio; r > 0 && r < 1 {
		if t := int(float64(budget) * r); t < compressTarget {
			compressTarget = t
		}
	}
	changed := 0
	if est > compressTarget {
		// 先只压「最近 keep_recent_messages 条之外」的旧工具结果：压缩结果只取决于
		// 内容本身，前缀大部分保持稳定，上游缓存还能命中。
		changed += compressOldToolResults(req, cfg.Context.KeepRecentMessages)
		est = token.EstimateRequest(req)
	}
	if est > budget {
		// 旧工具结果全压完还不够，连最近几轮的也压。
		changed += compressOldToolResults(req, 0)
	}

	dropped := 0
	for token.EstimateRequest(req) > budget && len(req.Messages) > 1 {
		idx := nextUserIndex(req.Messages)
		req.Messages = req.Messages[idx:]
		dropped += idx
		// 裁剪点可能落在回合中间（工具结果上、assistant 上）：把开头不完整
		// 的残段清掉，让历史从一条完整的 user 消息开始（否则上游 400）。
		var incomplete int
		req.Messages, incomplete = dropLeadingIncomplete(req.Messages)
		dropped += incomplete
	}
	if dropped > 0 {
		addAbsorbed(req, fmt.Sprintf("context_trimmed:%d", dropped))
	}
	return changed + dropped
}

// compressOldToolResults 把「最近 keepRecent 条之外」的工具结果压成
// 「头 + 省略标记 + 尾」。返回被压缩的工具结果个数。
//
// 只压缩 tool_result 的正文，不删消息、不动 tool_call 配对，所以压缩后的
// 历史对上游仍然合法；它把「整轮丢弃」从常态降为兜底。
//
// 压缩结果只取决于该工具结果自身的内容，与其它消息无关：随着会话增长，
// 新的旧工具结果被压成长度固定的短文本，前面的部分保持不变，上游前缀缓存
// 仍能命中大段。
func compressOldToolResults(req *ir.Request, keepRecent int) int {
	if keepRecent < 0 {
		keepRecent = 0
	}
	until := len(req.Messages) - keepRecent
	compressed := 0
	for i := 0; i < until; i++ {
		for j := range req.Messages[i].Parts {
			p := &req.Messages[i].Parts[j]
			if p.Kind != ir.PartToolResult {
				continue
			}
			text, ok := toolResultText(p.Output)
			if !ok {
				continue
			}
			stub := compressToolResultText(text)
			if stub == text {
				continue
			}
			out, err := json.Marshal(stub)
			if err != nil {
				continue
			}
			p.Output = out
			compressed++
		}
	}
	if compressed > 0 {
		addAbsorbed(req, fmt.Sprintf("context_compressed:%d", compressed))
	}
	return compressed
}

// compressToolResultText 压缩一段工具结果文本；不够长就原样返回。
func compressToolResultText(text string) string {
	r := []rune(text)
	if len(r) <= toolResultMinChars {
		return text
	}
	keepBefore := toolResultKeepHead + toolResultKeepTail
	if len(r) <= keepBefore {
		return text
	}
	head := string(r[:toolResultKeepHead])
	tail := string(r[len(r)-toolResultKeepTail:])
	return head + fmt.Sprintf("\n…[旧工具结果已压缩，原文 %d 字符]…\n", len(r)) + tail
}

// toolResultText 还原工具结果的文本内容：JSON 字符串，或内容块数组里的 text。
// 解析不了（对象、数字等）返回 false，调用方跳过压缩。
func toolResultText(raw json.RawMessage) (string, bool) {
	if len(raw) == 0 {
		return "", false
	}
	switch raw[0] {
	case '"':
		var s string
		if err := json.Unmarshal(raw, &s); err != nil {
			return "", false
		}
		return s, true
	case '[':
		var blocks []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		}
		if err := json.Unmarshal(raw, &blocks); err != nil {
			return "", false
		}
		var b strings.Builder
		for _, blk := range blocks {
			if blk.Text != "" {
				b.WriteString(blk.Text)
			}
		}
		return b.String(), true
	}
	return "", false
}

// dropLeadingIncomplete 去掉裁剪后开头的不完整残段：孤立的工具结果与领先的
// assistant 消息，让历史从一条完整的 user 消息开始。
//
// Anthropic 协议的 tool_result 装在 user 消息里（parts 为 PartToolResult），
// 只有 OpenAI 协议才是独立的 RoleTool 消息。裁剪点落在工具结果上时，
// 配对的 assistant tool_calls 已经被裁掉，留着会让上游报 400
// 「Messages with role 'tool' must be a response to a preceding message with
// 'tool_calls'」（DeepSeek）或「tool result's tool id(...) not found」（MiniMax）。
//
// 整条只有工具结果的 user 消息整条丢；混有正文的只丢工具结果部分。
// 至少保留一条消息，避免把历史清空。
func dropLeadingIncomplete(msgs []ir.Message) ([]ir.Message, int) {
	dropped := 0
	for len(msgs) > 1 {
		m := msgs[0]
		switch m.Role {
		case ir.RoleTool, ir.RoleAssistant:
			msgs = msgs[1:]
			dropped++
			continue
		case ir.RoleUser:
			hasTool := false
			kept := make([]ir.Part, 0, len(m.Parts))
			for _, p := range m.Parts {
				if p.Kind == ir.PartToolResult {
					hasTool = true
					continue
				}
				kept = append(kept, p)
			}
			if !hasTool {
				return msgs, dropped
			}
			if len(kept) == 0 {
				msgs = msgs[1:]
				dropped++
				continue
			}
			m.Parts = kept
			msgs[0] = m
			return msgs, dropped
		default:
			return msgs, dropped
		}
	}
	return msgs, dropped
}

// nextUserIndex 返回 1 之后第一条 user 消息的位置；没有则丢弃最旧的一条。
func nextUserIndex(msgs []ir.Message) int {
	for i := 1; i < len(msgs); i++ {
		if msgs[i].Role == ir.RoleUser {
			return i
		}
	}
	return 1
}

func addAbsorbed(req *ir.Request, item string) {
	for _, v := range req.Absorbed {
		if v == item {
			return
		}
	}
	req.Absorbed = append(req.Absorbed, item)
}
