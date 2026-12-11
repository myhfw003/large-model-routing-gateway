package chat

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/myhfw003/large-model-routing-gateway/internal/protocol/ir"
)

func TestDecodeRequest(t *testing.T) {
	body := `{
	  "model": "auto",
	  "stream": true,
	  "temperature": 0.2,
	  "top_p": 0.9,
	  "max_tokens": 128,
	  "stop": ["END"],
	  "reasoning_effort": "high",
	  "response_format": {"type": "json_object"},
	  "messages": [
	    {"role": "system", "content": "你是助手"},
	    {"role": "user", "content": [
	      {"type": "text", "text": "看图"},
	      {"type": "image_url", "image_url": {"url": "data:image/png;base64,aGVsbG8="}}
	    ]},
	    {"role": "assistant", "content": null, "tool_calls": [
	      {"id": "call_1", "type": "function", "function": {"name": "read", "arguments": "{\"path\":\"a.txt\"}"}}
	    ]},
	    {"role": "tool", "tool_call_id": "call_1", "content": "文件内容"}
	  ],
	  "tools": [{"type": "function", "function": {
	    "name": "read", "description": "读文件",
	    "parameters": {"type": "object", "properties": {"path": {"type": "string"}}}
	  }}]
	}`

	req, err := Decode([]byte(body))
	if err != nil {
		t.Fatalf("Decode() 报错: %v", err)
	}
	if req.Protocol != "chat" || req.ClientModel != "auto" || !req.Stream {
		t.Errorf("基础字段错误: %+v", req)
	}
	if len(req.System) != 1 || req.System[0].Text != "你是助手" {
		t.Errorf("system 解析错误: %+v", req.System)
	}
	if len(req.Messages) != 3 {
		t.Fatalf("消息数 = %d，期望 3", len(req.Messages))
	}
	user := req.Messages[0]
	if len(user.Parts) != 2 || user.Parts[1].Kind != ir.PartImage {
		t.Fatalf("用户消息内容解析错误: %+v", user.Parts)
	}
	if user.Parts[1].MediaType != "image/png" || string(user.Parts[1].Data) != "hello" {
		t.Errorf("data URL 解码错误: media=%q data=%q", user.Parts[1].MediaType, user.Parts[1].Data)
	}
	assistant := req.Messages[1]
	if len(assistant.Parts) != 1 || assistant.Parts[0].Kind != ir.PartToolUse {
		t.Fatalf("assistant tool_calls 解析错误: %+v", assistant.Parts)
	}
	if assistant.Parts[0].ToolName != "read" || string(assistant.Parts[0].Input) != `{"path":"a.txt"}` {
		t.Errorf("tool_use 字段错误: %+v", assistant.Parts[0])
	}
	toolMsg := req.Messages[2]
	if toolMsg.Role != ir.RoleTool || strings.Trim(string(toolMsg.Parts[0].Output), `"`) != "文件内容" {
		t.Errorf("tool 消息解析错误: %+v", toolMsg)
	}
	if len(req.Tools) != 1 || req.Tools[0].Name != "read" {
		t.Errorf("tools 解析错误: %+v", req.Tools)
	}
	if req.Params.MaxOutputTokens != 128 || req.Params.ReasoningEffort != "high" || !req.Params.JSONMode {
		t.Errorf("生成参数解析错误: %+v", req.Params)
	}
	if len(req.Params.StopSequences) != 1 || req.Params.StopSequences[0] != "END" {
		t.Errorf("stop 解析错误: %+v", req.Params.StopSequences)
	}
}

func TestDecodeRejectsBadInput(t *testing.T) {
	for _, body := range []string{
		`{"model":"auto"}`,
		`{"model":"auto","messages":[{"role":"alien","content":"hi"}]}`,
		`{"model":"auto","messages":[{"role":"user","content":123}]}`,
		`not-json`,
	} {
		if _, err := Decode([]byte(body)); err == nil {
			t.Errorf("Decode(%s) 应当报错", body)
		}
	}
}

func TestEncodeResponse(t *testing.T) {
	resp := &ir.Response{
		Messages: []ir.Message{{
			Role: ir.RoleAssistant,
			Parts: []ir.Part{
				{Kind: ir.PartText, Text: "好的"},
				{Kind: ir.PartToolUse, ToolCallID: "call_1", ToolName: "read", Input: json.RawMessage(`{"path":"a"}`)},
			},
		}},
		Usage:        ir.Usage{InputTokens: 10, OutputTokens: 5, CacheReadTokens: 4, TotalTokens: 15},
		FinishReason: ir.FinishToolUse,
	}

	data, err := EncodeResponse(resp, "claude-sonnet-4-6")
	if err != nil {
		t.Fatalf("EncodeResponse() 报错: %v", err)
	}
	var out map[string]any
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatalf("输出不是合法 JSON: %v", err)
	}
	if out["model"] != "claude-sonnet-4-6" {
		t.Errorf("model 字段应回写客户端原名，实际 %v", out["model"])
	}
	choice := out["choices"].([]any)[0].(map[string]any)
	if choice["finish_reason"] != "tool_calls" {
		t.Errorf("finish_reason = %v，期望 tool_calls", choice["finish_reason"])
	}
	msg := choice["message"].(map[string]any)
	if msg["content"] != "好的" {
		t.Errorf("content = %v", msg["content"])
	}
	tc := msg["tool_calls"].([]any)[0].(map[string]any)
	if tc["id"] != "call_1" {
		t.Errorf("tool_call id = %v", tc["id"])
	}
}

func TestStreamEncoder(t *testing.T) {
	var buf bytes.Buffer
	enc := NewStreamEncoder(&buf, nil, "auto")

	events := []ir.Event{
		{Kind: ir.EventStart},
		{Kind: ir.EventThinkDelta, Text: "思考"},
		{Kind: ir.EventTextDelta, Text: "你好"},
		{Kind: ir.EventToolDelta, ToolIndex: 0, ToolCallID: "call_1", ToolName: "read", ArgsDelta: `{"path"`},
		{Kind: ir.EventUsage, Usage: &ir.Usage{InputTokens: 5, OutputTokens: 2, TotalTokens: 7}},
		{Kind: ir.EventDone, FinishReason: ir.FinishToolUse},
	}
	for _, ev := range events {
		if err := enc.Write(ev); err != nil {
			t.Fatalf("Write(%s) 报错: %v", ev.Kind, err)
		}
	}

	out := buf.String()
	for _, want := range []string{
		`"role":"assistant"`,
		`"reasoning_content":"思考"`,
		`"content":"你好"`,
		`"id":"call_1"`,
		`"name":"read"`,
		`"finish_reason":"tool_calls"`,
		`"usage":{"prompt_tokens":5`,
		"data: [DONE]",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("SSE 输出缺少 %q\n完整输出:\n%s", want, out)
		}
	}
	if strings.Index(out, `"role":"assistant"`) > strings.Index(out, `"content":"你好"`) {
		t.Error("role chunk 必须最先发送")
	}
}

// 流式工具调用增量必须带 index：客户端靠它把同一工具调用的多段 arguments 拼起来。
// 第一个工具调用的下标是 0，早先的实现给 index 加了 omitempty，
// 于是 0 被整个丢掉，客户端按 index 归并时拿不到这个工具调用。
func TestStreamEncoderToolCallAlwaysCarriesIndex(t *testing.T) {
	var buf bytes.Buffer
	enc := NewStreamEncoder(&buf, nil, "auto")

	events := []ir.Event{
		{Kind: ir.EventToolDelta, ToolIndex: 0, ToolCallID: "call_1", ToolName: "read", ArgsDelta: `{"p`},
		{Kind: ir.EventToolDelta, ToolIndex: 0, ToolCallID: "call_1", ArgsDelta: `ath":"/tmp"}`},
		{Kind: ir.EventToolDelta, ToolIndex: 1, ToolCallID: "call_2", ToolName: "write", ArgsDelta: `{}`},
		{Kind: ir.EventDone, FinishReason: ir.FinishToolUse},
	}
	for _, ev := range events {
		if err := enc.Write(ev); err != nil {
			t.Fatalf("Write(%s) 报错: %v", ev.Kind, err)
		}
	}

	// 逐帧解析，断言每个带 tool_calls 的增量都有 index，且值与事件里的下标一致。
	got := []int{}
	for _, line := range strings.Split(buf.String(), "\n") {
		if !strings.HasPrefix(line, "data: ") || line == "data: [DONE]" {
			continue
		}
		var chunk struct {
			Choices []struct {
				Delta struct {
					ToolCalls []map[string]json.RawMessage `json:"tool_calls"`
				} `json:"delta"`
			} `json:"choices"`
		}
		if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &chunk); err != nil {
			t.Fatalf("SSE 帧不是合法 JSON: %v", err)
		}
		for _, c := range chunk.Choices {
			for _, tc := range c.Delta.ToolCalls {
				raw, ok := tc["index"]
				if !ok {
					t.Fatalf("工具调用增量缺少 index 字段: %s", line)
				}
				var idx int
				if err := json.Unmarshal(raw, &idx); err != nil {
					t.Fatalf("index 不是整数: %s", line)
				}
				got = append(got, idx)
			}
		}
	}
	want := []int{0, 0, 1}
	if len(got) != len(want) {
		t.Fatalf("工具调用增量数量不对: got=%v want=%v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("第 %d 个工具调用增量 index 不对: got=%d want=%d", i, got[i], want[i])
		}
	}
}

// 字段级校验：畸形请求要在这里被挡住，不能原样发给上游。
func TestDecodeRejectsOutOfRangeFields(t *testing.T) {
	cases := []struct {
		name string
		body string
		want string
	}{
		{"max_tokens 为负", `{"model":"auto","messages":[{"role":"user","content":"hi"}],"max_tokens":-1}`, "不能为负"},
		{"max_tokens 过大", `{"model":"auto","messages":[{"role":"user","content":"hi"}],"max_tokens":1000000000}`, "超过上限"},
		{"max_completion_tokens 为负", `{"model":"auto","messages":[{"role":"user","content":"hi"}],"max_completion_tokens":-5}`, "不能为负"},
	}
	for _, c := range cases {
		if _, err := Decode([]byte(c.body)); err == nil {
			t.Errorf("%s: 应当报错", c.name)
		} else if !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: 错误信息 %q 不含 %q", c.name, err.Error(), c.want)
		}
	}
}

// 消息条数与工具数量要有上限：10 MiB 的请求体限额挡得住总量，
// 挡不住「几十万条极短消息」这种形状。
func TestDecodeRejectsTooManyMessages(t *testing.T) {
	var b strings.Builder
	b.WriteString(`{"model":"auto","messages":[`)
	for i := 0; i < ir.MaxMessagesLimit+1; i++ {
		if i > 0 {
			b.WriteString(",")
		}
		b.WriteString(`{"role":"user","content":"x"}`)
	}
	b.WriteString(`]}`)
	if _, err := Decode([]byte(b.String())); err == nil {
		t.Error("消息条数超限应当报错")
	} else if !strings.Contains(err.Error(), "消息条数") {
		t.Errorf("错误信息 = %q", err.Error())
	}
}
