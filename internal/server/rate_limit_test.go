package server

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/myhfw003/large-model-routing-gateway/internal/config"
)

func TestRateLimitRPM(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"OK"},"finish_reason":"stop"}],
		  "usage":{"prompt_tokens":2,"completion_tokens":1,"total_tokens":3}}`)
	}))
	defer up.Close()

	cfg := testConfig(up.URL)
	cfg.Isolation.Limits.PerAgent.RPM = 1
	srv, _, _ := newServer(t, cfg)

	first := postChat(t, srv.Handler(), basicBody, "sk-test", nil)
	if first.Code != http.StatusOK {
		t.Fatalf("首个请求状态码 = %d", first.Code)
	}
	second := postChat(t, srv.Handler(), basicBody, "sk-test", nil)
	if second.Code != http.StatusTooManyRequests {
		t.Fatalf("第二个请求状态码 = %d，期望 429；body=%s", second.Code, second.Body.String())
	}
	var out map[string]any
	_ = json.Unmarshal(second.Body.Bytes(), &out)
	errObj := out["error"].(map[string]any)
	if errObj["code"] != "rate_limit_exceeded" {
		t.Errorf("错误码 = %v", errObj["code"])
	}
	if second.Header().Get("Retry-After") == "" {
		t.Error("429 应带 Retry-After")
	}
}

func TestRateLimitTPM(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("TPM 超限时不应调用上游")
	}))
	defer up.Close()

	cfg := testConfig(up.URL)
	cfg.Isolation.Limits.PerAgent.TPM = 1
	srv, _, _ := newServer(t, cfg)

	rec := postChat(t, srv.Handler(), basicBody, "sk-test", nil)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("状态码 = %d，期望 429；body=%s", rec.Code, rec.Body.String())
	}
}

func TestRateLimitConcurrency(t *testing.T) {
	started := make(chan struct{}, 1)
	unblock := make(chan struct{})
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case started <- struct{}{}:
		default:
		}
		<-unblock
		io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"OK"},"finish_reason":"stop"}],
		  "usage":{"prompt_tokens":2,"completion_tokens":1,"total_tokens":3}}`)
	}))
	defer up.Close()

	cfg := testConfig(up.URL)
	cfg.Isolation.Limits.PerAgent.Concurrent = 1
	srv, _, _ := newServer(t, cfg)

	done := make(chan *httptest.ResponseRecorder, 1)
	go func() { done <- postChat(t, srv.Handler(), basicBody, "sk-test", nil) }()
	<-started

	second := postChat(t, srv.Handler(), basicBody, "sk-test", nil)
	if second.Code != http.StatusTooManyRequests {
		t.Errorf("并发超限状态码 = %d，期望 429；body=%s", second.Code, second.Body.String())
	}

	close(unblock)
	first := <-done
	if first.Code != http.StatusOK {
		t.Errorf("首个请求状态码 = %d", first.Code)
	}
}

func TestRateLimitPerAgentIsolation(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"OK"},"finish_reason":"stop"}],
		  "usage":{"prompt_tokens":2,"completion_tokens":1,"total_tokens":3}}`)
	}))
	defer up.Close()

	cfg := testConfig(up.URL)
	cfg.Isolation.Limits.PerAgent.RPM = 1
	cfg.Agents.Profiles = append(cfg.Agents.Profiles, config.AgentProfile{Name: "workbuddy", Protocol: "chat"})
	srv, _, _ := newServer(t, cfg)

	first := postChat(t, srv.Handler(), basicBody, "sk-test", map[string]string{"X-GW-Agent": "openai-generic"})
	if first.Code != http.StatusOK {
		t.Fatalf("首个请求状态码 = %d", first.Code)
	}
	second := postChat(t, srv.Handler(), basicBody, "sk-test", map[string]string{"X-GW-Agent": "workbuddy"})
	if second.Code != http.StatusOK {
		t.Errorf("不同 Agent 应各自计限流，状态码 = %d；body=%s", second.Code, second.Body.String())
	}
}
