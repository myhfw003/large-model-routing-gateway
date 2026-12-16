package server

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/myhfw003/large-model-routing-gateway/internal/config"
	"github.com/myhfw003/large-model-routing-gateway/internal/health"
	"github.com/myhfw003/large-model-routing-gateway/internal/identity"
	"github.com/myhfw003/large-model-routing-gateway/internal/provider"
	"github.com/myhfw003/large-model-routing-gateway/internal/telemetry"
)

// countingUpstream 记录每个模型被调用了几次。
type countingUpstream struct {
	mu     sync.Mutex
	calls  map[string]int
	server *httptest.Server
}

func newCountingUpstream(t *testing.T, handler func(model string, w http.ResponseWriter)) *countingUpstream {
	t.Helper()
	u := &countingUpstream{calls: map[string]int{}}
	u.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Model string `json:"model"`
		}
		_ = json.NewDecoder(r.Body).Decode(&in)
		u.mu.Lock()
		u.calls[in.Model]++
		u.mu.Unlock()
		handler(in.Model, w)
	}))
	t.Cleanup(u.server.Close)
	return u
}

func (u *countingUpstream) count(model string) int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.calls[model]
}

// minimaxQuotaBody 是 MiniMax 订阅额度耗尽时的真实响应体。
//
// 注意 error.type 也是 rate_limit_error：判定额度耗尽只能看文案，
// 按类型判会把普通限流也当成额度耗尽。
const minimaxQuotaBody = `{"type":"error","error":{"type":"rate_limit_error",` +
	`"message":"已达到 Token Plan 用量上限：请升级 Token Plan 套餐或购买积分补充用量。 (2056)","http_code":"429"}}`

// quotaFailoverConfig 构造「两个厂商、三个模型」的配置：
// plan-a 与 plan-b 共用同一个订阅套餐，model-c 属于另一个厂商。
func quotaFailoverConfig(mmURL, dsURL string) *config.Config {
	return &config.Config{
		Server: config.ServerConfig{
			Addr:             "127.0.0.1:0",
			FirstByteTimeout: config.Duration(2 * 1000000000),
			MaxBodyBytes:     1 << 20,
			APIKeys:          []config.APIKey{{Name: "test", Env: "GW_KEY"}},
		},
		Protocols: config.ProtocolsConfig{
			ChatCompletions: config.ProtocolSwitch{Enabled: true},
		},
		Providers: map[string]config.ProviderConfig{
			"minimax":  {BaseURL: mmURL, SubscriptionKeyEnv: "MM_SUB_KEY"},
			"deepseek": {BaseURL: dsURL, APIKeyEnv: "DS_KEY"},
		},
		Pricing: config.PricingConfig{
			Models: map[string]config.ModelPricing{
				"model-c": {Peak: config.Price{In: 2, Out: 8, CacheHit: 0.04}, Off: config.Price{In: 1, Out: 4, CacheHit: 0.02}},
			},
		},
		Models: []config.ModelConfig{
			{ID: "plan-a", Provider: "minimax", Tier: config.TierStrong, Quality: 0.9, Plan: "p1",
				Capabilities: []string{"tools", "json"}, ContextLimit: 100_000, MaxOutput: 8_000},
			{ID: "plan-b", Provider: "minimax", Tier: config.TierStrong, Quality: 0.9, Plan: "p1",
				Capabilities: []string{"tools", "json"}, ContextLimit: 100_000, MaxOutput: 8_000},
			{ID: "model-c", Provider: "deepseek", Tier: config.TierStrong, Quality: 0.9,
				Capabilities: []string{"tools", "json"}, ContextLimit: 100_000, MaxOutput: 8_000},
		},
		Plans: map[string]config.PlanConfig{
			"p1": {Sync: config.SyncConfig{Enabled: true, KeyEnv: "MM_SUB_KEY"}},
		},
		Agents: config.AgentsConfig{
			IdentifyHeader: "X-GW-Agent",
			UnknownModel:   config.UnknownRoute,
			AuthHeaders:    []string{"x-api-key", "authorization"},
			Profiles: []config.AgentProfile{{
				Name: "openai-generic", Protocol: "chat",
				DefaultHints: config.Hints{Quality: "balanced"},
			}},
		},
		Routing: config.RoutingConfig{
			Mode:        config.ModeStrongOnly,
			Complexity:  config.ComplexityConfig{Thresholds: config.Thresholds{C0: 0.35, C1: 0.70}},
			MinQuality:  config.MinQualityConfig{C0: 0, C1: 0.75, C2: 0.90},
			Weights:     config.ScoreWeights{Quality: 0.45, Cost: 0.25, Subscription: 0.20, Latency: 0.07, Risk: 0.03},
			Fallback:    []string{"plan-b", "model-c"},
			MaxAttempts: 2,
		},
	}
}

func newServerWithEnv(t *testing.T, cfg *config.Config, env map[string]string) (*Server, string) {
	t.Helper()
	kr, _, err := identity.NewKeyRing(cfg, envFor(env))
	if err != nil {
		t.Fatalf("NewKeyRing: %v", err)
	}
	reg, _ := provider.NewRegistry(cfg, envFor(env))
	dir := t.TempDir()
	logPath := filepath.Join(dir, "decision.jsonl")
	logger, err := telemetry.NewDecisionLogger(logPath)
	if err != nil {
		t.Fatalf("NewDecisionLogger: %v", err)
	}
	t.Cleanup(func() { _ = logger.Close() })
	srv, err := New(Deps{
		Config:    config.NewStore(cfg),
		Keys:      kr,
		Providers: reg,
		Health:    health.New(),
		Decisions: logger,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return srv, logPath
}

// TestQuotaExhaustedSkipsSamePlanFallback 验证额度耗尽后的兜底行为：
//
// 首选模型返回额度耗尽类 429 时，兜底链要跳过同套餐的另一个模型
// （额度是套餐级的，它必然同样被拒），直接换到另一个厂商。
//
// 修复前：首选失败 → 重试同套餐的 plan-b → 同样 429 → max_attempts 用完 →
// 客户端收到 429；链上的 model-c 根本没被试到。
func TestQuotaExhaustedSkipsSamePlanFallback(t *testing.T) {
	mm := newCountingUpstream(t, func(model string, w http.ResponseWriter) {
		w.WriteHeader(http.StatusTooManyRequests)
		io.WriteString(w, minimaxQuotaBody)
	})
	ds := newCountingUpstream(t, func(model string, w http.ResponseWriter) {
		io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"OK"},"finish_reason":"stop"}],
		  "usage":{"prompt_tokens":8,"completion_tokens":2,"total_tokens":10}}`)
	})

	cfg := quotaFailoverConfig(mm.server.URL, ds.server.URL)
	// 这条用例要验证「跨厂商兜底到按量模型」，所以显式打开按量兜底开关；
	// 默认关闭时的行为见 TestQuotaExhaustedNoPaygFallback。
	cfg.Routing.AllowPaygFallback = true
	srv, logPath := newServerWithEnv(t, cfg, map[string]string{
		"GW_KEY": "sk-test", "DS_KEY": "ds-key", "MM_SUB_KEY": "mm-key",
	})

	rec := postChat(t, srv.Handler(), basicBody, "sk-test", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d，期望 200；body=%s", rec.Code, rec.Body.String())
	}
	if got := mm.count("plan-a"); got != 1 {
		t.Errorf("plan-a 调用数 = %d，期望 1", got)
	}
	if got := mm.count("plan-b"); got != 0 {
		t.Errorf("plan-b 调用数 = %d，期望 0（同套餐额度耗尽，应直接跳过）", got)
	}
	if got := ds.count("model-c"); got != 1 {
		t.Errorf("model-c 调用数 = %d，期望 1（应换到另一个厂商）", got)
	}
	if got := rec.Header().Get("X-GW-Attempt"); got != "2" {
		t.Errorf("X-GW-Attempt = %q，期望 2（跳过不计入尝试次数）", got)
	}

	// 决策日志要能看出第一跳错在哪：兜底成功时最终错误为空。
	data, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("读取决策日志: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	var rec0 map[string]any
	if err := json.Unmarshal([]byte(lines[len(lines)-1]), &rec0); err != nil {
		t.Fatalf("解析决策日志: %v", err)
	}
	attemptErrs, _ := rec0["attempt_errors"].([]any)
	if len(attemptErrs) != 1 {
		t.Fatalf("attempt_errors = %v，期望 1 条", rec0["attempt_errors"])
	}
	line, _ := attemptErrs[0].(string)
	if !strings.Contains(line, "plan-a") || !strings.Contains(line, "429") {
		t.Errorf("attempt_errors[0] = %q，期望含模型名与 429", line)
	}
}

// TestQuotaExhaustedNoPaygFallback 验证默认不自动用按量模型。
//
// 2026-12-15 实测：MiniMax 的 5 小时窗口一用完，网关就把流量自动切到
// DeepSeek 的按量端点，十来天花掉七十多元，用户完全不知情。
// 默认行为应是：额度用尽就把「额度不足」返回给客户端，按量端点一次都不碰。
func TestQuotaExhaustedNoPaygFallback(t *testing.T) {
	mm := newCountingUpstream(t, func(model string, w http.ResponseWriter) {
		w.WriteHeader(http.StatusTooManyRequests)
		io.WriteString(w, minimaxQuotaBody)
	})
	ds := newCountingUpstream(t, func(model string, w http.ResponseWriter) {
		io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"OK"},"finish_reason":"stop"}],
		  "usage":{"prompt_tokens":8,"completion_tokens":2,"total_tokens":10}}`)
	})

	cfg := quotaFailoverConfig(mm.server.URL, ds.server.URL)
	cfg.Routing.AllowPaygFallback = false
	srv, _ := newServerWithEnv(t, cfg, map[string]string{
		"GW_KEY": "sk-test", "DS_KEY": "ds-key", "MM_SUB_KEY": "mm-key",
	})

	rec := postChat(t, srv.Handler(), basicBody, "sk-test", nil)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("状态码 = %d，期望 429；body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "quota_exhausted") {
		t.Errorf("错误码 = %s", rec.Body.String())
	}
	if got := ds.count("model-c"); got != 0 {
		t.Errorf("按量模型调用数 = %d，期望 0（默认不自动改用按量模型）", got)
	}
}

// TestQuotaExhaustedFailsWhenNoOtherProvider 验证没有其他厂商可切时，
// 客户端拿到的是额度不足而不是别的错误。
func TestQuotaExhaustedFailsWhenNoOtherProvider(t *testing.T) {
	mm := newCountingUpstream(t, func(model string, w http.ResponseWriter) {
		w.WriteHeader(http.StatusTooManyRequests)
		io.WriteString(w, minimaxQuotaBody)
	})
	cfg := quotaFailoverConfig(mm.server.URL, mm.server.URL)
	// 只留同套餐的两个模型，没有别的厂商。
	cfg.Models = cfg.Models[:2]
	cfg.Providers["deepseek"] = config.ProviderConfig{BaseURL: mm.server.URL, APIKeyEnv: "DS_KEY"}
	cfg.Routing.Fallback = []string{"plan-b"}

	srv, _ := newServerWithEnv(t, cfg, map[string]string{
		"GW_KEY": "sk-test", "DS_KEY": "ds-key", "MM_SUB_KEY": "mm-key",
	})
	rec := postChat(t, srv.Handler(), basicBody, "sk-test", nil)
	if rec.Code == http.StatusOK {
		t.Fatalf("全部候选耗尽时不应成功")
	}
	if got := mm.count("plan-b"); got != 0 {
		t.Errorf("plan-b 调用数 = %d，期望 0（同套餐应被跳过）", got)
	}
}
