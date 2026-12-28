package server

import (
	"net/http"
	"strings"

	"github.com/myhfw003/large-model-routing-gateway/internal/protocol/ir"
)

// 辅助小请求的识别（参考 magpie 对 Claude Code 辅助请求的 inferredKind）。
//
// Claude Code 的 AgentSummary、自动模式分类器、标题生成等请求不带任何标记，
// 但它们不是业务对话：单独标注 Kind 方便统计时区分，也不值得调用意图分类器
// 或思考模型。识别规则故意保持保守（协议 + 固定提示词开头），避免把用户
// 自己发的同样文字误判。

const claudeAgentSummaryPrefix = "describe your most recent action in 3-5 words"

func detectHelperRequest(req *ir.Request) string {
	if req == nil || req.Protocol != "messages" {
		return ""
	}
	text := strings.ToLower(strings.TrimSpace(lastUserText(req)))
	if strings.HasPrefix(text, claudeAgentSummaryPrefix) {
		return "agent_summary"
	}
	return ""
}

// lastUserText 返回最后一条用户消息的正文（只看文本部分，忽略工具结果）。
func lastUserText(req *ir.Request) string {
	for i := len(req.Messages) - 1; i >= 0; i-- {
		m := req.Messages[i]
		if m.Role != ir.RoleUser {
			continue
		}
		var b strings.Builder
		for _, p := range m.Parts {
			if p.Kind == ir.PartText {
				b.WriteString(p.Text)
			}
		}
		if strings.TrimSpace(b.String()) != "" {
			return b.String()
		}
	}
	return ""
}

// helperKind 返回本次请求被识别出的辅助类型；普通请求为空。
func helperKind(r *http.Request) string {
	if v, ok := r.Context().Value(ctxHelperKind).(string); ok {
		return v
	}
	return ""
}
