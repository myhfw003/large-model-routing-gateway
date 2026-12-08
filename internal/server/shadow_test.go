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
	"sync"
	"testing"
	"time"

	"github.com/myhfw003/large-model-routing-gateway/internal/config"
	"github.com/myhfw003/large-model-routing-gateway/internal/health"
	"github.com/myhfw003/large-model-routing-gateway/internal/identity"
	"github.com/myhfw003/large-model-routing-gateway/internal/protocol/responses"
	"github.com/myhfw003/large-model-routing-gateway/internal/provider"
	"github.com/myhfw003/large-model-routing-gateway/internal/telemetry"
)

// shadowConfig 是「light 主路由 + 两个 strong 候选」的测试配置。
func shadowConfig(upstreamURL string) *config.Config {
	cfg := testConfig(upstreamURL)
	cfg.Models = []config.ModelConfig{
		{ID: "model-light", Provider: "deepseek", Tier: config.TierLight, Quality: 0.80,
			Capabilities: []string{"tools", "json"}, ContextLimit: 100_000, MaxOutput: 8_000},
		{ID: "model-strong", Provider: "deepseek", Tier: config.TierStrong, Quality: 0.90,
			Capabilities: []string{"tools", "json"}, ContextLimit: 100_000, MaxOutput: 8_000},
		{ID: "model-strong-b", Provider: "deepseek", Tier: config.TierStrong, Quality: 0.95,
			Capabilities: []string{"tools", "json"}, ContextLimit: 100_000, MaxOutput: 8_000},
	}
	cfg.Pricing.Models["model-light"] = config.ModelPricing{
		Peak: config.Price{In: 2, Out: 8, CacheHit: 0.04}, Off: config.Price{In: 1, Out: 4, CacheHit: 0.02}}
	cfg.Pricing.Models["model-strong"] = config.ModelPricing{
		Peak: config.Price{In: 9, Out: 27, CacheHit: 0.3}, Off: config.Price{In: 4.5, Out: 13.5, CacheHit: 0.15}}
	cfg.Pricing.Models["model-strong-b"] = config.ModelPricing{
		Peak: config.Price{In: 9, Out: 27, CacheHit: 0.3}, Off: config.Price{In: 4.5, Out: 13.5, CacheHit: 0.15}}
	cfg.Routing.Mode = config.ModeComplexity
	cfg.Routing.Fallback = []string{"model-strong"}
	cfg.Routing.MaxAttempts = 1
	cfg.Telemetry = config.TelemetryConfig{
		DecisionLog:        "decision.jsonl",
		ShadowTrafficRatio: 1,
		ShadowLog:          "shadow.jsonl",
		ShadowStoreContent: true,
		ShadowMaxConcurr:   2,
		ShadowTimeout:      config.Duration(5 * time.Second),
	}
	return cfg
}

func newShadowServer(t *testing.T, cfg *config.Config) (*Server, string) {
	t.Helper()
	env := envFor(map[string]string{"GW_KEY": "sk-test", "DS_KEY": "upstream-key"})
	kr, _, err := identity.NewKeyRing(cfg, env)
	if err != nil {
		t.Fatalf("NewKeyRing: %v", err)
	}
	reg, _ := provider.NewRegistry(cfg, env)

	dir := t.TempDir()
	shadowPath := filepath.Join(dir, "shadow.jsonl")
	shadowLog, err := telemetry.NewShadowLogger(shadowPath)
	if err != nil {
		t.Fatalf("NewShadowLogger: %v", err)
	}
	t.Cleanup(func() { _ = shadowLog.Close() })

	srv, err := New(Deps{
		Config:    config.NewStore(cfg),
		Keys:      kr,
		Providers: reg,
		Health:    health.New(),
		Decisions: nil,
		Shadow:    shadowLog,
		Responses: responses.NewMemoryStore(),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return srv, shadowPath
}

// shadowUpstream 是按模型返回固定内容的 mock 上游，记录每个模型的调用次数。
type shadowUpstream struct {
	mu     sync.Mutex
	calls  map[string]int
	fail   map[string]bool
	block  chan struct{} // 非 nil 时 strong 模型调用会阻塞直到通道关闭
	server *httptest.Server
}

func newShadowUpstream(t *testing.T) *shadowUpstream {
	u := &shadowUpstream{calls: map[string]int{}, fail: map[string]bool{}}
	u.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Model  string `json:"model"`
			Stream bool   `json:"stream"`
		}
		_ = json.NewDecoder(r.Body).Decode(&in)

		u.mu.Lock()
		u.calls[in.Model]++
		fail := u.fail[in.Model]
		block := u.block
		u.mu.Unlock()

		if block != nil && strings.HasPrefix(in.Model, "model-strong") {
			<-block
		}
		if fail {
			w.WriteHeader(http.StatusInternalServerError)
			io.WriteString(w, `{"error":"boom"}`)
			return
		}
		content := "L"
		if strings.HasPrefix(in.Model, "model-strong") {
			content = "S"
		}
		if in.Stream {
			w.Header().Set("Content-Type", "text/event-stream")
			f := w.(http.Flusher)
			for _, line := range []string{
				`data: {"choices":[{"delta":{"content":"` + content + `"},"finish_reason":null}]}`,
				"",
				`data: {"choices":[{"delta":{"content":"-tail"},"finish_reason":"stop"}]}`,
				"",
				`data: {"choices":[],"usage":{"prompt_tokens":8,"completion_tokens":2,"total_tokens":10}}`,
				"",
				`data: [DONE]`,
				"",
			} {
				fmt.Fprintln(w, line)
				f.Flush()
			}
			return
		}
		io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"`+content+`"},"finish_reason":"stop"}],
		  "usage":{"prompt_tokens":8,"completion_tokens":2,"total_tokens":10}}`)
	}))
	t.Cleanup(u.server.Close)
	return u
}

func (u *shadowUpstream) count(model string) int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.calls[model]
}

func (u *shadowUpstream) total() int {
	u.mu.Lock()
	defer u.mu.Unlock()
	n := 0
	for _, v := range u.calls {
		n += v
	}
	return n
}

func readShadowRecords(t *testing.T, path string) []telemetry.ShadowRecord {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读影子日志: %v", err)
	}
	var out []telemetry.ShadowRecord
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		if line == "" {
			continue
		}
		var rec telemetry.ShadowRecord
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("影子日志不是 JSON: %v", err)
		}
		out = append(out, rec)
	}
	return out
}

const cheapBody = `{"model":"auto:cheap","messages":[{"role":"user","content":"只回复 OK"}]}`

func TestShadowNonStream(t *testing.T) {
	up := newShadowUpstream(t)
	srv, path := newShadowServer(t, shadowConfig(up.server.URL))

	rec := postChat(t, srv.Handler(), cheapBody, "sk-test", map[string]string{"X-Request-Id": "req-shadow-1"})
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d，body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"content":"L"`) {
		t.Errorf("客户端应拿到主路由（light）的输出: %s", rec.Body.String())
	}
	srv.WaitShadow(5 * time.Second)

	if up.count("model-light") != 1 || up.count("model-strong-b") != 1 || up.total() != 2 {
		t.Errorf("上游调用 = %v，期望 light 1 次 + strong-b 1 次", up.calls)
	}

	records := readShadowRecords(t, path)
	if len(records) != 1 {
		t.Fatalf("影子记录数 = %d，期望 1", len(records))
	}
	r := records[0]
	if r.Status != telemetry.ShadowOK || r.RequestID != "req-shadow-1" {
		t.Errorf("记录 = %+v", r)
	}
	if r.PrimaryModel != "model-light" || r.PrimaryTier != config.TierLight {
		t.Errorf("主侧模型 = %s/%s", r.PrimaryModel, r.PrimaryTier)
	}
	// 自动基线取 quality 最高的 strong 档。
	if r.ShadowModel != "model-strong-b" {
		t.Errorf("影子基线 = %s，期望 model-strong-b", r.ShadowModel)
	}
	if r.Primary.Output == nil || r.Primary.Output.Text != "L" {
		t.Errorf("主侧输出 = %+v", r.Primary.Output)
	}
	if r.Shadow.Output == nil || r.Shadow.Output.Text != "S" {
		t.Errorf("影子输出 = %+v", r.Shadow.Output)
	}
	if len(r.Prompt) != 1 || r.Prompt[0].Role != "user" || r.Prompt[0].Content != "只回复 OK" {
		t.Errorf("prompt = %+v", r.Prompt)
	}
	if r.PromptHash == "" {
		t.Error("缺少 prompt_hash")
	}
	if r.Primary.Cost <= 0 || r.Shadow.Cost <= 0 {
		t.Errorf("成本应大于 0: primary=%v shadow=%v", r.Primary.Cost, r.Shadow.Cost)
	}
	if r.Primary.InputTokens != 8 || r.Shadow.OutputTokens != 2 {
		t.Errorf("用量 = %+v / %+v", r.Primary, r.Shadow)
	}
	if r.Client != "test" || r.Protocol != "chat" || r.Agent != "openai-generic" {
		t.Errorf("归因字段 = %s/%s/%s", r.Client, r.Protocol, r.Agent)
	}

	// 决策头标记本次请求被抽样。
	raw, err := base64.StdEncoding.DecodeString(rec.Header().Get("X-GW-Decision"))
	if err != nil {
		t.Fatalf("X-GW-Decision: %v", err)
	}
	var decision map[string]any
	_ = json.Unmarshal(raw, &decision)
	if decision["shadow_model"] != "model-strong-b" {
		t.Errorf("决策头 shadow_model = %v", decision["shadow_model"])
	}

	stats := srv.ShadowStats()
	if stats["started"] != 1 || stats["ok"] != 1 {
		t.Errorf("计数 = %v", stats)
	}
}

func TestShadowSkipped(t *testing.T) {
	cases := []struct {
		name    string
		mutate  func(cfg *config.Config)
		body    string
		headers map[string]string
		want    string // 期望的跳过计数键
	}{
		{
			name:   "比例为 0",
			mutate: func(cfg *config.Config) { cfg.Telemetry.ShadowTrafficRatio = 0 },
			body:   cheapBody,
		},
		{
			name: "主路由已是 strong",
			body: `{"model":"auto:strong","messages":[{"role":"user","content":"只回复 OK"}]}`,
			want: "skipped_strong",
		},
		{
			name:    "固定模型",
			body:    cheapBody,
			headers: map[string]string{"X-GW-Model": "deepseek/model-light"},
			want:    "skipped_pinned",
		},
		{
			name:    "请求头关闭",
			body:    cheapBody,
			headers: map[string]string{"X-GW-Shadow": "off"},
			want:    "skipped_disabled",
		},
		{
			name:   "未命中抽样",
			mutate: func(cfg *config.Config) { cfg.Telemetry.ShadowTrafficRatio = 0.5 },
			body:   cheapBody,
			want:   "skipped_not_sampled",
		},
		{
			name: "没有可用基线",
			mutate: func(cfg *config.Config) {
				// 只停用 strong 档：light 主路由照常服务，但没有影子基线可选。
				for i := range cfg.Models {
					if cfg.Models[i].Tier == config.TierStrong {
						cfg.Models[i].Enabled = new(bool)
					}
				}
			},
			body: cheapBody,
			want: "skipped_no_model",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			up := newShadowUpstream(t)
			cfg := shadowConfig(up.server.URL)
			if tc.mutate != nil {
				tc.mutate(cfg)
			}
			srv, path := newShadowServer(t, cfg)

			headers := map[string]string{"X-Request-Id": "req-skip"}
			for k, v := range tc.headers {
				headers[k] = v
			}
			// 抽样比例在 (0,1) 之间时挑一个确定不命中的 request_id；
			// 比例为 1 时恒命中，不能用这个循环（会死循环）。
			if ratio := cfg.Telemetry.ShadowTrafficRatio; ratio > 0 && ratio < 1 {
				for telemetry.ShadowSampled(headers["X-Request-Id"], ratio) {
					headers["X-Request-Id"] += "x"
				}
			}

			rec := postChat(t, srv.Handler(), tc.body, "sk-test", headers)
			if rec.Code != http.StatusOK {
				t.Fatalf("状态码 = %d，body=%s", rec.Code, rec.Body.String())
			}
			srv.WaitShadow(2 * time.Second)

			if up.total() != 1 {
				t.Errorf("上游调用数 = %d，期望只有主请求 1 次", up.total())
			}
			if records := readShadowRecords(t, path); len(records) != 0 {
				t.Errorf("不应有影子记录，实际 %d 条", len(records))
			}
			if tc.want != "" && srv.ShadowStats()[tc.want] != 1 {
				t.Errorf("计数 %s = %d，期望 1；全部 = %v", tc.want, srv.ShadowStats()[tc.want], srv.ShadowStats())
			}
		})
	}
}

func TestShadowExplicitModelAndNoContent(t *testing.T) {
	up := newShadowUpstream(t)
	cfg := shadowConfig(up.server.URL)
	cfg.Telemetry.ShadowModel = "deepseek/model-strong"
	cfg.Telemetry.ShadowStoreContent = false
	srv, path := newShadowServer(t, cfg)

	rec := postChat(t, srv.Handler(), cheapBody, "sk-test", map[string]string{"X-Request-Id": "req-explicit"})
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d，body=%s", rec.Code, rec.Body.String())
	}
	srv.WaitShadow(5 * time.Second)

	if up.count("model-strong") != 1 || up.count("model-strong-b") != 0 {
		t.Errorf("显式基线应只用 model-strong: %v", up.calls)
	}
	records := readShadowRecords(t, path)
	if len(records) != 1 {
		t.Fatalf("影子记录数 = %d", len(records))
	}
	r := records[0]
	if r.Status != telemetry.ShadowOK || r.ShadowModel != "model-strong" {
		t.Errorf("记录 = %+v", r)
	}
	if r.Prompt != nil || r.Tools != nil || r.PromptHash == "" {
		t.Errorf("shadow_store_content=false 时不应落原文: prompt=%v tools=%v hash=%q", r.Prompt, r.Tools, r.PromptHash)
	}
	if r.Primary.Output == nil || r.Primary.Output.Text != "" || r.Shadow.Output.Text != "" {
		t.Errorf("不应落输出原文: %+v / %+v", r.Primary.Output, r.Shadow.Output)
	}
	if r.Primary.TotalTokens != 10 || r.Shadow.TotalTokens != 10 {
		t.Error("元数据仍应保留用量")
	}
}

func TestShadowUpstreamFailureDoesNotAffectClient(t *testing.T) {
	up := newShadowUpstream(t)
	up.fail["model-strong-b"] = true
	srv, path := newShadowServer(t, shadowConfig(up.server.URL))

	rec := postChat(t, srv.Handler(), cheapBody, "sk-test", map[string]string{"X-Request-Id": "req-fail"})
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"content":"L"`) {
		t.Fatalf("主请求应不受影响: %d %s", rec.Code, rec.Body.String())
	}
	srv.WaitShadow(5 * time.Second)

	records := readShadowRecords(t, path)
	if len(records) != 1 {
		t.Fatalf("影子记录数 = %d", len(records))
	}
	r := records[0]
	if r.Status != telemetry.ShadowError || r.Error == "" {
		t.Errorf("记录 = %+v", r)
	}
	if r.Primary.Output == nil || r.Primary.Output.Text != "L" {
		t.Errorf("主侧输出应保留: %+v", r.Primary.Output)
	}
	if r.Shadow.OK || r.Shadow.Output != nil {
		t.Errorf("影子侧应为失败且无输出: %+v", r.Shadow)
	}
	if srv.ShadowStats()["shadow_error"] != 1 {
		t.Errorf("计数 = %v", srv.ShadowStats())
	}
}

func TestShadowPrimaryFailure(t *testing.T) {
	up := newShadowUpstream(t)
	up.fail["model-light"] = true
	srv, path := newShadowServer(t, shadowConfig(up.server.URL))

	rec := postChat(t, srv.Handler(), cheapBody, "sk-test", map[string]string{"X-Request-Id": "req-primary-fail"})
	if rec.Code == http.StatusOK {
		t.Fatalf("主请求应失败: %s", rec.Body.String())
	}
	srv.WaitShadow(5 * time.Second)

	records := readShadowRecords(t, path)
	if len(records) != 1 {
		t.Fatalf("影子记录数 = %d", len(records))
	}
	if r := records[0]; r.Status != telemetry.ShadowPrimaryError || r.Primary.OK {
		t.Errorf("记录 = %+v", r)
	}
}

func TestShadowStreamingCapturesPrimaryOutput(t *testing.T) {
	up := newShadowUpstream(t)
	srv, path := newShadowServer(t, shadowConfig(up.server.URL))

	body := `{"model":"auto:cheap","stream":true,"messages":[{"role":"user","content":"只回复 OK"}]}`
	rec := postChat(t, srv.Handler(), body, "sk-test", map[string]string{"X-Request-Id": "req-stream"})
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d，body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"content":"L"`) {
		t.Errorf("流式响应应来自主路由: %s", rec.Body.String())
	}
	srv.WaitShadow(5 * time.Second)

	records := readShadowRecords(t, path)
	if len(records) != 1 {
		t.Fatalf("影子记录数 = %d", len(records))
	}
	r := records[0]
	if r.Status != telemetry.ShadowOK {
		t.Fatalf("记录 = %+v", r)
	}
	// 影子调用始终非流式；主侧输出从流式事件中旁路收集。
	if r.Primary.Output == nil || r.Primary.Output.Text != "L-tail" || r.Primary.Output.FinishReason != "stop" {
		t.Errorf("主侧输出 = %+v", r.Primary.Output)
	}
	if r.Shadow.Output == nil || r.Shadow.Output.Text != "S" {
		t.Errorf("影子输出 = %+v", r.Shadow.Output)
	}
	if r.Primary.TotalTokens != 10 {
		t.Errorf("主侧用量 = %+v", r.Primary)
	}
}

func TestShadowConcurrencyCap(t *testing.T) {
	up := newShadowUpstream(t)
	release := make(chan struct{})
	up.block = release

	cfg := shadowConfig(up.server.URL)
	cfg.Telemetry.ShadowMaxConcurr = 1
	srv, path := newShadowServer(t, cfg)

	// 第一个请求占用唯一的影子名额，影子调用阻塞在上游。
	rec := postChat(t, srv.Handler(), cheapBody, "sk-test", map[string]string{"X-Request-Id": "req-busy-1"})
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d", rec.Code)
	}
	// 第二个请求应因名额已满而跳过。
	rec = postChat(t, srv.Handler(), cheapBody, "sk-test", map[string]string{"X-Request-Id": "req-busy-2"})
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d", rec.Code)
	}
	if srv.ShadowStats()["skipped_busy"] != 1 {
		t.Errorf("skipped_busy = %d，期望 1；全部 = %v", srv.ShadowStats()["skipped_busy"], srv.ShadowStats())
	}

	close(release)
	srv.WaitShadow(5 * time.Second)

	records := readShadowRecords(t, path)
	if len(records) != 1 || records[0].RequestID != "req-busy-1" || records[0].Status != telemetry.ShadowOK {
		t.Fatalf("影子记录 = %+v", records)
	}
}

func TestShadowDisabledWithoutLogger(t *testing.T) {
	up := newShadowUpstream(t)
	cfg := shadowConfig(up.server.URL)
	srv, _ := newShadowServer(t, cfg)
	srv.shadow = nil

	rec := postChat(t, srv.Handler(), cheapBody, "sk-test", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d", rec.Code)
	}
	if up.total() != 1 {
		t.Errorf("未配置影子日志时不应发起影子调用: %v", up.calls)
	}
}
