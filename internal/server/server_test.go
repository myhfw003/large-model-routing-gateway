package server

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/myhfw003/large-model-routing-gateway/internal/config"
	"github.com/myhfw003/large-model-routing-gateway/internal/health"
	"github.com/myhfw003/large-model-routing-gateway/internal/identity"
	"github.com/myhfw003/large-model-routing-gateway/internal/protocol/responses"
	"github.com/myhfw003/large-model-routing-gateway/internal/provider"
	"github.com/myhfw003/large-model-routing-gateway/internal/telemetry"
)

func testConfig(upstreamURL string) *config.Config {
	return &config.Config{
		Server: config.ServerConfig{
			Addr:             "127.0.0.1:0",
			FirstByteTimeout: config.Duration(2 * time.Second),
			MaxBodyBytes:     1 << 20,
			APIKeys:          []config.APIKey{{Name: "test", Env: "GW_KEY"}},
		},
		Protocols: config.ProtocolsConfig{
			ChatCompletions: config.ProtocolSwitch{Enabled: true},
		},
		Providers: map[string]config.ProviderConfig{
			"deepseek": {BaseURL: upstreamURL, APIKeyEnv: "DS_KEY"},
		},
		Pricing: config.PricingConfig{
			Models: map[string]config.ModelPricing{
				"model-a": {Peak: config.Price{In: 2, Out: 8, CacheHit: 0.04}, Off: config.Price{In: 1, Out: 4, CacheHit: 0.02}},
				"model-b": {Peak: config.Price{In: 2, Out: 8, CacheHit: 0.04}, Off: config.Price{In: 1, Out: 4, CacheHit: 0.02}},
			},
		},
		Models: []config.ModelConfig{
			{ID: "model-a", Provider: "deepseek", Tier: config.TierStrong, Quality: 0.9,
				Capabilities: []string{"tools", "json"}, ContextLimit: 100_000, MaxOutput: 8_000},
			{ID: "model-b", Provider: "deepseek", Tier: config.TierStrong, Quality: 0.9,
				Capabilities: []string{"tools", "json"}, ContextLimit: 100_000, MaxOutput: 8_000},
		},
		ModelAliases: map[string]string{
			"claude-sonnet-4-6": "auto:strong",
			"gpt-5-codex":       "auto:strong",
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
			Fallback:    []string{"model-b"},
			MaxAttempts: 2,
			// 夹具里的 model-a / model-b 都是按量计费模型（没有套餐、pricing 非零）。
			// 这套配置打开按量兜底，方便验证请求生命周期本身；
			// 默认关闭按量兜底的行为由 TestPaygFallback* 单独覆盖。
			AllowPaygFallback: true,
		},
	}
}

func envFor(keys map[string]string) func(string) string {
	return func(k string) string { return keys[k] }
}

func newServer(t *testing.T, cfg *config.Config) (*Server, *telemetry.DecisionLogger, string) {
	t.Helper()
	env := envFor(map[string]string{"GW_KEY": "sk-test", "DS_KEY": "upstream-key"})
	kr, _, err := identity.NewKeyRing(cfg, env)
	if err != nil {
		t.Fatalf("NewKeyRing: %v", err)
	}
	reg, _ := provider.NewRegistry(cfg, env)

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
		Responses: responses.NewMemoryStore(),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return srv, logger, logPath
}

func postChat(t *testing.T, h http.Handler, body, key string, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

const basicBody = `{"model":"auto","messages":[{"role":"user","content":"只回复 OK"}]}`

func TestChatUnauthorized(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("未授权请求不应到达上游")
	}))
	defer up.Close()

	srv, _, _ := newServer(t, testConfig(up.URL))
	rec := postChat(t, srv.Handler(), basicBody, "", nil)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("状态码 = %d，期望 401；body=%s", rec.Code, rec.Body.String())
	}
}

func TestChatNonStreamSuccessAndLog(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer upstream-key" {
			t.Errorf("上游认证头 = %q", got)
		}
		io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"OK"},"finish_reason":"stop"}],
		  "usage":{"prompt_tokens":8,"completion_tokens":2,"total_tokens":10,"prompt_cache_hit_tokens":3}}`)
	}))
	defer up.Close()

	srv, _, logPath := newServer(t, testConfig(up.URL))
	rec := postChat(t, srv.Handler(), basicBody, "sk-test", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d，body=%s", rec.Code, rec.Body.String())
	}

	var out struct {
		Model   string `json:"model"`
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("响应不是 JSON: %v", err)
	}
	if out.Model != "auto" {
		t.Errorf("响应 model 应回写客户端原名 auto，实际 %q", out.Model)
	}
	if out.Choices[0].Message.Content != "OK" {
		t.Errorf("响应内容 = %q", out.Choices[0].Message.Content)
	}

	decisionRaw := rec.Header().Get("X-GW-Decision")
	if decisionRaw == "" {
		t.Fatal("缺少 X-GW-Decision 响应头")
	}
	decoded, err := base64.StdEncoding.DecodeString(decisionRaw)
	if err != nil {
		t.Fatalf("X-GW-Decision 不是合法 base64: %v", err)
	}
	var decision map[string]any
	if err := json.Unmarshal(decoded, &decision); err != nil {
		t.Fatalf("X-GW-Decision 不是合法 JSON: %v", err)
	}
	if decision["model"] != "model-a" {
		t.Errorf("决策模型 = %v，期望 model-a", decision["model"])
	}
	if rec.Header().Get("X-GW-Attempt") != "1" {
		t.Errorf("X-GW-Attempt = %q，期望 1", rec.Header().Get("X-GW-Attempt"))
	}

	data, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("读决策日志失败: %v", err)
	}
	if n := strings.Count(string(data), "\n"); n != 1 {
		t.Errorf("决策日志行数 = %d，期望 1", n)
	}
	var rec1 map[string]any
	if err := json.Unmarshal([]byte(strings.Split(string(data), "\n")[0]), &rec1); err != nil {
		t.Fatalf("决策日志不是 JSON: %v", err)
	}
	if rec1["status"] != "ok" || rec1["agent"] != "openai-generic" {
		t.Errorf("决策日志字段错误: %v", rec1)
	}
	if rec1["input_tokens"].(float64) != 8 || rec1["cache_read_tokens"].(float64) != 3 {
		t.Errorf("决策日志 usage 错误: %v", rec1)
	}
}

func TestChatFailover(t *testing.T) {
	var models []string
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Model string `json:"model"`
		}
		json.NewDecoder(r.Body).Decode(&in)
		models = append(models, in.Model)
		if in.Model == "model-a" {
			w.WriteHeader(http.StatusInternalServerError)
			io.WriteString(w, `{"error":"boom"}`)
			return
		}
		io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"OK"},"finish_reason":"stop"}],
		  "usage":{"prompt_tokens":8,"completion_tokens":2,"total_tokens":10}}`)
	}))
	defer up.Close()

	srv, _, _ := newServer(t, testConfig(up.URL))
	rec := postChat(t, srv.Handler(), basicBody, "sk-test", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("兜底后状态码 = %d，body=%s", rec.Code, rec.Body.String())
	}
	if strings.Join(models, ",") != "model-a,model-b" {
		t.Errorf("上游调用顺序 = %v，期望 model-a,model-b", models)
	}
	if rec.Header().Get("X-GW-Attempt") != "2" {
		t.Errorf("X-GW-Attempt = %q，期望 2", rec.Header().Get("X-GW-Attempt"))
	}
}

func TestChatPinHeaderNotForwarded(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("X-GW-Model"); got != "" {
			t.Errorf("X-GW-Model 不得转发上游，实际 %q", got)
		}
		var in struct {
			Model string `json:"model"`
		}
		json.NewDecoder(r.Body).Decode(&in)
		if in.Model != "model-b" {
			t.Errorf("上游 model = %q，期望 model-b", in.Model)
		}
		io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"OK"},"finish_reason":"stop"}],
		  "usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`)
	}))
	defer up.Close()

	srv, _, _ := newServer(t, testConfig(up.URL))
	rec := postChat(t, srv.Handler(), basicBody, "sk-test", map[string]string{"X-GW-Model": "deepseek/model-b"})
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d，body=%s", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("X-GW-Decision") == "" {
		t.Error("固定模型请求也应有决策头")
	}
}

func TestChatStream(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		f := w.(http.Flusher)
		for _, line := range []string{
			`data: {"choices":[{"delta":{"content":"你"},"finish_reason":null}]}`,
			"",
			`data: {"choices":[{"delta":{"content":"好"},"finish_reason":"stop"}]}`,
			"",
			`data: {"choices":[],"usage":{"prompt_tokens":3,"completion_tokens":2,"total_tokens":5}}`,
			"",
			`data: [DONE]`,
			"",
		} {
			fmt.Fprintln(w, line)
			f.Flush()
		}
	}))
	defer up.Close()

	srv, _, _ := newServer(t, testConfig(up.URL))
	body := `{"model":"auto","stream":true,"messages":[{"role":"user","content":"你好"}]}`
	rec := postChat(t, srv.Handler(), body, "sk-test", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d，body=%s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "text/event-stream") {
		t.Errorf("Content-Type = %q", ct)
	}
	out := rec.Body.String()
	for _, want := range []string{
		`"role":"assistant"`,
		`"content":"你"`,
		`"content":"好"`,
		`"finish_reason":"stop"`,
		`"usage":{"prompt_tokens":3`,
		"data: [DONE]",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("SSE 缺少 %q\n输出:\n%s", want, out)
		}
	}
}

func TestModelsCatalog(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer up.Close()

	srv, _, _ := newServer(t, testConfig(up.URL))
	req := httptest.NewRequest(http.MethodGet, "/v1/models?limit=1000", nil)
	req.Header.Set("Authorization", "Bearer sk-test")
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d", rec.Code)
	}
	var out struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("响应不是 JSON: %v", err)
	}
	ids := make(map[string]bool)
	for _, m := range out.Data {
		ids[m.ID] = true
	}
	for _, want := range []string{"auto", "auto:strong", "auto:cheap", "model-a", "deepseek/model-a", "claude-sonnet-4-6"} {
		if !ids[want] {
			t.Errorf("模型目录缺少 %q", want)
		}
	}
}

func TestHelloAndHealthz(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer up.Close()

	srv, _, _ := newServer(t, testConfig(up.URL))
	h := srv.Handler()

	req := httptest.NewRequest(http.MethodHead, "/api/hello", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Errorf("HEAD /api/hello = %d，期望 200", rec.Code)
	}

	req = httptest.NewRequest(http.MethodGet, "/healthz", nil)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"status":"ok"`) {
		t.Errorf("GET /healthz = %d body=%s", rec.Code, rec.Body.String())
	}
}

func TestChatUnknownModelRejectedWhenConfigured(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer up.Close()

	cfg := testConfig(up.URL)
	cfg.Agents.UnknownModel = config.UnknownReject
	srv, _, _ := newServer(t, cfg)

	body := `{"model":"totally-unknown","messages":[{"role":"user","content":"hi"}]}`
	rec := postChat(t, srv.Handler(), body, "sk-test", nil)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("状态码 = %d，期望 400；body=%s", rec.Code, rec.Body.String())
	}
}

// 上游发出第一个增量后卡住不再输出时，流式请求不能一直挂着：
// 空闲看门狗要在上限内取消上游并给客户端一个明确的错误。
func TestChatStreamIdleTimeout(t *testing.T) {
	release := make(chan struct{})
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		f := w.(http.Flusher)
		fmt.Fprintln(w, `data: {"choices":[{"delta":{"content":"半句"},"finish_reason":null}]}`)
		f.Flush()
		<-release // 上游卡住，既不继续输出也不结束
	}))
	defer up.Close()
	defer close(release)

	cfg := testConfig(up.URL)
	cfg.Server.StreamIdleTimeout = config.Duration(300 * time.Millisecond)
	cfg.Server.FirstByteTimeout = config.Duration(30 * time.Second)
	srv, _, _ := newServer(t, cfg)

	body := `{"model":"auto","stream":true,"messages":[{"role":"user","content":"你好"}]}`
	start := time.Now()
	rec := postChat(t, srv.Handler(), body, "sk-test", nil)
	if d := time.Since(start); d > 10*time.Second {
		t.Fatalf("空闲超时未生效，请求挂了 %s", d)
	}
	if !strings.Contains(rec.Body.String(), "长时间未读取") {
		t.Errorf("应提示客户端长时间未读取，body=%s", rec.Body.String())
	}
}

// 零 Key 启动：网关能起来，业务面一律 401 并提示去创建 Key；显式匿名才放行。
func TestZeroKeyStartup(t *testing.T) {
	cfg := testConfig("http://127.0.0.1:1")
	cfg.Server.APIKeys = nil
	srv, _, _ := newServer(t, cfg)

	rec := postChat(t, srv.Handler(), basicBody, "", nil)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("零 Key 时状态码 = %d，期望 401", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "尚未创建任何虚拟 Key") {
		t.Errorf("错误信息应提示先创建 Key，实际: %s", rec.Body.String())
	}
	rec = postChat(t, srv.Handler(), basicBody, "sk-anything", nil)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("零 Key 时带任意 Key 状态码 = %d，期望 401", rec.Code)
	}

	anonCfg := testConfig("http://127.0.0.1:1")
	anonCfg.Server.APIKeys = nil
	anonCfg.Server.AllowAnonymous = true
	anon, _, _ := newServer(t, anonCfg)
	req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	rec2 := httptest.NewRecorder()
	anon.Handler().ServeHTTP(rec2, req)
	if rec2.Code == http.StatusUnauthorized {
		t.Errorf("allow_anonymous=true 且零 Key 时不应 401（实际 %d）", rec2.Code)
	}
}
