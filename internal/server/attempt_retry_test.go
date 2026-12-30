package server

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/myhfw003/large-model-routing-gateway/internal/config"
	"github.com/myhfw003/large-model-routing-gateway/internal/provider"
)

// 请求类 4xx 不是渠道故障：不熔断、不重试。
func TestClientErrorDoesNotTripHealth(t *testing.T) {
	var calls int
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.WriteHeader(http.StatusBadRequest)
		io.WriteString(w, `{"error":{"message":"invalid tool schema"}}`)
	}))
	defer up.Close()
	cfg := testConfig(up.URL)
	srv, _, _ := newServer(t, cfg)
	rec := postChat(t, srv.Handler(), basicBody, "sk-test", nil)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("状态码 = %d，期望 400；body=%s", rec.Code, rec.Body.String())
	}
	if calls != 1 {
		t.Errorf("请求类 400 不应换候选重试，上游调用数 = %d", calls)
	}
	for _, st := range srv.health.Snapshot() {
		if st.ConsecutiveFailures != 0 || !st.Healthy {
			t.Errorf("请求类错误不应计入熔断: %+v", st)
		}
	}
}

// 上下文超长：不熔断，换窗口更大的候选；全都不行才回 400 超长错误。
func TestContextOverflowFallsBackToLargerWindow(t *testing.T) {
	var models []string
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		m, _ := body["model"].(string)
		models = append(models, m)
		if m == "model-a" {
			w.WriteHeader(http.StatusBadRequest)
			io.WriteString(w, `{"error":{"code":"context_length_exceeded","message":"maximum context length is 100000 tokens"}}`)
			return
		}
		io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"OK"},"finish_reason":"stop"}],
		  "usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`)
	}))
	defer up.Close()
	cfg := testConfig(up.URL)
	cfg.Models[0].ContextLimit = 100_000
	cfg.Models[1].ContextLimit = 200_000
	srv, _, _ := newServer(t, cfg)

	rec := postChat(t, srv.Handler(), basicBody, "sk-test", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("应回退到窗口更大的 model-b，实际 %d；body=%s", rec.Code, rec.Body.String())
	}
	if len(models) != 2 || models[0] != "model-a" || models[1] != "model-b" {
		t.Fatalf("候选尝试顺序不对: %v", models)
	}
	for _, st := range srv.health.Snapshot() {
		if st.ConsecutiveFailures != 0 {
			t.Errorf("上下文超长不应计入熔断: %+v", st)
		}
	}
}

// 所有候选都装不下：返回 400 invalid_request_error，而不是 502。
func TestContextOverflowAllCandidatesReturnsBadRequest(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		io.WriteString(w, `{"error":{"message":"prompt is too long"}}`)
	}))
	defer up.Close()
	cfg := testConfig(up.URL)
	cfg.Routing.MaxAttempts = 1
	cfg.Models = cfg.Models[:1]
	srv, _, _ := newServer(t, cfg)

	rec := postChat(t, srv.Handler(), basicBody, "sk-test", nil)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "输入过长") {
		t.Fatalf("应回 400 输入过长，实际 %d；body=%s", rec.Code, rec.Body.String())
	}
}

// 最后候选 429 限流：短暂等待后对同一模型重试一次。
func TestRateLimitRetriesSameModelOnce(t *testing.T) {
	var calls int
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if calls == 1 {
			w.WriteHeader(http.StatusTooManyRequests)
			io.WriteString(w, `{"error":{"message":"rate limit exceeded, please retry"}}`)
			return
		}
		io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"OK"},"finish_reason":"stop"}],
		  "usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`)
	}))
	defer up.Close()
	cfg := testConfig(up.URL)
	cfg.Routing.MaxAttempts = 1
	cfg.Models = cfg.Models[:1]
	cfg.Routing.Fallback = nil
	srv, _, _ := newServer(t, cfg)

	rec := postChat(t, srv.Handler(), basicBody, "sk-test", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("限流后短暂重试应成功，实际 %d；body=%s", rec.Code, rec.Body.String())
	}
	if calls != 2 {
		t.Fatalf("上游调用数 = %d，期望 2（一次限流 + 一次重试）", calls)
	}
	if rec.Header().Get("X-GW-Attempt") != "2" {
		t.Errorf("X-GW-Attempt = %q，期望 2", rec.Header().Get("X-GW-Attempt"))
	}
}

// 额度耗尽类 429 不重试（交给额度冷却）。
func TestQuotaExhaustedNotRetriedSameModel(t *testing.T) {
	var calls int
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.WriteHeader(http.StatusTooManyRequests)
		io.WriteString(w, `{"error":{"message":"已达到 Token Plan 用量上限（2056）"}}`)
	}))
	defer up.Close()
	cfg := testConfig(up.URL)
	cfg.Routing.MaxAttempts = 1
	cfg.Models = cfg.Models[:1]
	cfg.Routing.Fallback = nil
	srv, _, _ := newServer(t, cfg)

	rec := postChat(t, srv.Handler(), basicBody, "sk-test", nil)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("状态码 = %d；body=%s", rec.Code, rec.Body.String())
	}
	if calls != 1 {
		t.Errorf("额度耗尽不应同模型重试，上游调用数 = %d", calls)
	}
}

// routing.retry 配置生效：可重试多次、指数退避（jitter=0 便于断言），
// 且请求 ID 透传到上游。
func TestSameModelRetryConfigurableAndRequestIDPropagated(t *testing.T) {
	var calls int
	var gotReqID string
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		gotReqID = r.Header.Get("X-Request-Id")
		if calls < 3 {
			w.WriteHeader(http.StatusTooManyRequests)
			io.WriteString(w, `{"error":{"message":"rate limit exceeded, please retry"}}`)
			return
		}
		io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"OK"},"finish_reason":"stop"}],
		  "usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`)
	}))
	defer up.Close()
	cfg := testConfig(up.URL)
	cfg.Routing.MaxAttempts = 1
	cfg.Models = cfg.Models[:1]
	cfg.Routing.Fallback = nil
	two := 2
	cfg.Routing.Retry = config.RetryConfig{
		SameModelRetries: &two,
		BaseBackoff:      config.Duration(time.Millisecond),
		MaxWait:          config.Duration(100 * time.Millisecond),
		Jitter:           0,
	}
	srv, _, _ := newServer(t, cfg)

	rec := postChat(t, srv.Handler(), basicBody, "sk-test", map[string]string{"X-Request-Id": "req-trace-1"})
	if rec.Code != http.StatusOK {
		t.Fatalf("两次重试后应成功，实际 %d；body=%s", rec.Code, rec.Body.String())
	}
	if calls != 3 {
		t.Fatalf("上游调用数 = %d，期望 3", calls)
	}
	if gotReqID != "req-trace-1" {
		t.Errorf("上游 X-Request-Id = %q，期望透传 req-trace-1", gotReqID)
	}
	if rec.Header().Get("X-GW-Attempt") != "3" {
		t.Errorf("X-GW-Attempt = %q，期望 3", rec.Header().Get("X-GW-Attempt"))
	}
}

func TestSameModelRetryDelay(t *testing.T) {
	rc := config.RetryConfig{
		BaseBackoff: config.Duration(100 * time.Millisecond),
		MaxWait:     config.Duration(1000 * time.Millisecond),
		Jitter:      0,
	}
	err := &provider.UpstreamError{Status: 503, Body: []byte(`{"error":{"message":"overloaded"}}`)}
	for attempt, want := range []time.Duration{100 * time.Millisecond, 200 * time.Millisecond, 400 * time.Millisecond, 800 * time.Millisecond, 1000 * time.Millisecond} {
		got, ok := sameModelRetryDelay(err, rc, attempt)
		if !ok || got != want {
			t.Errorf("attempt %d: got %v ok=%v，期望 %v", attempt, got, ok, want)
		}
	}
	// Retry-After 超过 max_wait 时不重试。
	ra := &provider.UpstreamError{Status: 429, Body: []byte(`{"error":{"message":"rate limit"}}`), RetryAfter: 5 * time.Second}
	if _, ok := sameModelRetryDelay(ra, rc, 0); ok {
		t.Error("Retry-After 超过 max_wait 应放弃重试")
	}
	// 额度耗尽不重试。
	quotaErr := &provider.UpstreamError{Status: 429, Body: []byte(`{"error":{"message":"已达到 Token Plan 用量上限（2056）"}}`)}
	if _, ok := sameModelRetryDelay(quotaErr, rc, 0); ok {
		t.Error("额度耗尽不应重试")
	}
}
