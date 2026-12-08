package metrics

import (
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/myhfw003/large-model-routing-gateway/internal/protocol/ir"
)

func TestMetricsExposition(t *testing.T) {
	m := New()
	m.ObserveRequest("chat", "claude-code", "codex", "model-a", "strong", "ok", 150*time.Millisecond, 80*time.Millisecond)
	m.ObserveUsage("claude-code", "model-a", ir.Usage{InputTokens: 10, OutputTokens: 5, CacheReadTokens: 3})
	m.ObserveCost("claude-code", "model-a", "deepseek", 0.0012)
	m.CacheHit("claude-code", "messages")
	m.SetQuota("plan", 42)
	m.SetBreaker("model-a", true, false)
	m.ObserveShadow("claude-code", "ok", "model-a", "model-b", 0.002, "deepseek")
	m.DeferredTask("queued")

	rec := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/metrics", nil)
	m.Handler().ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("状态码 = %d", rec.Code)
	}
	body := rec.Body.String()
	for _, want := range []string{
		"llmgw_requests_total",
		`protocol="chat"`,
		`client="claude-code"`,
		"llmgw_request_duration_seconds",
		"llmgw_ttft_seconds",
		"llmgw_tokens_total",
		`type="cache_read"`,
		"llmgw_cost_yuan_total",
		"llmgw_cache_hits_total",
		"llmgw_quota_remaining_percent",
		"llmgw_circuit_open",
		"llmgw_circuit_half_open",
		"llmgw_shadow_cost_yuan_total",
		`client="claude-code"`,
		"llmgw_deferred_tasks_total",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("指标输出缺少 %q", want)
		}
	}
}

func TestNilMetricsSafe(t *testing.T) {
	var m *Metrics
	m.ObserveRequest("chat", "c", "a", "m", "strong", "ok", time.Second, 0)
	m.ObserveUsage("c", "m", ir.Usage{})
	m.ObserveCost("c", "m", "p", 1)
	m.CacheHit("c", "chat")
	m.SetQuota("p", 1)
	m.SetBreaker("m", true, false)
}
