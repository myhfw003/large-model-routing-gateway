package server

import (
	"fmt"

	"github.com/myhfw003/large-model-routing-gateway/internal/config"
	"github.com/myhfw003/large-model-routing-gateway/internal/protocol/ir"
	"github.com/myhfw003/large-model-routing-gateway/internal/token"
)

// trimForContext 在请求超过候选模型上下文上限时裁剪历史，而不是直接 400（§4.13）。
//
// 固定模型按该模型上限裁剪，否则按模型池最大 context_limit 裁剪；system 永不裁剪，
// 从最旧的 user 消息开始丢弃，并清理随之失去配对的 tool 消息。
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
	if token.EstimateRequest(req) <= budget {
		return 0
	}

	dropped := 0
	for token.EstimateRequest(req) > budget && len(req.Messages) > 1 {
		idx := nextUserIndex(req.Messages)
		req.Messages = req.Messages[idx:]
		for len(req.Messages) > 0 && req.Messages[0].Role == ir.RoleTool {
			req.Messages = req.Messages[1:]
			dropped++
		}
		dropped += idx
	}
	if dropped > 0 {
		addAbsorbed(req, fmt.Sprintf("context_trimmed:%d", dropped))
	}
	return dropped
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
