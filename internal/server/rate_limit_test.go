package server

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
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

// tpm_scope=session：每个会话（含 subagent）各自一个 TPM 桶，并发跑多个
// subagent 时不再互相挤占；默认的 agent 作用域下它们共用一个桶。
func TestTPMScopeSessionIsolatesConversations(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"OK"},"finish_reason":"stop"}],
		  "usage":{"prompt_tokens":2,"completion_tokens":1,"total_tokens":3}}`)
	}))
	defer up.Close()

	convA := chatBody(strings.Repeat("x", 2400))
	convB := chatBody(strings.Repeat("y", 2400))

	// 默认 agent 作用域：两个会话共用一个 1200 token 的桶，B 被拒。
	agentCfg := testConfig(up.URL)
	agentCfg.Isolation.Limits.PerAgent.TPM = 1200
	agentSrv, _, _ := newServer(t, agentCfg)
	if rec := postChat(t, agentSrv.Handler(), convA, "sk-test", nil); rec.Code != http.StatusOK {
		t.Fatalf("A 首个请求状态码 = %d", rec.Code)
	}
	if rec := postChat(t, agentSrv.Handler(), convB, "sk-test", nil); rec.Code != http.StatusTooManyRequests {
		t.Errorf("agent 作用域下 B 应该被拒（共用一个桶），状态码 = %d", rec.Code)
	}

	// session 作用域：两个会话各有 1200，都能过；同一会话再发大请求才超。
	sessCfg := testConfig(up.URL)
	sessCfg.Isolation.Limits.PerAgent.TPM = 1200
	sessCfg.Isolation.Limits.PerAgent.TPMScope = config.TPMScopeSession
	sessSrv, _, _ := newServer(t, sessCfg)
	if rec := postChat(t, sessSrv.Handler(), convA, "sk-test", nil); rec.Code != http.StatusOK {
		t.Fatalf("session 作用域 A 状态码 = %d", rec.Code)
	}
	if rec := postChat(t, sessSrv.Handler(), convB, "sk-test", nil); rec.Code != http.StatusOK {
		t.Errorf("session 作用域 B 应各自计限流，状态码 = %d；body=%s", rec.Code, rec.Body.String())
	}
	if rec := postChat(t, sessSrv.Handler(), chatBody(strings.Repeat("x", 2400), "ok", strings.Repeat("z", 1600)), "sk-test", nil); rec.Code != http.StatusTooManyRequests {
		t.Errorf("同一会话累计超限应被拒，状态码 = %d", rec.Code)
	}
}
