package agent

import (
	"testing"

	"github.com/myhfw003/large-model-routing-gateway/internal/config"
)

// testConfig 构造一份与 configs/config.example.yaml 同构的配置。
func testConfig() *config.Config {
	return &config.Config{
		Agents: config.AgentsConfig{
			IdentifyHeader: "X-GW-Agent",
			Profiles: []config.AgentProfile{
				{Name: "claude-code", Protocol: "messages", BaseURLHint: "origin"},
				{Name: "codex", Protocol: "responses", BaseURLHint: "v1"},
				{Name: "minimax-code", Protocol: "messages", BaseURLHint: "origin"},
				{Name: "workbuddy", Protocol: "chat", BaseURLHint: "v1"},
				{Name: "openai-generic", Protocol: "chat", BaseURLHint: "v1"},
			},
		},
	}
}

func TestNewRegistryIndexesProfiles(t *testing.T) {
	r := New(testConfig())

	if got := r.IdentifyHeader(); got != "X-GW-Agent" {
		t.Errorf("IdentifyHeader = %q，期望 X-GW-Agent", got)
	}
	if len(r.List()) != 5 {
		t.Errorf("Profile 数量 = %d，期望 5", len(r.List()))
	}
	p, ok := r.Get("claude-code")
	if !ok {
		t.Fatal("应能取到 claude-code")
	}
	if p.Protocol != "messages" {
		t.Errorf("claude-code 协议 = %q，期望 messages", p.Protocol)
	}
	if _, ok := r.Get("不存在"); ok {
		t.Error("不存在的 Profile 不应被取到")
	}
}

func TestListCoversAllProfiles(t *testing.T) {
	r := New(testConfig())
	names := map[string]bool{}
	for _, p := range r.List() {
		names[p.Name] = true
	}
	for _, want := range []string{"claude-code", "codex", "minimax-code", "workbuddy", "openai-generic"} {
		if !names[want] {
			t.Errorf("List 缺少 %q", want)
		}
	}
}

func TestIdentifyExplicitHeaderWins(t *testing.T) {
	r := New(testConfig())

	// 显式头优先于路径与 User-Agent 的推断。
	if got := r.Identify("/v1/messages", "workbuddy", "claude-cli/1.0", ""); got != "workbuddy" {
		t.Errorf("显式头优先 = %q，期望 workbuddy", got)
	}
	// 显式头指向未配置的 Profile 时忽略，继续推断。
	if got := r.Identify("/v1/messages", "不存在", "claude-cli/1.0", ""); got != "claude-code" {
		t.Errorf("无效显式头应回落推断 = %q，期望 claude-code", got)
	}
}

func TestIdentifyByPathAndUserAgent(t *testing.T) {
	cases := []struct {
		name      string
		path      string
		userAgent string
		beta      string
		want      string
	}{
		{"messages + claude UA", "/v1/messages", "claude-cli/1.0", "", "claude-code"},
		{"messages + claude UA 大写", "/v1/messages", "CLAUDE-CLI/1.0", "", "claude-code"},
		{"messages + beta 头", "/v1/messages", "", "claude-code", "claude-code"},
		{"messages + minimax UA", "/v1/messages", "minimax-code/1.0", "", "minimax-code"},
		{"messages 无特征", "/v1/messages", "curl/8.0", "", ""},
		{"responses 即 codex", "/v1/responses", "codex-cli/1.0", "", "codex"},
		{"responses 无 UA 也算 codex", "/v1/responses", "", "", "codex"},
		{"chat + workbuddy UA", "/v1/chat/completions", "WorkBuddy/2.0", "", "workbuddy"},
		{"chat 无特征回落 generic", "/v1/chat/completions", "curl/8.0", "", "openai-generic"},
		{"裸路径 chat 也能识别", "/chat/completions", "curl/8.0", "", "openai-generic"},
	}
	r := New(testConfig())
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := r.Identify(c.path, "", c.userAgent, c.beta); got != c.want {
				t.Errorf("Identify(%q, %q, %q) = %q，期望 %q",
					c.path, c.userAgent, c.beta, got, c.want)
			}
		})
	}
}

func TestIdentifyClaudeTakesPrecedenceOverMiniMax(t *testing.T) {
	// 同一个 UA 同时含 claude 与 minimax 时，claude-code 优先。
	r := New(testConfig())
	got := r.Identify("/v1/messages", "", "claude-code-minimax", "")
	if got != "claude-code" {
		t.Errorf("识别 = %q，期望 claude-code", got)
	}
}

func TestIdentifyWithoutOpenAIGenericProfile(t *testing.T) {
	// 没有 openai-generic Profile 时，chat 请求识别为空而不是报错。
	cfg := testConfig()
	cfg.Agents.Profiles = cfg.Agents.Profiles[:4]
	r := New(cfg)

	if got := r.Identify("/v1/chat/completions", "", "curl/8.0", ""); got != "" {
		t.Errorf("缺少 generic Profile 时识别 = %q，期望空", got)
	}
}

func TestIdentifyUnknownPath(t *testing.T) {
	r := New(testConfig())
	if got := r.Identify("/v1/unknown", "", "claude-cli/1.0", ""); got != "" {
		t.Errorf("未知路径识别 = %q，期望空", got)
	}
}

func TestEmptyRegistryIsUsable(t *testing.T) {
	r := New(&config.Config{})
	if len(r.List()) != 0 {
		t.Errorf("空配置 Profile 数量 = %d，期望 0", len(r.List()))
	}
	if got := r.Identify("/v1/messages", "", "claude-cli/1.0", ""); got != "" {
		t.Errorf("空配置识别 = %q，期望空", got)
	}
	if r.IdentifyHeader() != "" {
		t.Errorf("空配置 IdentifyHeader = %q，期望空", r.IdentifyHeader())
	}
}
