package server

import (
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/myhfw003/large-model-routing-gateway/internal/config"
)

// 稳定前缀 golden 用例（DESIGN §7 / §15）：
// 断言上游收到的 messages 与工具定义和客户端发出的顺序、内容逐字一致——
// 无重排、无注入、无 system 合并；下一轮的上游请求必须以上一轮的上游请求为前缀。

type upstreamMsg struct {
	Role       string          `json:"role"`
	Content    json.RawMessage `json:"content"`
	Name       string          `json:"name,omitempty"`
	ToolCallID string          `json:"tool_call_id,omitempty"`
	ToolCalls  []struct {
		ID       string `json:"id"`
		Type     string `json:"type"`
		Function struct {
			Name      string `json:"name"`
			Arguments string `json:"arguments"`
		} `json:"function"`
	} `json:"tool_calls,omitempty"`
}

type upstreamBody struct {
	Model    string        `json:"model"`
	Messages []upstreamMsg `json:"messages"`
	Tools    []struct {
		Type     string `json:"type"`
		Function struct {
			Name        string          `json:"name"`
			Description string          `json:"description"`
			Parameters  json.RawMessage `json:"parameters"`
		} `json:"function"`
	} `json:"tools"`
}

// contentText 把上游的 content（字符串或数组）取成纯文本。
func contentText(t *testing.T, raw json.RawMessage) string {
	t.Helper()
	if len(raw) == 0 {
		return ""
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return s
	}
	var parts []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if err := json.Unmarshal(raw, &parts); err != nil {
		t.Fatalf("content 既不是字符串也不是数组: %s", raw)
	}
	var b strings.Builder
	for _, p := range parts {
		if p.Type == "text" {
			b.WriteString(p.Text)
		}
	}
	return b.String()
}

// capturingUpstream 记录每次收到的上游请求体。
type capturingUpstream struct {
	mu     sync.Mutex
	bodies []upstreamBody
	raw    []string
	server *httptest.Server
}

func newCapturingUpstream(t *testing.T) *capturingUpstream {
	u := &capturingUpstream{}
	u.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, _ := io.ReadAll(r.Body)
		var body upstreamBody
		_ = json.Unmarshal(data, &body)
		u.mu.Lock()
		u.bodies = append(u.bodies, body)
		u.raw = append(u.raw, string(data))
		u.mu.Unlock()
		io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"OK"},"finish_reason":"stop"}],
		  "usage":{"prompt_tokens":8,"completion_tokens":2,"total_tokens":10}}`)
	}))
	t.Cleanup(u.server.Close)
	return u
}

func (u *capturingUpstream) last(t *testing.T) upstreamBody {
	t.Helper()
	u.mu.Lock()
	defer u.mu.Unlock()
	if len(u.bodies) == 0 {
		t.Fatal("上游没有收到请求")
	}
	return u.bodies[len(u.bodies)-1]
}

func (u *capturingUpstream) count() int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return len(u.bodies)
}

// wantMsg 是对一条上游消息的期望。
type wantMsg struct {
	role       string
	text       string
	toolCallID string
	toolName   string
}

func assertMessages(t *testing.T, got []upstreamMsg, want []wantMsg) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("上游消息数 = %d，期望 %d\ngot=%s", len(got), len(want), mustJSON(got))
	}
	for i, w := range want {
		g := got[i]
		if g.Role != w.role {
			t.Errorf("消息[%d] role = %q，期望 %q", i, g.Role, w.role)
		}
		if text := contentText(t, g.Content); text != w.text {
			t.Errorf("消息[%d] content = %q，期望 %q", i, text, w.text)
		}
		if g.ToolCallID != w.toolCallID {
			t.Errorf("消息[%d] tool_call_id = %q，期望 %q", i, g.ToolCallID, w.toolCallID)
		}
		if w.toolName == "" {
			if len(g.ToolCalls) != 0 {
				t.Errorf("消息[%d] 不应有 tool_calls: %s", i, mustJSON(g.ToolCalls))
			}
			continue
		}
		if len(g.ToolCalls) != 1 || g.ToolCalls[0].Function.Name != w.toolName {
			t.Errorf("消息[%d] tool_calls = %s，期望单个 %s", i, mustJSON(g.ToolCalls), w.toolName)
		}
	}
}

func assertTools(t *testing.T, got []struct {
	Type     string `json:"type"`
	Function struct {
		Name        string          `json:"name"`
		Description string          `json:"description"`
		Parameters  json.RawMessage `json:"parameters"`
	} `json:"function"`
}, wantNames []string) {
	t.Helper()
	if len(got) != len(wantNames) {
		t.Fatalf("上游工具数 = %d，期望 %d", len(got), len(wantNames))
	}
	for i, name := range wantNames {
		if got[i].Type != "function" || got[i].Function.Name != name {
			t.Errorf("工具[%d] = %s/%s，期望 function/%s", i, got[i].Type, got[i].Function.Name, name)
		}
	}
}

func mustJSON(v any) string {
	data, _ := json.Marshal(v)
	return string(data)
}

func chatPrefixConfig(upstreamURL string) *config.Config {
	return testConfig(upstreamURL)
}

func TestPrefixGoldenChat(t *testing.T) {
	up := newCapturingUpstream(t)
	srv, _, _ := newServer(t, chatPrefixConfig(up.server.URL))

	turn1 := `{"model":"auto","messages":[
	  {"role":"system","content":"系统提示 A"},
	  {"role":"system","content":"系统提示 B"},
	  {"role":"user","content":"第一轮问题"},
	  {"role":"assistant","content":"第一轮回答"},
	  {"role":"user","content":"第二轮问题"}],
	  "tools":[
	    {"type":"function","function":{"name":"read","description":"读文件","parameters":{"type":"object","properties":{"path":{"type":"string"}}}}},
	    {"type":"function","function":{"name":"write","description":"写文件","parameters":{"type":"object"}}}]}`
	if rec := postChat(t, srv.Handler(), turn1, "sk-test", nil); rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d，body=%s", rec.Code, rec.Body.String())
	}

	first := up.last(t)
	want := []wantMsg{
		{role: "system", text: "系统提示 A"},
		{role: "system", text: "系统提示 B"},
		{role: "user", text: "第一轮问题"},
		{role: "assistant", text: "第一轮回答"},
		{role: "user", text: "第二轮问题"},
	}
	assertMessages(t, first.Messages, want)
	assertTools(t, first.Tools, []string{"read", "write"})
	// 工具参数逐字透传，不做规范化重排（重排会改变上游看到的字节）。
	if got := string(first.Tools[0].Function.Parameters); got != `{"type":"object","properties":{"path":{"type":"string"}}}` {
		t.Errorf("工具参数被改写: %s", got)
	}

	// 第二轮：客户端带上完整历史再追加一轮，上游请求必须以上一轮为前缀。
	turn2 := `{"model":"auto","messages":[
	  {"role":"system","content":"系统提示 A"},
	  {"role":"system","content":"系统提示 B"},
	  {"role":"user","content":"第一轮问题"},
	  {"role":"assistant","content":"第一轮回答"},
	  {"role":"user","content":"第二轮问题"},
	  {"role":"assistant","content":"第二轮回答"},
	  {"role":"user","content":"第三轮问题"}],
	  "tools":[
	    {"type":"function","function":{"name":"read","description":"读文件","parameters":{"type":"object","properties":{"path":{"type":"string"}}}}},
	    {"type":"function","function":{"name":"write","description":"写文件","parameters":{"type":"object"}}}]}`
	if rec := postChat(t, srv.Handler(), turn2, "sk-test", nil); rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d，body=%s", rec.Code, rec.Body.String())
	}
	second := up.last(t)
	want = append(want,
		wantMsg{role: "assistant", text: "第二轮回答"},
		wantMsg{role: "user", text: "第三轮问题"})
	assertMessages(t, second.Messages, want)
	if mustJSON(second.Messages[:len(first.Messages)]) != mustJSON(first.Messages) {
		t.Errorf("第二轮的上游前缀与第一轮不一致:\n第一轮=%s\n第二轮前缀=%s",
			mustJSON(first.Messages), mustJSON(second.Messages[:len(first.Messages)]))
	}
}

func TestPrefixGoldenMessages(t *testing.T) {
	up := newCapturingUpstream(t)
	cfg := testConfig(up.server.URL)
	cfg.Protocols.AnthropicMessages = config.MessagesSwitch{Enabled: true, Version: "2023-06-01"}
	srv, _, _ := newServer(t, cfg)

	post := func(body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("x-api-key", "sk-test")
		req.Header.Set("anthropic-version", "2023-06-01")
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		return rec
	}

	turn1 := `{"model":"auto","max_tokens":128,
	  "system":[{"type":"text","text":"系统提示 A","cache_control":{"type":"ephemeral"}},{"type":"text","text":"系统提示 B"}],
	  "tools":[{"name":"read","description":"读文件","input_schema":{"type":"object","properties":{"path":{"type":"string"}}}},
	           {"name":"write","description":"写文件","input_schema":{"type":"object"}}],
	  "messages":[
	    {"role":"user","content":[{"type":"text","text":"第一轮问题"}]},
	    {"role":"assistant","content":[
	      {"type":"thinking","thinking":"内部思考","signature":"sig"},
	      {"type":"text","text":"我先读文件"},
	      {"type":"tool_use","id":"call_1","name":"read","input":{"path":"a.go"}}]},
	    {"role":"user","content":[
	      {"type":"tool_result","tool_use_id":"call_1","content":"文件内容"},
	      {"type":"text","text":"继续"}]}]}`
	if rec := post(turn1); rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d，body=%s", rec.Code, rec.Body.String())
	}

	first := up.last(t)
	// system 数组逐项保留；thinking 转为 reasoning_content；
	// tool_result 转为 tool 消息；顺序不变。
	want := []wantMsg{
		{role: "system", text: "系统提示 A"},
		{role: "system", text: "系统提示 B"},
		{role: "user", text: "第一轮问题"},
		{role: "assistant", text: "我先读文件", toolName: "read"},
		{role: "tool", text: "文件内容", toolCallID: "call_1"},
		{role: "user", text: "继续"},
	}
	assertMessages(t, first.Messages, want)
	assertTools(t, first.Tools, []string{"read", "write"})
	raw := up.raw[len(up.raw)-1]
	// 思考文本作为 reasoning_content 转发上游（thinking 模式要求回传）。
	if !strings.Contains(raw, "reasoning_content") || !strings.Contains(raw, "内部思考") {
		t.Error("thinking 应回传为 reasoning_content")
	}
	// signature 与 cache_control 不转发。
	if strings.Contains(raw, `"signature"`) || strings.Contains(raw, "cache_control") {
		t.Error("signature 与 cache_control 不应转发上游")
	}

	turn2 := `{"model":"auto","max_tokens":128,
	  "system":[{"type":"text","text":"系统提示 A","cache_control":{"type":"ephemeral"}},{"type":"text","text":"系统提示 B"}],
	  "tools":[{"name":"read","description":"读文件","input_schema":{"type":"object","properties":{"path":{"type":"string"}}}},
	           {"name":"write","description":"写文件","input_schema":{"type":"object"}}],
	  "messages":[
	    {"role":"user","content":[{"type":"text","text":"第一轮问题"}]},
	    {"role":"assistant","content":[
	      {"type":"thinking","thinking":"内部思考","signature":"sig"},
	      {"type":"text","text":"我先读文件"},
	      {"type":"tool_use","id":"call_1","name":"read","input":{"path":"a.go"}}]},
	    {"role":"user","content":[
	      {"type":"tool_result","tool_use_id":"call_1","content":"文件内容"},
	      {"type":"text","text":"继续"}]},
	    {"role":"assistant","content":[{"type":"text","text":"读完了"}]},
	    {"role":"user","content":[{"type":"text","text":"下一步"}]}]}`
	if rec := post(turn2); rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d，body=%s", rec.Code, rec.Body.String())
	}
	second := up.last(t)
	assertMessages(t, second.Messages, append(want,
		wantMsg{role: "assistant", text: "读完了"},
		wantMsg{role: "user", text: "下一步"}))
	if mustJSON(second.Messages[:len(first.Messages)]) != mustJSON(first.Messages) {
		t.Errorf("第二轮的上游前缀与第一轮不一致:\n第一轮=%s\n第二轮前缀=%s",
			mustJSON(first.Messages), mustJSON(second.Messages[:len(first.Messages)]))
	}
}

func TestPrefixGoldenResponses(t *testing.T) {
	up := newCapturingUpstream(t)
	srv, _, _ := newServer(t, responsesConfig(up.server.URL))

	post := func(body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer sk-test")
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		return rec
	}

	turn1 := `{"model":"gpt-5-codex","store":false,"instructions":"系统提示",
	  "input":[
	    {"type":"message","role":"user","content":[{"type":"input_text","text":"第一轮问题"}]},
	    {"type":"message","role":"assistant","content":[{"type":"output_text","text":"第一轮回答"}]},
	    {"type":"message","role":"user","content":[{"type":"input_text","text":"第二轮问题"}]}],
	  "tools":[{"type":"function","name":"read","description":"读文件","parameters":{"type":"object"}},
	           {"type":"function","name":"write","description":"写文件","parameters":{"type":"object"}}]}`
	if rec := post(turn1); rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d，body=%s", rec.Code, rec.Body.String())
	}
	first := up.last(t)
	want := []wantMsg{
		{role: "system", text: "系统提示"},
		{role: "user", text: "第一轮问题"},
		{role: "assistant", text: "第一轮回答"},
		{role: "user", text: "第二轮问题"},
	}
	assertMessages(t, first.Messages, want)
	assertTools(t, first.Tools, []string{"read", "write"})

	turn2 := `{"model":"gpt-5-codex","store":false,"instructions":"系统提示",
	  "input":[
	    {"type":"message","role":"user","content":[{"type":"input_text","text":"第一轮问题"}]},
	    {"type":"message","role":"assistant","content":[{"type":"output_text","text":"第一轮回答"}]},
	    {"type":"message","role":"user","content":[{"type":"input_text","text":"第二轮问题"}]},
	    {"type":"message","role":"assistant","content":[{"type":"output_text","text":"第二轮回答"}]},
	    {"type":"message","role":"user","content":[{"type":"input_text","text":"第三轮问题"}]}],
	  "tools":[{"type":"function","name":"read","description":"读文件","parameters":{"type":"object"}},
	           {"type":"function","name":"write","description":"写文件","parameters":{"type":"object"}}]}`
	if rec := post(turn2); rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d，body=%s", rec.Code, rec.Body.String())
	}
	second := up.last(t)
	assertMessages(t, second.Messages, append(want,
		wantMsg{role: "assistant", text: "第二轮回答"},
		wantMsg{role: "user", text: "第三轮问题"}))
	if mustJSON(second.Messages[:len(first.Messages)]) != mustJSON(first.Messages) {
		t.Errorf("第二轮的上游前缀与第一轮不一致:\n第一轮=%s\n第二轮前缀=%s",
			mustJSON(first.Messages), mustJSON(second.Messages[:len(first.Messages)]))
	}
}

// decisionPrefix 从 X-GW-Decision 响应头取出前缀校验结论。
func decisionPrefix(t *testing.T, rec *httptest.ResponseRecorder) (state, reason string) {
	t.Helper()
	raw, err := base64.StdEncoding.DecodeString(rec.Header().Get("X-GW-Decision"))
	if err != nil {
		t.Fatalf("X-GW-Decision: %v", err)
	}
	var d struct {
		PrefixState string `json:"prefix_state"`
		PrefixBreak string `json:"prefix_break"`
	}
	if err := json.Unmarshal(raw, &d); err != nil {
		t.Fatalf("X-GW-Decision 不是 JSON: %v", err)
	}
	return d.PrefixState, d.PrefixBreak
}

func TestPrefixStateInDecision(t *testing.T) {
	up := newCapturingUpstream(t)
	srv, _, _ := newServer(t, chatPrefixConfig(up.server.URL))

	send := func(system, user string) *httptest.ResponseRecorder {
		body := `{"model":"auto","messages":[{"role":"system","content":"` + system +
			`"},{"role":"user","content":"` + user + `"}]}`
		rec := postChat(t, srv.Handler(), body, "sk-test", nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("状态码 = %d，body=%s", rec.Code, rec.Body.String())
		}
		return rec
	}

	if state, _ := decisionPrefix(t, send("系统提示", "第一轮问题")); state != "first" {
		t.Errorf("首轮 prefix_state = %q，期望 first", state)
	}
	if state, _ := decisionPrefix(t, send("系统提示", "第一轮问题")); state != "stable" {
		t.Errorf("重发 prefix_state = %q，期望 stable", state)
	}
	if state, reason := decisionPrefix(t, send("改过的系统提示", "第一轮问题")); state != "changed" || reason != "system" {
		t.Errorf("system 变化后 = %q/%q，期望 changed/system", state, reason)
	}
	if state, reason := decisionPrefix(t, send("改过的系统提示", "第一轮问题")); state != "stable" || reason != "" {
		t.Errorf("变化后重发 = %q/%q，期望 stable", state, reason)
	}
	if up.count() != 4 {
		t.Errorf("上游调用数 = %d，期望 4", up.count())
	}
}

func TestPrefixStateTrimmed(t *testing.T) {
	up := newCapturingUpstream(t)
	cfg := testConfig(up.server.URL)
	for i := range cfg.Models {
		cfg.Models[i].ContextLimit = 2000
	}
	srv, _, _ := newServer(t, cfg)

	body := `{"model":"auto","messages":[
	  {"role":"user","content":"` + strings.Repeat("很长的第一轮问题", 300) + `"},
	  {"role":"assistant","content":"第一轮回答"},
	  {"role":"user","content":"第二轮问题"}]}`
	rec := postChat(t, srv.Handler(), body, "sk-test", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d，body=%s", rec.Code, rec.Body.String())
	}
	if state, reason := decisionPrefix(t, rec); state != "changed" || reason != "trimmed" {
		t.Errorf("裁剪后 = %q/%q，期望 changed/trimmed", state, reason)
	}
}
