package server

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/myhfw003/large-model-routing-gateway/internal/config"
)

func messagesConfig(upstreamURL string) *config.Config {
	cfg := testConfig(upstreamURL)
	cfg.Protocols.AnthropicMessages = config.MessagesSwitch{Enabled: true, Version: "2023-06-01"}
	return cfg
}

func postMessages(t *testing.T, h http.Handler, body string, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-api-key", "sk-test")
	req.Header.Set("anthropic-version", "2023-06-01")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestMessagesNonStream(t *testing.T) {
	var upstreamRoles []string
	var rawBody string
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, _ := io.ReadAll(r.Body)
		rawBody = string(data)
		var in struct {
			Messages []struct {
				Role    string          `json:"role"`
				Content json.RawMessage `json:"content"`
			} `json:"messages"`
		}
		_ = json.Unmarshal(data, &in)
		for _, m := range in.Messages {
			upstreamRoles = append(upstreamRoles, m.Role)
		}
		io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"OK"},"finish_reason":"stop"}],
		  "usage":{"prompt_tokens":20,"completion_tokens":3,"total_tokens":23,"prompt_cache_hit_tokens":5}}`)
	}))
	defer up.Close()

	srv, _, _ := newServer(t, messagesConfig(up.URL))
	body := `{
	  "model":"claude-sonnet-4-6","max_tokens":64,
	  "system":"你是助手",
	  "messages":[
	    {"role":"user","content":"你好"},
	    {"role":"system","content":"提醒：注意安全"},
	    {"role":"assistant","content":[{"type":"tool_use","id":"toolu_1","name":"Read","input":{"path":"a.txt"}}]},
	    {"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":"文件内容"}]}
	  ],
	  "tools":[{"name":"Read","description":"读文件","input_schema":{"type":"object"}}]
	}`
	rec := postMessages(t, srv.Handler(), body, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d, body=%s", rec.Code, rec.Body.String())
	}

	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("响应不是 JSON: %v", err)
	}
	if out["type"] != "message" || out["role"] != "assistant" {
		t.Errorf("响应结构错误: %v", out)
	}
	if out["model"] != "claude-sonnet-4-6" {
		t.Errorf("model 应回写客户端原名，实际 %v", out["model"])
	}
	if out["stop_reason"] != "end_turn" {
		t.Errorf("stop_reason = %v，期望 end_turn", out["stop_reason"])
	}
	usage := out["usage"].(map[string]any)
	if usage["input_tokens"].(float64) != 15 || usage["cache_read_input_tokens"].(float64) != 5 {
		t.Errorf("usage 映射错误: %v", usage)
	}
	if rec.Header().Get("X-GW-Decision") == "" {
		t.Error("缺少 X-GW-Decision")
	}

	// 中段 system 必须转为 user 前缀；tool_result 转为 tool 消息。
	if got := strings.Join(upstreamRoles, ","); got != "system,user,user,assistant,tool" {
		t.Errorf("上游消息角色 = %s", got)
	}
	if strings.Contains(rawBody, `"role":"system","content":"提醒`) {
		t.Error("中段 system 不得原样作为 system 发给上游")
	}
	if !strings.Contains(rawBody, "文件内容") {
		t.Error("tool_result 内容未转发上游")
	}
}

func TestMessagesStreamSequence(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		f := w.(http.Flusher)
		for _, line := range []string{
			`: keep-alive`,
			"",
			`data: {"choices":[{"delta":{"content":"你"},"finish_reason":null}]}`,
			"",
			`data: {"choices":[{"delta":{"content":"好"},"finish_reason":"stop"}]}`,
			"",
			`data: {"choices":[],"usage":{"prompt_tokens":6,"completion_tokens":2,"total_tokens":8}}`,
			"",
			`data: [DONE]`,
			"",
		} {
			fmt.Fprintln(w, line)
			f.Flush()
		}
	}))
	defer up.Close()

	srv, _, _ := newServer(t, messagesConfig(up.URL))
	body := `{"model":"claude-sonnet-4-6","max_tokens":64,"stream":true,
	  "messages":[{"role":"user","content":"你好"}]}`
	rec := postMessages(t, srv.Handler(), body, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d, body=%s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "text/event-stream") {
		t.Errorf("Content-Type = %q", ct)
	}
	out := rec.Body.String()
	for _, want := range []string{
		"event: message_start",
		"event: ping",
		"event: content_block_start",
		`"type":"text_delta"`,
		"event: content_block_stop",
		"event: message_delta",
		`"stop_reason":"end_turn"`,
		"event: message_stop",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("SSE 缺少 %q\n输出:\n%s", want, out)
		}
	}
	if strings.Contains(out, "data: [DONE]") {
		t.Error("Anthropic SSE 不应出现 [DONE]")
	}
	if !strings.HasPrefix(out, "event: message_start") {
		t.Error("必须以 message_start 开始")
	}
}

func TestMessagesVersionRequired(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("版本校验失败时不应调用上游")
	}))
	defer up.Close()

	srv, _, _ := newServer(t, messagesConfig(up.URL))
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(
		`{"model":"auto","max_tokens":8,"messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("x-api-key", "sk-test")
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("状态码 = %d，期望 400", rec.Code)
	}
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	errObj, ok := out["error"].(map[string]any)
	if !ok || errObj["type"] != "invalid_request_error" {
		t.Errorf("Anthropic 错误体形状错误: %v", out)
	}
}

func TestMessagesAuthErrorShape(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer up.Close()

	srv, _, _ := newServer(t, messagesConfig(up.URL))
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{}`))
	req.Header.Set("anthropic-version", "2023-06-01")
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("状态码 = %d，期望 401", rec.Code)
	}
	var out struct {
		Type  string `json:"type"`
		Error struct {
			Type string `json:"type"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if out.Type != "error" || out.Error.Type != "authentication_error" {
		t.Errorf("认证错误体形状错误: %s", rec.Body.String())
	}
}

func TestMessagesCountTokens(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("count_tokens 不应调用上游")
	}))
	defer up.Close()

	srv, _, _ := newServer(t, messagesConfig(up.URL))
	body := `{"model":"claude-sonnet-4-6","system":"你是助手",
	  "messages":[{"role":"user","content":"请解释这段代码的作用"}],
	  "tools":[{"name":"Read","description":"读文件","input_schema":{"type":"object"}}]}`
	req := httptest.NewRequest(http.MethodPost, "/v1/messages/count_tokens", strings.NewReader(body))
	req.Header.Set("x-api-key", "sk-test")
	req.Header.Set("anthropic-version", "2023-06-01")
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d, body=%s", rec.Code, rec.Body.String())
	}
	var out struct {
		InputTokens int `json:"input_tokens"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if out.InputTokens <= 0 {
		t.Errorf("input_tokens = %d，应为正数", out.InputTokens)
	}
}

func TestMessagesCacheControlAndThinkingNotForwarded(t *testing.T) {
	var rawBody string
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, _ := io.ReadAll(r.Body)
		rawBody = string(data)
		io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"OK"},"finish_reason":"stop"}],
		  "usage":{"prompt_tokens":10,"completion_tokens":1,"total_tokens":11}}`)
	}))
	defer up.Close()

	srv, _, _ := newServer(t, messagesConfig(up.URL))
	body := `{
	  "model":"claude-sonnet-4-6","max_tokens":64,
	  "thinking":{"type":"adaptive"},
	  "output_config":{"effort":"high"},
	  "system":[{"type":"text","text":"规则","cache_control":{"type":"ephemeral"}}],
	  "messages":[
	    {"role":"assistant","content":[{"type":"thinking","thinking":"历史思考","signature":"sig"},{"type":"text","text":"前文"}]},
	    {"role":"user","content":[{"type":"text","text":"继续","cache_control":{"type":"ephemeral"}}]}
	  ]
	}`
	rec := postMessages(t, srv.Handler(), body, map[string]string{"anthropic-beta": "claude-code-20250219"})
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d, body=%s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rawBody, "cache_control") {
		t.Error("cache_control 不得转发上游")
	}
	// 思考文本必须回传为 reasoning_content：DeepSeek / MiniMax 的 thinking 模式
	// 在工具调用后要求上一轮 reasoning_content 原样回传，否则报 400。
	if !strings.Contains(rawBody, "reasoning_content") || !strings.Contains(rawBody, "历史思考") {
		t.Errorf("历史 thinking 应回传为 reasoning_content: %s", rawBody)
	}
	// 但 signature 不得转发：非 Anthropic 上游无法验证它。
	if strings.Contains(rawBody, "signature") {
		t.Error("thinking 的 signature 不得转发上游")
	}
	if !strings.Contains(rawBody, `"reasoning_effort":"high"`) {
		t.Errorf("output_config.effort 应映射为 reasoning_effort: %s", rawBody)
	}
}
