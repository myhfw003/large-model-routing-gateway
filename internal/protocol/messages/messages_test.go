package messages

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/myhfw003/large-model-routing-gateway/internal/protocol/ir"
)

func TestDecodeClaudeCodeRequest(t *testing.T) {
	body := `{
	  "model": "claude-sonnet-4-6",
	  "max_tokens": 1024,
	  "stream": true,
	  "temperature": 0.2,
	  "top_p": 0.9,
	  "stop_sequences": ["STOP"],
	  "system": [
	    {"type": "text", "text": "你是 Claude Code"},
	    {"type": "text", "text": "遵守规则", "cache_control": {"type": "ephemeral", "ttl": "5m"}}
	  ],
	  "thinking": {"type": "adaptive"},
	  "output_config": {"effort": "high"},
	  "context_management": {"edits": []},
	  "tool_choice": {"type": "auto"},
	  "some_beta_field": true,
	  "messages": [
	    {"role": "user", "content": [
	      {"type": "text", "text": "看图", "cache_control": {"type": "ephemeral"}},
	      {"type": "image", "source": {"type": "base64", "media_type": "image/png", "data": "aGVsbG8="}}
	    ]},
	    {"role": "assistant", "content": [
	      {"type": "thinking", "thinking": "想一想", "signature": "sig"},
	      {"type": "tool_use", "id": "toolu_1", "name": "Read", "input": {"path": "a.txt"}}
	    ]},
	    {"role": "user", "content": [
	      {"type": "tool_result", "tool_use_id": "toolu_1", "content": "文件内容"},
	      {"type": "tool_reference", "tool_name": "Read"}
	    ]},
	    {"role": "system", "content": "提醒：注意安全"}
	  ],
	  "tools": [
	    {"name": "Read", "description": "读文件",
	     "input_schema": {"type": "object", "properties": {"path": {"type": "string"}}},
	     "cache_control": {"type": "ephemeral"}, "strict": true},
	    {"name": "advisor", "description": "顾问", "input_schema": {"type": "object"}},
	    {"name": "deferred", "description": "延迟工具", "input_schema": {"type": "object"}, "defer_loading": true}
	  ]
	}`

	req, err := Decode([]byte(body))
	if err != nil {
		t.Fatalf("Decode() 报错: %v", err)
	}
	if req.Protocol != "messages" || req.ClientModel != "claude-sonnet-4-6" || !req.Stream {
		t.Errorf("基础字段错误: %+v", req)
	}
	if len(req.System) != 2 || req.System[1].CacheControl == nil || req.System[1].CacheControl.TTL != "5m" {
		t.Errorf("system 解析错误: %+v", req.System)
	}
	if len(req.Messages) != 4 {
		t.Fatalf("消息数 = %d，期望 4", len(req.Messages))
	}
	if got := req.Messages[0].Parts; len(got) != 2 || got[0].CacheControl == nil || got[1].Kind != ir.PartImage {
		t.Errorf("用户消息解析错误: %+v", got)
	}
	if string(req.Messages[0].Parts[1].Data) != "hello" {
		t.Errorf("图片解码错误: %q", req.Messages[0].Parts[1].Data)
	}
	assistant := req.Messages[1].Parts
	if len(assistant) != 2 || assistant[0].Kind != ir.PartThinking || assistant[1].ToolCallID != "toolu_1" {
		t.Errorf("assistant 解析错误: %+v", assistant)
	}
	var input map[string]string
	if err := json.Unmarshal(assistant[1].Input, &input); err != nil || input["path"] != "a.txt" {
		t.Errorf("tool_use input = %s, err=%v", assistant[1].Input, err)
	}
	if result := req.Messages[2].Parts[0]; result.Kind != ir.PartToolResult || result.ToolCallID != "toolu_1" {
		t.Errorf("tool_result 解析错误: %+v", result)
	}
	if req.Messages[3].Role != ir.RoleSystem {
		t.Errorf("中段 system 应转为 RoleSystem，实际 %q", req.Messages[3].Role)
	}

	if len(req.Tools) != 2 {
		t.Fatalf("工具数 = %d，期望 2（advisor 被剥离）: %+v", len(req.Tools), req.Tools)
	}
	if req.Tools[0].CacheControl == nil {
		t.Error("tools[].cache_control 应在 IR 保真")
	}
	if req.Params.MaxOutputTokens != 1024 || req.Params.ReasoningEffort != "high" {
		t.Errorf("生成参数错误: %+v", req.Params)
	}
	if req.Params.ThinkingType != "adaptive" {
		t.Errorf("thinking.type = %q", req.Params.ThinkingType)
	}
	if len(req.Params.StopSequences) != 1 || req.Params.StopSequences[0] != "STOP" {
		t.Errorf("stop_sequences 错误: %+v", req.Params.StopSequences)
	}

	absorbed := strings.Join(req.Absorbed, ",")
	for _, want := range []string{
		"cache_control", "thinking.adaptive", "context_management", "tool_choice",
		"mid_conversation_system", "tool_reference", "advisor_tool",
		"tool.strict", "tool.defer_loading", "field:some_beta_field",
	} {
		if !strings.Contains(absorbed, want) {
			t.Errorf("Absorbed 缺少 %q，实际 %v", want, req.Absorbed)
		}
	}
}

func TestDecodeRequiresMaxTokens(t *testing.T) {
	body := `{"model":"claude-sonnet-4-6","messages":[{"role":"user","content":"hi"}]}`
	if _, err := Decode([]byte(body)); err == nil {
		t.Fatal("Decode() 缺少 max_tokens 应报错")
	}
	if _, err := DecodeCountTokens([]byte(body)); err != nil {
		t.Fatalf("DecodeCountTokens() 不应要求 max_tokens: %v", err)
	}
}

func TestDecodeRejectsBadRole(t *testing.T) {
	body := `{"model":"m","max_tokens":10,"messages":[{"role":"alien","content":"hi"}]}`
	if _, err := Decode([]byte(body)); err == nil {
		t.Fatal("未知角色应报错")
	}
}

func TestEncodeResponse(t *testing.T) {
	resp := &ir.Response{
		Messages: []ir.Message{{
			Role: ir.RoleAssistant,
			Parts: []ir.Part{
				{Kind: ir.PartThinking, Text: "思考"},
				{Kind: ir.PartText, Text: "好的"},
				{Kind: ir.PartToolUse, ToolCallID: "toolu_1", ToolName: "Read", Input: json.RawMessage(`{"path":"a"}`)},
			},
		}},
		Usage:        ir.Usage{InputTokens: 100, OutputTokens: 20, CacheReadTokens: 40, TotalTokens: 120},
		FinishReason: ir.FinishToolUse,
	}
	data, err := EncodeResponse(resp, "claude-sonnet-4-6")
	if err != nil {
		t.Fatalf("EncodeResponse() 报错: %v", err)
	}
	var out map[string]any
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatal(err)
	}
	if out["model"] != "claude-sonnet-4-6" || out["stop_reason"] != "tool_use" || out["type"] != "message" {
		t.Errorf("响应字段错误: %v", out)
	}
	content := out["content"].([]any)
	if len(content) != 3 {
		t.Fatalf("content 块数 = %d，期望 3", len(content))
	}
	if content[0].(map[string]any)["type"] != "thinking" {
		t.Errorf("首块应为 thinking: %v", content[0])
	}
	usage := out["usage"].(map[string]any)
	if usage["input_tokens"].(float64) != 60 || usage["cache_read_input_tokens"].(float64) != 40 {
		t.Errorf("usage 映射错误: %v", usage)
	}
}

func TestStreamEncoderSequence(t *testing.T) {
	var buf bytes.Buffer
	enc := NewStreamEncoder(&buf, nil, "claude-sonnet-4-6", 12)

	events := []ir.Event{
		{Kind: ir.EventStart},
		{Kind: ir.EventPing},
		{Kind: ir.EventThinkDelta, Text: "想"},
		{Kind: ir.EventTextDelta, Text: "你"},
		{Kind: ir.EventTextDelta, Text: "好"},
		{Kind: ir.EventToolDelta, ToolIndex: 0, ToolCallID: "toolu_1", ToolName: "Read", ArgsDelta: `{"path"`},
		{Kind: ir.EventToolDelta, ToolIndex: 0, ArgsDelta: `:"a"}`},
		{Kind: ir.EventUsage, Usage: &ir.Usage{InputTokens: 10, OutputTokens: 5, CacheReadTokens: 4, TotalTokens: 15}},
		{Kind: ir.EventDone, FinishReason: ir.FinishToolUse},
	}
	for _, ev := range events {
		if err := enc.Write(ev); err != nil {
			t.Fatalf("Write(%s) 报错: %v", ev.Kind, err)
		}
	}
	out := buf.String()

	for _, want := range []string{
		"event: message_start",
		`"input_tokens":12`,
		"event: ping",
		`"thinking":"想"`,
		`"text":"你"`,
		`"id":"toolu_1"`,
		`"name":"Read"`,
		`"partial_json"`,
		"event: content_block_stop",
		"event: message_delta",
		`"stop_reason":"tool_use"`,
		`"output_tokens":5`,
		"event: message_stop",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("SSE 缺少 %q\n完整输出:\n%s", want, out)
		}
	}

	if !strings.HasPrefix(out, "event: message_start") {
		t.Error("必须以 message_start 开始")
	}
	if !strings.HasSuffix(strings.TrimSpace(out), `{"type":"message_stop"}`) {
		t.Errorf("必须以 message_stop 结束，实际结尾:\n%s", out[len(out)-120:])
	}

	// content block 序号必须递增且全部 stop。
	if got := strings.Count(out, "event: content_block_stop"); got != 3 {
		t.Errorf("content_block_stop 数量 = %d，期望 3", got)
	}
}

func TestStreamEncoderCloseWithoutDone(t *testing.T) {
	var buf bytes.Buffer
	enc := NewStreamEncoder(&buf, nil, "auto", 3)
	if err := enc.Write(ir.Event{Kind: ir.EventTextDelta, Text: "hi"}); err != nil {
		t.Fatal(err)
	}
	if err := enc.Close(); err != nil {
		t.Fatal(err)
	}
	out := buf.String()
	for _, want := range []string{"event: message_start", "event: content_block_stop", "event: message_delta", "event: message_stop"} {
		if !strings.Contains(out, want) {
			t.Errorf("缺少 %q", want)
		}
	}
}
