package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/myhfw003/large-model-routing-gateway/internal/config"
	"github.com/myhfw003/large-model-routing-gateway/internal/protocol/ir"
)

func newTestRegistry(t *testing.T, url string) *Registry {
	t.Helper()
	cfg := &config.Config{Providers: map[string]config.ProviderConfig{
		"deepseek": {BaseURL: url, APIKeyEnv: "DS_KEY"},
	}}
	reg, warnings := NewRegistry(cfg, func(k string) string {
		if k == "DS_KEY" {
			return "sk-test"
		}
		return ""
	})
	if len(warnings) != 0 {
		t.Fatalf("不应有告警: %v", warnings)
	}
	return reg
}

func sampleRequest() *ir.Request {
	temp := 0.3
	return &ir.Request{
		Model:       "auto",
		ClientModel: "auto",
		System:      []ir.Part{{Kind: ir.PartText, Text: "你是助手"}, {Kind: ir.PartText, Text: "遵守规则"}},
		Messages: []ir.Message{
			{Role: ir.RoleUser, Parts: []ir.Part{{Kind: ir.PartText, Text: "你好"}}},
			{Role: ir.RoleAssistant, Parts: []ir.Part{
				{Kind: ir.PartThinking, Text: "历史思考要回传", Signature: "sig-from-anthropic"},
				{Kind: ir.PartToolUse, ToolCallID: "c1", ToolName: "read", Input: json.RawMessage(`{"p":"a"}`)},
			}},
			{Role: ir.RoleTool, Parts: []ir.Part{{Kind: ir.PartToolResult, ToolCallID: "c1", Output: json.RawMessage(`"内容"`)}}},
		},
		Tools:  []ir.Tool{{Name: "read", Description: "读文件", Parameters: json.RawMessage(`{"type":"object"}`)}},
		Params: ir.GenParams{Temperature: &temp, MaxOutputTokens: 64},
	}
}

func TestChatNonStream(t *testing.T) {
	var gotBody upstreamRequest
	var rawBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/chat/completions" {
			t.Errorf("请求路径 = %q", r.URL.Path)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer sk-test" {
			t.Errorf("Authorization = %q", got)
		}
		if got := r.Header.Get("X-GW-Model"); got != "" {
			t.Errorf("网关控制头不得转发上游，实际 %q", got)
		}
		data, _ := io.ReadAll(r.Body)
		rawBody = string(data)
		if err := json.Unmarshal(data, &gotBody); err != nil {
			t.Errorf("请求体不是合法 JSON: %v", err)
		}
		io.WriteString(w, `{
		  "choices":[{"message":{"role":"assistant","content":"你好呀","reasoning_content":"想一想",
		    "tool_calls":[{"id":"c2","type":"function","function":{"name":"read","arguments":"{\"p\":\"b\"}"}}]},
		    "finish_reason":"tool_calls"}],
		  "usage":{"prompt_tokens":100,"completion_tokens":20,"total_tokens":120,
		    "prompt_tokens_details":{"cached_tokens":40}}
		}`)
	}))
	defer srv.Close()

	reg := newTestRegistry(t, srv.URL)
	up := &Upstream{Provider: "deepseek", BaseURL: srv.URL, APIKey: "sk-test", Model: "deepseek-v4-pro"}
	resp, err := reg.Chat(context.Background(), up, sampleRequest())
	if err != nil {
		t.Fatalf("Chat() 报错: %v", err)
	}

	if gotBody.Model != "deepseek-v4-pro" || gotBody.Stream {
		t.Errorf("上游请求字段错误: model=%q stream=%v", gotBody.Model, gotBody.Stream)
	}
	if len(gotBody.Messages) != 5 {
		// 2 条 system + user + assistant + tool
		t.Fatalf("上游消息数 = %d，期望 5: %+v", len(gotBody.Messages), gotBody.Messages)
	}
	if gotBody.Messages[0].Role != "system" || gotBody.Messages[1].Role != "system" {
		t.Errorf("system 数组应逐项保留为独立消息: %+v", gotBody.Messages[:2])
	}
	assistant := gotBody.Messages[3]
	if assistant.Role != "assistant" || len(assistant.ToolCalls) != 1 {
		t.Errorf("assistant 转换错误: %+v", assistant)
	}
	// 思考文本必须回传为 reasoning_content：DeepSeek / MiniMax 的 thinking 模式
	// 在工具调用后要求上一轮 reasoning_content 原样回传，否则报 400。
	if assistant.ReasoningContent == nil || !strings.Contains(*assistant.ReasoningContent, "历史思考") {
		t.Errorf("assistant 的 reasoning_content 应含历史思考，实际 %v", assistant.ReasoningContent)
	}
	// 但 Anthropic 的 signature 不得转发：非 Anthropic 上游无法验证它。
	if strings.Contains(rawBody, "sig-from-anthropic") {
		t.Error("Anthropic thinking 的 signature 不得转发上游")
	}
	if tool := gotBody.Messages[4]; tool.Role != "tool" || tool.ToolCallID != "c1" || tool.Content != "内容" {
		t.Errorf("tool 消息转换错误: %+v", tool)
	}

	if resp.FinishReason != ir.FinishToolUse {
		t.Errorf("FinishReason = %q，期望 tool_use", resp.FinishReason)
	}
	if resp.Usage.CacheReadTokens != 40 || resp.Usage.InputTokens != 100 {
		t.Errorf("usage 映射错误: %+v", resp.Usage)
	}
	parts := resp.Messages[0].Parts
	if len(parts) != 3 || parts[0].Kind != ir.PartText || parts[1].Kind != ir.PartThinking || parts[2].Kind != ir.PartToolUse {
		t.Errorf("响应内容映射错误: %+v", parts)
	}
}

func TestChatStream(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var in upstreamRequest
		json.NewDecoder(r.Body).Decode(&in)
		if !in.Stream || in.StreamOptions == nil || !in.StreamOptions.IncludeUsage {
			t.Errorf("流式请求必须强制 include_usage: %+v", in.StreamOptions)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		flusher := w.(http.Flusher)
		lines := []string{
			`: ping`,
			"",
			`data: {"choices":[{"delta":{"reasoning_content":"想"},"finish_reason":null}]}`,
			"",
			`data: {"choices":[{"delta":{"content":"你"},"finish_reason":null}]}`,
			"",
			`data: {"choices":[{"delta":{"content":"好"},"finish_reason":"stop"}]}`,
			"",
			`data: {"choices":[],"usage":{"prompt_tokens":5,"completion_tokens":2,"total_tokens":7,"prompt_cache_hit_tokens":3}}`,
			"",
			`data: [DONE]`,
			"",
		}
		for _, line := range lines {
			fmt.Fprintln(w, line)
			flusher.Flush()
		}
	}))
	defer srv.Close()

	reg := newTestRegistry(t, srv.URL)
	up := &Upstream{Provider: "deepseek", BaseURL: srv.URL, APIKey: "sk-test", Model: "deepseek-v4-pro"}
	ch, err := reg.ChatStream(context.Background(), up, sampleRequest())
	if err != nil {
		t.Fatalf("ChatStream() 报错: %v", err)
	}

	var kinds []string
	var text string
	for ev := range ch {
		if ev.Kind == ir.EventError {
			t.Fatalf("流式错误: %v", ev.Err)
		}
		if ev.Kind == ir.EventUsage && ev.Usage.CacheReadTokens != 3 {
			t.Errorf("流式 usage 缓存命中映射错误: %+v", ev.Usage)
		}
		if ev.Kind == ir.EventTextDelta {
			text += ev.Text
		}
		kinds = append(kinds, ev.Kind)
	}

	want := []string{ir.EventStart, ir.EventPing, ir.EventThinkDelta, ir.EventTextDelta, ir.EventTextDelta, ir.EventUsage, ir.EventDone}
	if strings.Join(kinds, ",") != strings.Join(want, ",") {
		t.Errorf("事件序列 = %v，期望 %v", kinds, want)
	}
	if text != "你好" {
		t.Errorf("文本拼接 = %q", text)
	}
}

func TestUpstreamErrorClassification(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		io.WriteString(w, `{"error":"boom"}`)
	}))
	defer srv.Close()

	reg := newTestRegistry(t, srv.URL)
	up := &Upstream{Provider: "deepseek", BaseURL: srv.URL, APIKey: "sk-test", Model: "m"}
	_, err := reg.Chat(context.Background(), up, sampleRequest())
	if err == nil {
		t.Fatal("应返回上游错误")
	}
	if !IsRetryable(err) {
		t.Errorf("5xx 应可重试: %v", err)
	}

	quota := &UpstreamError{Status: 429, Body: []byte(`{"code":"insufficient_quota"}`)}
	if !IsQuotaExhausted(quota) {
		t.Error("额度耗尽类 429 应被识别")
	}
	limit := &UpstreamError{Status: 429, Body: []byte(`{"code":"rate_limit_exceeded"}`)}
	if IsQuotaExhausted(limit) {
		t.Error("普通限流 429 不应被识别为额度耗尽")
	}
	if !IsRetryable(limit) {
		t.Error("普通限流 429 应可重试")
	}
}

// TestMiniMaxQuotaExhaustedRecognized 验证 MiniMax 的 2056 额度耗尽能被识别。
//
// 实测响应体（2026-12-14 10:37 窗口见底时）：
//
//	{"type":"error","error":{"type":"rate_limit_error","message":"已达到 Token Plan 用量上限：请升级 Token Plan 套餐或购买积分补充用量。 (2056)","http_code":"429"}}
//
// 注意 error.type 也是 rate_limit_error，所以只能按文案判定；
// 按类型判会把普通限流也当成额度耗尽，把整个订阅冷却到窗口重置。
func TestMiniMaxQuotaExhaustedRecognized(t *testing.T) {
	body := `{"type":"error","error":{"type":"rate_limit_error",` +
		`"message":"已达到 Token Plan 用量上限：请升级 Token Plan 套餐或购买积分补充用量。 (2056)","http_code":"429"}}`
	err := &UpstreamError{Status: 429, Body: []byte(body)}
	if !IsQuotaExhausted(err) {
		t.Error("MiniMax 2056 应被识别为额度耗尽")
	}
	if !IsRetryable(err) {
		t.Error("额度耗尽类 429 仍应可重试到下一个厂商")
	}

	rate := &UpstreamError{Status: 429, Body: []byte(`{"error":{"type":"rate_limit_error","message":"请求过于频繁，请稍后重试"}}`)}
	if IsQuotaExhausted(rate) {
		t.Error("普通限流不应被识别为额度耗尽")
	}
}

func TestRegistryKeySelection(t *testing.T) {
	cfg := &config.Config{Providers: map[string]config.ProviderConfig{
		"minimax": {
			BaseURL:            "https://api.minimax.cn/v1",
			SubscriptionKeyEnv: "MM_SUB",
			PaygKeyEnv:         "MM_PAYG",
		},
	}}
	reg, _ := NewRegistry(cfg, func(k string) string {
		switch k {
		case "MM_SUB":
			return "sub-key"
		case "MM_PAYG":
			return "payg-key"
		}
		return ""
	})
	m := config.ModelConfig{ID: "MiniMax-M4", Provider: "minimax", Plan: "minimax_tokenplan_max"}

	up, err := reg.UpstreamFor(m, true)
	if err != nil || up.APIKey != "sub-key" {
		t.Fatalf("订阅模型应使用订阅 Key: %+v, %v", up, err)
	}
	up, err = reg.UpstreamFor(m, false)
	if err != nil || up.APIKey != "payg-key" {
		t.Fatalf("按量调用应使用按量 Key: %+v, %v", up, err)
	}

	// 订阅 Key 缺失时必须报错，不能悄悄用按量 Key 顶替。
	reg, _ = NewRegistry(cfg, func(k string) string {
		if k == "MM_PAYG" {
			return "payg-key"
		}
		return ""
	})
	if _, err := reg.UpstreamFor(m, true); err == nil {
		t.Error("订阅 Key 缺失时应报错")
	}
}

// 回归用例：带 tool_calls 的 assistant 消息必须显式给出 reasoning_content。
//
// 客户端拿不到思考文本时（thinking 被存成加密块，或回包里的 thinking 没有
// 可验证签名），历史里只剩下工具调用。上游在 thinking 模式下遇到字段缺失
// 会直接 400「The `reasoning_content` in the thinking mode must be passed
// back to the API」，把整个请求打成 502。实测空串可以通过，所以这里兜底给空串。
func TestChatAssistantWithToolCallsAlwaysSendsReasoning(t *testing.T) {
	var rawBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, _ := io.ReadAll(r.Body)
		rawBody = string(data)
		io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"好"},
		  "finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`)
	}))
	defer srv.Close()

	req := &ir.Request{
		Model: "auto",
		Messages: []ir.Message{
			{Role: ir.RoleUser, Parts: []ir.Part{{Kind: ir.PartText, Text: "查天气"}}},
			// 只有工具调用，没有 PartThinking：模拟客户端未回传思考。
			{Role: ir.RoleAssistant, Parts: []ir.Part{
				{Kind: ir.PartToolUse, ToolCallID: "c9", ToolName: "get_weather", Input: json.RawMessage(`{"city":"北京"}`)},
			}},
			{Role: ir.RoleTool, Parts: []ir.Part{{Kind: ir.PartToolResult, ToolCallID: "c9", Output: json.RawMessage(`"晴"`)}}},
		},
		Tools: []ir.Tool{{Name: "get_weather", Parameters: json.RawMessage(`{"type":"object"}`)}},
	}
	reg := newTestRegistry(t, srv.URL)
	up := &Upstream{Provider: "deepseek", BaseURL: srv.URL, APIKey: "sk-test", Model: "deepseek-flash"}
	if _, err := reg.Chat(context.Background(), up, req); err != nil {
		t.Fatalf("Chat() 报错: %v", err)
	}

	var body struct {
		Messages []map[string]any `json:"messages"`
	}
	if err := json.Unmarshal([]byte(rawBody), &body); err != nil {
		t.Fatalf("请求体不是合法 JSON: %v", err)
	}
	for _, m := range body.Messages {
		if m["role"] != "assistant" {
			continue
		}
		rc, ok := m["reasoning_content"]
		if !ok {
			t.Fatalf("带工具调用的 assistant 消息缺 reasoning_content 字段: %v", m)
		}
		if s, _ := rc.(string); s != "" {
			t.Errorf("没有思考文本时应给空串，实际 %q", s)
		}
	}
}

// providers.<name>.timeout 必须真正生效：上游收下请求却不回包时，
// 非流式调用要能按时放弃，而不是把并发槽和 goroutine 一直占着。
func TestChatHonorsProviderTimeout(t *testing.T) {
	block := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-block // 收到请求但一直不回包
	}))
	defer srv.Close()
	defer close(block)

	reg := newTestRegistry(t, srv.URL)
	up, err := reg.UpstreamFor(config.ModelConfig{ID: "m", Provider: "deepseek"}, true)
	if err != nil {
		t.Fatalf("UpstreamFor: %v", err)
	}
	up.Timeout = 100 * time.Millisecond

	start := time.Now()
	_, err = reg.Chat(context.Background(), up, sampleRequest())
	if err == nil {
		t.Fatal("上游不回包时应当超时失败")
	}
	if d := time.Since(start); d > 3*time.Second {
		t.Fatalf("超时未生效，耗时 %s", d)
	}
}

// 设了超时也不能误伤正常响应。
func TestChatNormalResponseWithTimeout(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"`))
		w.Write(bytes.Repeat([]byte("a"), 64<<10))
		w.Write([]byte(`"}}]}`))
	}))
	defer srv.Close()

	reg := newTestRegistry(t, srv.URL)
	up, err := reg.UpstreamFor(config.ModelConfig{ID: "m", Provider: "deepseek"}, true)
	if err != nil {
		t.Fatalf("UpstreamFor: %v", err)
	}
	up.Timeout = 5 * time.Second
	if _, err := reg.Chat(context.Background(), up, sampleRequest()); err != nil {
		t.Fatalf("64 KiB 响应不应被拒绝: %v", err)
	}
}

// 上游在 [DONE] 之前断开时，不能把截断的回复当成功返回。
func TestChatStreamTruncatedWithoutDone(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		// 只发一个增量就关连接，既没有 [DONE] 也没有 finish_reason。
		io.WriteString(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"半句\"}}]}\n\n")
	}))
	defer srv.Close()

	reg := newTestRegistry(t, srv.URL)
	up, err := reg.UpstreamFor(config.ModelConfig{ID: "m", Provider: "deepseek"}, true)
	if err != nil {
		t.Fatalf("UpstreamFor: %v", err)
	}
	ch, err := reg.ChatStream(context.Background(), up, sampleRequest())
	if err != nil {
		t.Fatalf("ChatStream: %v", err)
	}
	var sawErr bool
	for ev := range ch {
		if ev.Kind == ir.EventError && ev.Err != nil && strings.Contains(ev.Err.Error(), "截断") {
			sawErr = true
		}
		if ev.Kind == ir.EventDone {
			t.Fatal("截断的流不应发出 EventDone")
		}
	}
	if !sawErr {
		t.Error("应当收到「回复可能被截断」的错误事件")
	}
}

// 模型级思考开关（models[].thinking）决定上游请求里带不带 thinking 字段。
//
// 实测口径（MiniMax 的 DeepSeek-Flash，2026-12-18）：
//   - thinking.type 只认 enabled / disabled，其它值上游 400；
//   - MiniMax-M4 / M3.1-Flash 强制自适应思考，收到 disabled 直接 400，
//     所以没配 thinking 的模型绝不能收到这个字段；
//   - thinking=disabled 与 reasoning_effort=high 同时给出时上游以 thinking 为准。
func TestBuildRequestBodyThinking(t *testing.T) {
	cases := []struct {
		name       string
		mode       string
		params     ir.GenParams
		wantType   string // "" 表示不应出现 thinking 字段
		wantEffort string
	}{
		{name: "未配置不干预", mode: "", params: ir.GenParams{}, wantType: ""},
		{name: "未配置但客户端要求思考", mode: "", params: ir.GenParams{ThinkingType: "enabled", ThinkingBudget: 16384},
			wantType: "", wantEffort: "medium"},
		{name: "auto 客户端没要求", mode: "auto", params: ir.GenParams{}, wantType: "disabled"},
		{name: "auto 客户端显式关闭", mode: "auto", params: ir.GenParams{ThinkingType: "disabled"}, wantType: "disabled"},
		{name: "auto 客户端要求思考", mode: "auto", params: ir.GenParams{ThinkingType: "enabled", ThinkingBudget: 40000},
			wantType: "enabled", wantEffort: "high"},
		{name: "auto 客户端给 reasoning_effort", mode: "auto", params: ir.GenParams{ReasoningEffort: "low"},
			wantType: "enabled", wantEffort: "low"},
		{name: "强制关 客户端要求思考", mode: "disabled", params: ir.GenParams{ThinkingType: "enabled", ThinkingBudget: 40000},
			wantType: "disabled"},
		{name: "强制开 客户端没要求", mode: "enabled", params: ir.GenParams{}, wantType: "enabled"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			up := &Upstream{Model: "DeepSeek-Flash", Thinking: tc.mode}
			req := sampleRequest()
			req.Params = tc.params
			data, err := buildRequestBody(up, req, false)
			if err != nil {
				t.Fatalf("buildRequestBody() 报错: %v", err)
			}
			var got upstreamRequest
			if err := json.Unmarshal(data, &got); err != nil {
				t.Fatalf("请求体不是合法 JSON: %v", err)
			}
			gotType := ""
			if got.Thinking != nil {
				gotType = got.Thinking.Type
			}
			if gotType != tc.wantType {
				t.Errorf("thinking.type = %q，期望 %q", gotType, tc.wantType)
			}
			if got.ReasoningEffort != tc.wantEffort {
				t.Errorf("reasoning_effort = %q，期望 %q", got.ReasoningEffort, tc.wantEffort)
			}
			// 没配就不许出现这个字段：M4 / M3.1-Flash 收到 disabled 会 400。
			if tc.wantType == "" && strings.Contains(string(data), `"thinking"`) {
				t.Errorf("未配置 thinking 的模型不应带该字段: %s", data)
			}
		})
	}
}

// UpstreamFor 必须把模型配置里的 thinking 带到调用目标上。
func TestUpstreamForCarriesThinking(t *testing.T) {
	cfg := &config.Config{
		Providers: map[string]config.ProviderConfig{
			"minimax": {BaseURL: "https://api.minimax.cn/v1", APIKeyEnv: "MM_KEY"},
		},
		Models: []config.ModelConfig{
			{ID: "DeepSeek-Flash", Provider: "minimax", Thinking: config.ThinkingAuto},
			{ID: "MiniMax-M4", Provider: "minimax"},
		},
	}
	reg, _ := NewRegistry(cfg, func(k string) string {
		if k == "MM_KEY" {
			return "sk-test"
		}
		return ""
	})
	up, err := reg.UpstreamFor(cfg.Models[0], false)
	if err != nil {
		t.Fatalf("UpstreamFor() 报错: %v", err)
	}
	if up.Thinking != config.ThinkingAuto {
		t.Errorf("Thinking = %q，期望 %q", up.Thinking, config.ThinkingAuto)
	}
	up, err = reg.UpstreamFor(cfg.Models[1], false)
	if err != nil {
		t.Fatalf("UpstreamFor() 报错: %v", err)
	}
	if up.Thinking != "" {
		t.Errorf("未配置的模型 Thinking 应为空，实际 %q", up.Thinking)
	}
}

// 网关按任务复杂度定的强度要盖过客户端给的档位。
func TestBuildRequestBodyEffortOverride(t *testing.T) {
	up := &Upstream{Model: "DeepSeek-Flash", Thinking: "enabled", Effort: "low"}
	req := sampleRequest()
	req.Params = ir.GenParams{ReasoningEffort: "high"}
	data, err := buildRequestBody(up, req, false)
	if err != nil {
		t.Fatalf("buildRequestBody() 报错: %v", err)
	}
	var got upstreamRequest
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatalf("请求体不是合法 JSON: %v", err)
	}
	if got.ReasoningEffort != "low" {
		t.Errorf("reasoning_effort = %q，期望 %q", got.ReasoningEffort, "low")
	}
	if got.Thinking == nil || got.Thinking.Type != "enabled" {
		t.Errorf("thinking = %+v，期望 enabled", got.Thinking)
	}
}
