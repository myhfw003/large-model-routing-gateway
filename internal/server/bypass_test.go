package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/myhfw003/large-model-routing-gateway/internal/config"
	"github.com/myhfw003/large-model-routing-gateway/internal/health"
	"github.com/myhfw003/large-model-routing-gateway/internal/identity"
	"github.com/myhfw003/large-model-routing-gateway/internal/metrics"
	"github.com/myhfw003/large-model-routing-gateway/internal/protocol/responses"
	"github.com/myhfw003/large-model-routing-gateway/internal/provider"
	"github.com/myhfw003/large-model-routing-gateway/internal/telemetry"
)

// okUpstream 起一个返回正常结果的假上游。
func okUpstream(t *testing.T) *httptest.Server {
	t.Helper()
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": "chatcmpl-1", "object": "chat.completion", "model": "model-a",
			"choices": []map[string]any{{
				"index": 0, "message": map[string]any{"role": "assistant", "content": "OK"},
				"finish_reason": "stop",
			}},
			"usage": map[string]any{"prompt_tokens": 10, "completion_tokens": 2, "total_tokens": 12},
		})
	}))
	t.Cleanup(up.Close)
	return up
}

// newServerWithMetrics 起一个带指标的服务器，返回服务器与指标。
func newServerWithMetrics(t *testing.T, cfg *config.Config) (*Server, *metrics.Metrics) {
	t.Helper()
	env := envFor(map[string]string{"GW_KEY": "sk-test", "DS_KEY": "upstream-key"})
	kr, _, err := identity.NewKeyRing(cfg, env)
	if err != nil {
		t.Fatalf("NewKeyRing: %v", err)
	}
	reg, _ := provider.NewRegistry(cfg, env)

	logger, err := telemetry.NewDecisionLogger(filepath.Join(t.TempDir(), "decision.jsonl"))
	if err != nil {
		t.Fatalf("NewDecisionLogger: %v", err)
	}
	t.Cleanup(func() { _ = logger.Close() })

	prom := metrics.New()
	srv, err := New(Deps{
		Config:    config.NewStore(cfg),
		Keys:      kr,
		Providers: reg,
		Health:    health.New(),
		Decisions: logger,
		Responses: responses.NewMemoryStore(),
		Metrics:   prom,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return srv, prom
}

// 客户端点名具体模型时应被计为「绕过自动路由」（§17.4）。
//
// 这是订阅额度闲置的根因：客户端发的是模型名而不是 auto，
// 网关按固定模型处理，不会考虑额度更充足的订阅模型。
func TestNamedModelCountsAsBypass(t *testing.T) {
	up := okUpstream(t)
	cfg := testConfig(up.URL)
	srv, prom := newServerWithMetrics(t, cfg)

	body := `{"model":"model-a","messages":[{"role":"user","content":"只回复 OK"}]}`
	rec := postChat(t, srv.Handler(), body, "sk-test", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d，期望 200；body=%s", rec.Code, rec.Body.String())
	}

	total, byModel := prom.AutoRouteBypassedTotal()
	if total != 1 {
		t.Errorf("绕过计数 = %v，期望 1", total)
	}
	if byModel["model-a"] != 1 {
		t.Errorf("按模型统计 = %v，期望 model-a 为 1", byModel)
	}
}

// auto 请求不应被计为绕过。
func TestAutoRequestIsNotBypass(t *testing.T) {
	up := okUpstream(t)
	cfg := testConfig(up.URL)
	srv, prom := newServerWithMetrics(t, cfg)

	rec := postChat(t, srv.Handler(), basicBody, "sk-test", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d，期望 200；body=%s", rec.Code, rec.Body.String())
	}

	total, _ := prom.AutoRouteBypassedTotal()
	if total != 0 {
		t.Errorf("auto 请求不应计入绕过，实际 = %v", total)
	}
}

// 别名指向 auto 的模型名同样不算绕过：最终走的是自动路由。
func TestAliasToAutoIsNotBypass(t *testing.T) {
	up := okUpstream(t)
	cfg := testConfig(up.URL)
	srv, prom := newServerWithMetrics(t, cfg)

	body := `{"model":"claude-sonnet-4-6","messages":[{"role":"user","content":"只回复 OK"}]}`
	rec := postChat(t, srv.Handler(), body, "sk-test", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d，期望 200；body=%s", rec.Code, rec.Body.String())
	}

	total, _ := prom.AutoRouteBypassedTotal()
	if total != 0 {
		t.Errorf("别名指向 auto 时不应计入绕过，实际 = %v", total)
	}
}

// 用 X-GW-Model 头固定的请求不算「客户端在请求体里点名」，
// 那是另一种固定方式（§5.7），不属于本项要暴露的现象。
func TestHeaderPinIsNotRequestBypass(t *testing.T) {
	up := okUpstream(t)
	cfg := testConfig(up.URL)
	srv, prom := newServerWithMetrics(t, cfg)

	rec := postChat(t, srv.Handler(), basicBody, "sk-test",
		map[string]string{"X-GW-Model": "deepseek/model-a"})
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d，期望 200；body=%s", rec.Code, rec.Body.String())
	}

	total, _ := prom.AutoRouteBypassedTotal()
	if total != 0 {
		t.Errorf("头固定不属于请求体点名，不应计入绕过，实际 = %v", total)
	}
}
