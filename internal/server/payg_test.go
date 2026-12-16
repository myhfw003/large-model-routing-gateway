package server

import (
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/myhfw003/large-model-routing-gateway/internal/config"
	"github.com/myhfw003/large-model-routing-gateway/internal/health"
	"github.com/myhfw003/large-model-routing-gateway/internal/identity"
	"github.com/myhfw003/large-model-routing-gateway/internal/protocol/responses"
	"github.com/myhfw003/large-model-routing-gateway/internal/provider"
	"github.com/myhfw003/large-model-routing-gateway/internal/quota"
	"github.com/myhfw003/large-model-routing-gateway/internal/telemetry"
)

// paygConfig 只有 MiniMax 订阅模型；额度后端为空（闸门必然拒绝）。
func paygConfig(upstreamURL, mode string) *config.Config {
	cfg := testConfig(upstreamURL)
	cfg.Providers = map[string]config.ProviderConfig{
		"minimax": {
			BaseURL:            upstreamURL,
			SubscriptionKeyEnv: "MINIMAX_SUB_KEY",
			PaygKeyEnv:         "MINIMAX_PAYG_KEY",
		},
	}
	cfg.Models = []config.ModelConfig{{
		ID: "MiniMax-M4", Provider: "minimax", Tier: config.TierStrong,
		Plan: "minimax_tokenplan_max", Quality: 0.92,
		Capabilities: []string{"tools", "json"}, ContextLimit: 100_000, MaxOutput: 8_000,
	}}
	cfg.Pricing.Models = map[string]config.ModelPricing{
		"MiniMax-M4": {
			Peak: config.Price{In: 10, Out: 30, CacheHit: 0.5},
			Off:  config.Price{In: 5, Out: 15, CacheHit: 0.25},
		},
	}
	cfg.Plans = map[string]config.PlanConfig{
		"minimax_tokenplan_max": {
			Sync: config.SyncConfig{
				Enabled: true, URL: "http://127.0.0.1:1/remains", KeyEnv: "MINIMAX_SUB_KEY",
				Interval: config.Duration(time.Minute), StaleAfter: config.Duration(2 * time.Minute),
			},
			Window:      config.WindowConfig{SafetyPct: 3, StaleSafetyPct: 10, HardStopAfter: config.Duration(10 * time.Minute)},
			Consumption: map[string]float64{"MiniMax-M4": 15_000_000},
		},
	}
	cfg.Routing.Fallback = nil
	cfg.Routing.OnSubscriptionExhausted = mode
	return cfg
}

func newPaygServer(t *testing.T, cfg *config.Config) (*Server, string) {
	t.Helper()
	env := envFor(map[string]string{
		"GW_KEY": "sk-test", "MINIMAX_SUB_KEY": "sk-sub", "MINIMAX_PAYG_KEY": "sk-payg",
	})
	kr, _, err := identity.NewKeyRing(cfg, env)
	if err != nil {
		t.Fatalf("NewKeyRing: %v", err)
	}
	reg, _ := provider.NewRegistry(cfg, env)
	store := config.NewStore(cfg)

	dir := t.TempDir()
	logPath := dir + "/decision.jsonl"
	logger, err := telemetry.NewDecisionLogger(logPath)
	if err != nil {
		t.Fatalf("NewDecisionLogger: %v", err)
	}
	t.Cleanup(func() { _ = logger.Close() })

	// 内存额度后端没有快照：闸门对订阅模型一律拒绝。
	qm := quota.NewManager(store, quota.NewMemoryBackend(), "memory", env, nil)

	srv, err := New(Deps{
		Config:    store,
		Keys:      kr,
		Providers: reg,
		Health:    health.New(),
		Decisions: logger,
		Responses: responses.NewMemoryStore(),
		Quota:     qm,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return srv, logPath
}

type authCapture struct {
	mu    sync.Mutex
	auth  []string
	model []string
}

func (c *authCapture) record(r *http.Request, body []byte) {
	var in struct {
		Model string `json:"model"`
	}
	_ = json.Unmarshal(body, &in)
	c.mu.Lock()
	defer c.mu.Unlock()
	c.auth = append(c.auth, r.Header.Get("Authorization"))
	c.model = append(c.model, in.Model)
}

func TestSubscriptionExhaustedUsesPaygKey(t *testing.T) {
	cap := &authCapture{}
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		cap.record(r, body)
		io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"OK"},"finish_reason":"stop"}],
		  "usage":{"prompt_tokens":8,"completion_tokens":2,"total_tokens":10}}`)
	}))
	defer up.Close()

	srv, logPath := newPaygServer(t, paygConfig(up.URL, config.SubscriptionExhaustedPayg))
	// 完整决策（含成本）只在客户端显式要求 X-GW-Trace 时才出现在响应头里。
	rec := postChat(t, srv.Handler(), basicBody, "sk-test", map[string]string{"X-GW-Trace": "1"})
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d，body=%s", rec.Code, rec.Body.String())
	}

	cap.mu.Lock()
	auth, model := cap.auth, cap.model
	cap.mu.Unlock()
	if len(auth) != 1 || auth[0] != "Bearer sk-payg" {
		t.Errorf("上游认证头 = %v，期望按量 Key", auth)
	}
	if len(model) != 1 || model[0] != "MiniMax-M4" {
		t.Errorf("上游模型 = %v，期望保持 MiniMax-M4", model)
	}

	raw, err := base64.StdEncoding.DecodeString(rec.Header().Get("X-GW-Decision"))
	if err != nil {
		t.Fatalf("X-GW-Decision: %v", err)
	}
	var d struct {
		Payg  bool    `json:"payg"`
		Model string  `json:"model"`
		Cost  float64 `json:"estimated_cost"`
	}
	if err := json.Unmarshal(raw, &d); err != nil {
		t.Fatalf("决策不是 JSON: %v", err)
	}
	if !d.Payg || d.Model != "MiniMax-M4" || d.Cost <= 0 {
		t.Errorf("决策 = %+v，期望 payg 且成本大于 0", d)
	}

	// 决策日志按按量价格计费，而不是订阅模型的 0。
	data, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("读决策日志: %v", err)
	}
	var rec1 struct {
		Cost     float64 `json:"cost"`
		Decision struct {
			Payg bool `json:"payg"`
		} `json:"decision"`
	}
	if err := json.Unmarshal([]byte(strings.Split(strings.TrimSpace(string(data)), "\n")[0]), &rec1); err != nil {
		t.Fatalf("决策日志不是 JSON: %v", err)
	}
	if !rec1.Decision.Payg || rec1.Cost <= 0 {
		t.Errorf("决策日志 = %+v，期望 payg 且 cost > 0", rec1)
	}
}

func TestSubscriptionExhaustedRouteDoesNotUsePayg(t *testing.T) {
	cap := &authCapture{}
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		cap.record(r, body)
		io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"OK"},"finish_reason":"stop"}],
		  "usage":{"prompt_tokens":8,"completion_tokens":2,"total_tokens":10}}`)
	}))
	defer up.Close()

	srv, _ := newPaygServer(t, paygConfig(up.URL, config.SubscriptionExhaustedRoute))
	// 完整决策（含成本）只在客户端显式要求 X-GW-Trace 时才出现在响应头里。
	rec := postChat(t, srv.Handler(), basicBody, "sk-test", map[string]string{"X-GW-Trace": "1"})
	// 默认不开启按量兜底：额度用尽直接回「额度不足」，不自动改用按量模型。
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("状态码 = %d，期望 429；body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "quota_exhausted") {
		t.Errorf("错误码 = %s", rec.Body.String())
	}
	cap.mu.Lock()
	defer cap.mu.Unlock()
	if len(cap.auth) != 0 {
		t.Errorf("默认策略下不应调用上游: %v", cap.auth)
	}
}
