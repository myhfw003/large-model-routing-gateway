package server

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/myhfw003/large-model-routing-gateway/internal/config"
	"github.com/myhfw003/large-model-routing-gateway/internal/protocol/ir"
)

func TestParseIntent(t *testing.T) {
	cases := map[string]string{
		"complex":       "complex",
		"simple\n":      "simple",
		"standard task": "standard",
		"":              "",
		"我不知道":          "",
	}
	for out, want := range cases {
		if got := parseIntent(out); got != want {
			t.Errorf("parseIntent(%q) = %q，期望 %q", out, got, want)
		}
	}
}

// 分类器启用时调用小模型判档并按任务文本缓存；指令过期的执行回合不调模型。
func TestClassifyIntent(t *testing.T) {
	var calls atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"complex"},"finish_reason":"stop"}],
		  "usage":{"prompt_tokens":2,"completion_tokens":1,"total_tokens":3}}`)
	}))
	defer up.Close()

	cfg := testConfig(up.URL)
	cfg.Routing.Complexity.Classifier = config.ClassifierConfig{Enabled: true, Model: "model-a"}
	srv, _, _ := newServer(t, cfg)

	req := &ir.Request{
		Protocol: "chat",
		Model:    "auto",
		Messages: []ir.Message{{Role: ir.RoleUser, Parts: []ir.Part{{Kind: ir.PartText, Text: "请设计一个分布式一致性协议"}}}},
	}
	if hint := srv.classifyIntent(context.Background(), "test", "openai-generic", req, cfg); hint != "complex" {
		t.Fatalf("分类器应返回 complex，实际 %q", hint)
	}
	if calls.Load() != 1 {
		t.Fatalf("应调用一次分类器模型，实际 %d", calls.Load())
	}
	// 同一任务文本第二次命中缓存，不再调用模型。
	if hint := srv.classifyIntent(context.Background(), "test", "openai-generic", req, cfg); hint != "complex" || calls.Load() != 1 {
		t.Fatalf("第二次应命中缓存: hint=%q calls=%d", hint, calls.Load())
	}

	// 指令过期（后面已经跑了 2 个 assistant 回合）：不调模型，直接 standard。
	stale := &ir.Request{
		Protocol: "chat",
		Model:    "auto",
		Messages: []ir.Message{
			{Role: ir.RoleUser, Parts: []ir.Part{{Kind: ir.PartText, Text: "请设计一个分布式一致性协议"}}},
			{Role: ir.RoleAssistant, Parts: []ir.Part{{Kind: ir.PartToolUse, ToolCallID: "t1", ToolName: "read", Input: []byte(`{}`)}}},
			{Role: ir.RoleUser, Parts: []ir.Part{{Kind: ir.PartToolResult, ToolCallID: "t1", Output: []byte(`"ok"`)}}},
			{Role: ir.RoleAssistant, Parts: []ir.Part{{Kind: ir.PartToolUse, ToolCallID: "t2", ToolName: "write", Input: []byte(`{}`)}}},
			{Role: ir.RoleUser, Parts: []ir.Part{{Kind: ir.PartToolResult, ToolCallID: "t2", Output: []byte(`"ok"`)}}},
		},
	}
	before := calls.Load()
	if hint := srv.classifyIntent(context.Background(), "test", "openai-generic", stale, cfg); hint != "standard" {
		t.Fatalf("指令过期应返回 standard，实际 %q", hint)
	}
	if calls.Load() != before {
		t.Errorf("指令过期不应调用分类器模型")
	}
}

// 分类器对可关思考的模型显式关思考；这次调用记入决策日志（kind=classifier）与预算。
func TestClassifyIntentDisablesThinkingAndRecords(t *testing.T) {
	var gotBody map[string]any
	var calls atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"complex"},"finish_reason":"stop"}],
		  "usage":{"prompt_tokens":12,"completion_tokens":3,"total_tokens":15}}`)
	}))
	defer up.Close()

	cfg := testConfig(up.URL)
	cfg.Models[0].Thinking = config.ThinkingAdaptive
	cfg.Routing.Complexity.Classifier = config.ClassifierConfig{Enabled: true, Model: "model-a"}
	cfg.Isolation.Limits.PerAgent.DailyTokens = 1000
	srv, _, _ := newServer(t, cfg)
	fake := &fakeUsage{}
	srv.usage = fake

	req := &ir.Request{
		Protocol: "chat", Model: "auto",
		Messages: []ir.Message{{Role: ir.RoleUser, Parts: []ir.Part{{Kind: ir.PartText, Text: "请设计一个分布式一致性协议"}}}},
	}
	if hint := srv.classifyIntent(context.Background(), "test", "openai-generic", req, cfg); hint != "complex" {
		t.Fatalf("hint = %q，期望 complex", hint)
	}
	thinking, _ := gotBody["thinking"].(map[string]any)
	if thinking == nil || thinking["type"] != "disabled" {
		t.Errorf("分类器请求应显式关闭思考，实际 thinking=%v", gotBody["thinking"])
	}
	recs := fake.snapshot()
	if len(recs) != 1 || recs[0].Kind != "classifier" || recs[0].Decision.Model != "model-a" {
		t.Fatalf("应记录一条 kind=classifier 的旁路调用: %+v", recs)
	}
	if recs[0].InputTokens != 12 || recs[0].OutputTokens != 3 || recs[0].ListCost <= 0 {
		t.Errorf("旁路调用用量/成本没记全: %+v", recs[0])
	}
	if st := srv.limiter.BudgetUsed(budgetAgentKey, time.Now()); st.DailyTokens != 15 {
		t.Errorf("分类器用量应计入 agent 预算，实际 %+v", st)
	}
	if calls.Load() != 1 {
		t.Errorf("上游调用数 = %d", calls.Load())
	}
}

// 模型拒绝关闭思考时，按原配置再试一次。
func TestClassifyIntentFallsBackWhenThinkingOffRejected(t *testing.T) {
	var calls atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if _, has := body["thinking"]; has {
			w.WriteHeader(http.StatusBadRequest)
			io.WriteString(w, `{"error":{"message":"thinking cannot be disabled"}}`)
			return
		}
		io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"simple"},"finish_reason":"stop"}],
		  "usage":{"prompt_tokens":5,"completion_tokens":1,"total_tokens":6}}`)
	}))
	defer up.Close()

	cfg := testConfig(up.URL)
	cfg.Models[0].Thinking = config.ThinkingAuto
	cfg.Routing.Complexity.Classifier = config.ClassifierConfig{Enabled: true, Model: "model-a"}
	srv, _, _ := newServer(t, cfg)

	req := &ir.Request{
		Protocol: "chat", Model: "auto",
		Messages: []ir.Message{{Role: ir.RoleUser, Parts: []ir.Part{{Kind: ir.PartText, Text: "翻译一句话"}}}},
	}
	if hint := srv.classifyIntent(context.Background(), "test", "openai-generic", req, cfg); hint != "simple" {
		t.Fatalf("hint = %q，期望 simple", hint)
	}
	if calls.Load() != 2 {
		t.Errorf("拒绝关思考后应重试一次，上游调用数 = %d", calls.Load())
	}
}

// 未指定分类器模型时，能关思考的 light 订阅模型排在强制思考的前面。
func TestClassifierCandidatesPreferThinkingOff(t *testing.T) {
	cfg := testConfig("http://127.0.0.1:1")
	cfg.Plans = map[string]config.PlanConfig{"p": {}}
	cfg.Models = []config.ModelConfig{
		{ID: "forced", Provider: "deepseek", Tier: config.TierLight, Plan: "p"},
		{ID: "flexible", Provider: "deepseek", Tier: config.TierLight, Plan: "p", Thinking: config.ThinkingAdaptive},
		{ID: "strong", Provider: "deepseek", Tier: config.TierStrong, Plan: "p"},
	}
	cands := classifierCandidates(cfg)
	if len(cands) == 0 || cands[0].ID != "flexible" {
		t.Fatalf("应优先选能关思考的 light 订阅模型，实际 %+v", cands)
	}
	if len(cands) != 2 {
		t.Fatalf("候选应只含 light 订阅模型，实际 %+v", cands)
	}
}

// 上游要求会话标识头（session_header）时，分类器的旁路请求也必须带上，
// 否则会像 OpenCode 那样被 400 MissingSessionID 拒绝、分类器静默失效。
func TestClassifyIntentSendsSessionHeader(t *testing.T) {
	var gotHeader string
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHeader = r.Header.Get("X-Opencode-Session")
		if gotHeader == "" {
			w.WriteHeader(http.StatusBadRequest)
			io.WriteString(w, `{"error":"MissingSessionID"}`)
			return
		}
		io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"complex"},"finish_reason":"stop"}],
		  "usage":{"prompt_tokens":5,"completion_tokens":1,"total_tokens":6}}`)
	}))
	defer up.Close()

	cfg := testConfig(up.URL)
	cfg.Providers["deepseek"] = config.ProviderConfig{
		BaseURL: up.URL, APIKeyEnv: "DS_KEY", SessionHeader: "X-Opencode-Session",
	}
	cfg.Routing.Complexity.Classifier = config.ClassifierConfig{Enabled: true, Model: "model-a"}
	srv, _, _ := newServer(t, cfg)
	req := &ir.Request{
		Protocol: "chat", Model: "auto",
		Messages: []ir.Message{{Role: ir.RoleUser, Parts: []ir.Part{{Kind: ir.PartText, Text: "请分析这个问题"}}}},
	}
	if hint := srv.classifyIntent(context.Background(), "test", "openai-generic", req, cfg); hint != "complex" {
		t.Fatalf("hint = %q，期望 complex（会话头 %q）", hint, gotHeader)
	}
	if gotHeader != "llmgw-classifier" {
		t.Errorf("分类器请求头 X-Opencode-Session = %q，期望 llmgw-classifier", gotHeader)
	}
}
