// Package agent 在协议解码之前识别客户端 Agent，并暴露其默认路由偏好（§4.7 / §4.8）。
//
// 识别失败不影响请求正确性：回落为 OpenAI 兼容 generic，仍能完整服务。
package agent

import (
	"strings"

	"github.com/myhfw003/large-model-routing-gateway/internal/config"
)

// Registry 持有配置中的所有 Agent Profile。
type Registry struct {
	profiles       map[string]config.AgentProfile
	identifyHeader string
}

// New 按配置创建注册表。
func New(cfg *config.Config) *Registry {
	r := &Registry{
		profiles:       make(map[string]config.AgentProfile, len(cfg.Agents.Profiles)),
		identifyHeader: cfg.Agents.IdentifyHeader,
	}
	for _, p := range cfg.Agents.Profiles {
		r.profiles[p.Name] = p
	}
	return r
}

// Get 返回指定 Profile。
func (r *Registry) Get(name string) (config.AgentProfile, bool) {
	p, ok := r.profiles[name]
	return p, ok
}

// List 返回全部 Profile，用于 /admin/agents。
func (r *Registry) List() []config.AgentProfile {
	out := make([]config.AgentProfile, 0, len(r.profiles))
	for _, p := range r.profiles {
		out = append(out, p)
	}
	return out
}

// IdentifyHeader 返回显式识别头名称（默认 X-GW-Agent）。
func (r *Registry) IdentifyHeader() string { return r.identifyHeader }

// Identify 按显式头、路径与 User-Agent / anthropic-beta 组合识别 Agent。
func (r *Registry) Identify(path, explicit, userAgent, anthropicBeta string) string {
	if explicit != "" {
		if _, ok := r.profiles[explicit]; ok {
			return explicit
		}
	}

	ua := strings.ToLower(userAgent)
	beta := strings.ToLower(anthropicBeta)

	switch {
	case strings.Contains(path, "/v1/messages"):
		switch {
		case strings.Contains(ua, "claude") || strings.Contains(beta, "claude-code"):
			return "claude-code"
		case strings.Contains(ua, "minimax"):
			return "minimax-code"
		}
		return ""
	case strings.Contains(path, "/v1/responses"):
		return "codex"
	case strings.Contains(path, "/chat/completions"):
		if strings.Contains(ua, "workbuddy") {
			return "workbuddy"
		}
		if _, ok := r.profiles["openai-generic"]; ok {
			return "openai-generic"
		}
	}
	return ""
}
