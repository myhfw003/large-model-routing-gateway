package server

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/myhfw003/large-model-routing-gateway/internal/config"
)

func responsesConfig(upstreamURL string) *config.Config {
	cfg := testConfig(upstreamURL)
	cfg.Protocols.Responses = config.ProtocolSwitch{Enabled: true}
	return cfg
}

func postResponses(t *testing.T, h http.Handler, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer sk-test")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestResponsesNonStream(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"OK"},"finish_reason":"stop"}],
		  "usage":{"prompt_tokens":9,"completion_tokens":2,"total_tokens":11,"prompt_cache_hit_tokens":4}}`)
	}))
	defer up.Close()

	srv, _, _ := newServer(t, responsesConfig(up.URL))
	rec := postResponses(t, srv.Handler(), `{"model":"gpt-5-codex","input":"只回复 OK","store":false}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d, body=%s", rec.Code, rec.Body.String())
	}
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if out["object"] != "response" || out["model"] != "gpt-5-codex" || out["status"] != "completed" {
		t.Errorf("响应字段错误: %v", out)
	}
	items := out["output"].([]any)
	if len(items) != 1 || items[0].(map[string]any)["type"] != "message" {
		t.Fatalf("output 错误: %v", items)
	}
	content := items[0].(map[string]any)["content"].([]any)[0].(map[string]any)
	if content["type"] != "output_text" || content["text"] != "OK" {
		t.Errorf("output_text 错误: %v", content)
	}
	usage := out["usage"].(map[string]any)
	details := usage["input_tokens_details"].(map[string]any)
	if details["cached_tokens"].(float64) != 4 {
		t.Errorf("usage 映射错误: %v", usage)
	}
	if rec.Header().Get("X-GW-Decision") == "" {
		t.Error("缺少 X-GW-Decision")
	}
	if !strings.HasPrefix(out["id"].(string), "resp_") {
		t.Errorf("响应 id = %v", out["id"])
	}
}

func TestResponsesPreviousResponseID(t *testing.T) {
	var mu sync.Mutex
	var bodies []string
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodies = append(bodies, string(data))
		mu.Unlock()
		io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"OK"},"finish_reason":"stop"}],
		  "usage":{"prompt_tokens":5,"completion_tokens":1,"total_tokens":6}}`)
	}))
	defer up.Close()

	srv, _, _ := newServer(t, responsesConfig(up.URL))
	h := srv.Handler()

	first := postResponses(t, h, `{"model":"gpt-5-codex","input":"第一轮问题"}`)
	if first.Code != http.StatusOK {
		t.Fatalf("第一轮状态码 = %d, body=%s", first.Code, first.Body.String())
	}
	var firstOut struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(first.Body.Bytes(), &firstOut)
	if firstOut.ID == "" {
		t.Fatal("第一轮没有返回 response id")
	}

	secondBody := fmt.Sprintf(`{"model":"gpt-5-codex","previous_response_id":%q,"input":"第二轮问题"}`, firstOut.ID)
	second := postResponses(t, h, secondBody)
	if second.Code != http.StatusOK {
		t.Fatalf("第二轮状态码 = %d, body=%s", second.Code, second.Body.String())
	}

	mu.Lock()
	defer mu.Unlock()
	if len(bodies) != 2 {
		t.Fatalf("上游调用次数 = %d", len(bodies))
	}
	if !strings.Contains(bodies[1], "第一轮问题") || !strings.Contains(bodies[1], "第二轮问题") || !strings.Contains(bodies[1], "OK") {
		t.Errorf("第二轮应带上展开历史，实际上游请求: %s", bodies[1])
	}
	if strings.Index(bodies[1], "第一轮问题") > strings.Index(bodies[1], "第二轮问题") {
		t.Error("历史顺序错误")
	}
}

func TestResponsesMissingPreviousID(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("缺少会话时不应调用上游")
	}))
	defer up.Close()

	srv, _, _ := newServer(t, responsesConfig(up.URL))
	rec := postResponses(t, srv.Handler(), `{"model":"gpt-5-codex","previous_response_id":"resp_nope","input":"hi"}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("状态码 = %d，期望 400", rec.Code)
	}
	var out struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	if out.Error.Code != "previous_response_not_found" {
		t.Errorf("错误码 = %q", out.Error.Code)
	}
}

func TestResponsesStream(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		f := w.(http.Flusher)
		for _, line := range []string{
			`data: {"choices":[{"delta":{"content":"你"},"finish_reason":null}]}`,
			"",
			`data: {"choices":[{"delta":{"content":"好"},"finish_reason":"stop"}]}`,
			"",
			`data: {"choices":[],"usage":{"prompt_tokens":4,"completion_tokens":2,"total_tokens":6}}`,
			"",
			`data: [DONE]`,
			"",
		} {
			fmt.Fprintln(w, line)
			f.Flush()
		}
	}))
	defer up.Close()

	srv, _, _ := newServer(t, responsesConfig(up.URL))
	rec := postResponses(t, srv.Handler(), `{"model":"gpt-5-codex","stream":true,"input":"你好","store":false}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d, body=%s", rec.Code, rec.Body.String())
	}
	out := rec.Body.String()
	for _, want := range []string{
		"event: response.created",
		"event: response.in_progress",
		"event: response.output_item.added",
		"event: response.content_part.added",
		"event: response.output_text.delta",
		"event: response.output_text.done",
		"event: response.output_item.done",
		"event: response.completed",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("SSE 缺少 %q\n输出:\n%s", want, out)
		}
	}
}

func TestResponsesCustomTool(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":null,
		  "tool_calls":[{"id":"call_1","type":"function","function":{"name":"apply_patch","arguments":"{\"input\":\"*** Begin Patch\"}"}}]},
		  "finish_reason":"tool_calls"}],
		  "usage":{"prompt_tokens":5,"completion_tokens":3,"total_tokens":8}}`)
	}))
	defer up.Close()

	srv, _, _ := newServer(t, responsesConfig(up.URL))
	body := `{"model":"gpt-5-codex","stream":false,
	  "input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"改一下"}]}],
	  "tools":[{"type":"custom","name":"apply_patch","description":"打补丁"}]}`
	rec := postResponses(t, srv.Handler(), body)
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d, body=%s", rec.Code, rec.Body.String())
	}
	var out struct {
		Output []map[string]any `json:"output"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if len(out.Output) != 1 {
		t.Fatalf("output 项数 = %d", len(out.Output))
	}
	item := out.Output[0]
	if item["type"] != "custom_tool_call" || item["input"] != "*** Begin Patch" || item["call_id"] != "call_1" {
		t.Errorf("custom tool 输出错误: %v", item)
	}
}
