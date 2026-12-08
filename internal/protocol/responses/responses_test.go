package responses

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/myhfw003/large-model-routing-gateway/internal/protocol/ir"
)

func TestDecodeRequest(t *testing.T) {
	body := `{
	  "model": "gpt-5-codex",
	  "instructions": "你是 Codex",
	  "stream": true,
	  "store": false,
	  "previous_response_id": "resp_prev",
	  "include": ["reasoning.encrypted_content"],
	  "reasoning": {"effort": "high"},
	  "max_output_tokens": 4096,
	  "temperature": 0.2,
	  "text": {"format": {"type": "json_object"}},
	  "unknown_field": 1,
	  "input": [
	    {"type": "message", "role": "user", "content": [
	      {"type": "input_text", "text": "修一下这个 bug"},
	      {"type": "input_image", "image_url": "data:image/png;base64,aGVsbG8="}
	    ]},
	    {"type": "reasoning", "id": "rs_1", "encrypted_content": "enc"},
	    {"type": "function_call", "id": "fc_1", "call_id": "call_1", "name": "shell", "arguments": "{\"cmd\":\"ls\"}"},
	    {"type": "function_call_output", "call_id": "call_1", "output": "a.txt"},
	    {"type": "custom_tool_call", "id": "ctc_1", "call_id": "call_2", "name": "apply_patch", "input": "*** Begin Patch"},
	    {"type": "custom_tool_call_output", "call_id": "call_2", "output": "done"}
	  ],
	  "tools": [
	    {"type": "function", "name": "shell", "description": "执行命令", "parameters": {"type": "object"}},
	    {"type": "custom", "name": "apply_patch", "description": "打补丁", "format": {"type": "grammar"}},
	    {"type": "web_search_preview"}
	  ]
	}`

	d, err := Decode([]byte(body))
	if err != nil {
		t.Fatalf("Decode() 报错: %v", err)
	}
	req := d.Request
	if req.Protocol != "responses" || req.ClientModel != "gpt-5-codex" || !req.Stream {
		t.Errorf("基础字段错误: %+v", req)
	}
	if len(req.System) != 1 || req.System[0].Text != "你是 Codex" {
		t.Errorf("instructions 解析错误: %+v", req.System)
	}
	if d.PreviousResponseID != "resp_prev" || d.Store {
		t.Errorf("会话语义错误: previous=%q store=%v", d.PreviousResponseID, d.Store)
	}
	if req.Params.ReasoningEffort != "high" || req.Params.MaxOutputTokens != 4096 || !req.Params.JSONMode {
		t.Errorf("生成参数错误: %+v", req.Params)
	}

	if len(req.Messages) != 5 {
		t.Fatalf("消息数 = %d，期望 5: %+v", len(req.Messages), req.Messages)
	}
	user := req.Messages[0]
	if len(user.Parts) != 2 || user.Parts[1].Kind != ir.PartImage || string(user.Parts[1].Data) != "hello" {
		t.Errorf("用户消息解析错误: %+v", user.Parts)
	}
	if req.Messages[1].Role != ir.RoleAssistant || req.Messages[1].Parts[0].ToolCallID != "call_1" {
		t.Errorf("function_call 解析错误: %+v", req.Messages[1])
	}
	var args map[string]string
	_ = json.Unmarshal(req.Messages[1].Parts[0].Input, &args)
	if args["cmd"] != "ls" {
		t.Errorf("function arguments = %s", req.Messages[1].Parts[0].Input)
	}
	if req.Messages[2].Role != ir.RoleTool || req.Messages[2].Parts[0].ToolCallID != "call_1" {
		t.Errorf("function_call_output 解析错误: %+v", req.Messages[2])
	}
	if req.Messages[3].Parts[0].ToolName != "apply_patch" {
		t.Errorf("custom_tool_call 解析错误: %+v", req.Messages[3])
	}
	var customArgs map[string]string
	_ = json.Unmarshal(req.Messages[3].Parts[0].Input, &customArgs)
	if customArgs["input"] != "*** Begin Patch" {
		t.Errorf("custom tool input = %s", req.Messages[3].Parts[0].Input)
	}

	if len(req.Tools) != 2 {
		t.Fatalf("工具数 = %d，期望 2: %+v", len(req.Tools), req.Tools)
	}
	if !req.Tools[1].Custom {
		t.Error("custom tool 应保留标记")
	}
	absorbed := strings.Join(req.Absorbed, ",")
	for _, want := range []string{
		"reasoning_item", "reasoning.encrypted_content", "custom_tool_call",
		"custom_tool_call_output", "tool.type:web_search_preview", "field:unknown_field",
	} {
		if !strings.Contains(absorbed, want) {
			t.Errorf("Absorbed 缺少 %q，实际 %v", want, req.Absorbed)
		}
	}
}

func TestDecodeStringInput(t *testing.T) {
	d, err := Decode([]byte(`{"model":"auto","input":"只回复 OK"}`))
	if err != nil {
		t.Fatal(err)
	}
	if len(d.Request.Messages) != 1 || d.Request.Messages[0].Parts[0].Text != "只回复 OK" {
		t.Errorf("字符串 input 解析错误: %+v", d.Request.Messages)
	}
	if !d.Store {
		t.Error("store 省略时应默认为 true")
	}
}

func TestEncodeResponse(t *testing.T) {
	req := &ir.Request{
		ClientModel: "gpt-5-codex",
		Tools: []ir.Tool{
			{Name: "shell"},
			{Name: "apply_patch", Custom: true},
		},
	}
	resp := &ir.Response{
		Messages: []ir.Message{{
			Role: ir.RoleAssistant,
			Parts: []ir.Part{
				{Kind: ir.PartThinking, Text: "想一想"},
				{Kind: ir.PartText, Text: "好的"},
				{Kind: ir.PartToolUse, ToolCallID: "call_1", ToolName: "shell", Input: json.RawMessage(`{"cmd":"ls"}`)},
				{Kind: ir.PartToolUse, ToolCallID: "call_2", ToolName: "apply_patch", Input: json.RawMessage(`{"input":"*** Begin Patch"}`)},
			},
		}},
		Usage:        ir.Usage{InputTokens: 100, OutputTokens: 20, CacheReadTokens: 40, TotalTokens: 120},
		FinishReason: ir.FinishToolUse,
	}

	enc, err := EncodeResponse(resp, req)
	if err != nil {
		t.Fatalf("EncodeResponse() 报错: %v", err)
	}
	if !strings.HasPrefix(enc.ID, "resp_") {
		t.Errorf("响应 ID = %q", enc.ID)
	}
	var out map[string]any
	if err := json.Unmarshal(enc.Body, &out); err != nil {
		t.Fatal(err)
	}
	if out["status"] != "completed" || out["model"] != "gpt-5-codex" {
		t.Errorf("响应字段错误: %v", out)
	}
	items := out["output"].([]any)
	if len(items) != 4 {
		t.Fatalf("output 项数 = %d，期望 4", len(items))
	}
	if items[0].(map[string]any)["type"] != "reasoning" {
		t.Errorf("首项应为 reasoning: %v", items[0])
	}
	if items[1].(map[string]any)["type"] != "message" {
		t.Errorf("第二项应为 message: %v", items[1])
	}
	if items[2].(map[string]any)["type"] != "function_call" {
		t.Errorf("第三项应为 function_call: %v", items[2])
	}
	custom := items[3].(map[string]any)
	if custom["type"] != "custom_tool_call" || custom["input"] != "*** Begin Patch" {
		t.Errorf("custom_tool_call 编码错误: %v", custom)
	}
	usage := out["usage"].(map[string]any)
	details := usage["input_tokens_details"].(map[string]any)
	if details["cached_tokens"].(float64) != 40 {
		t.Errorf("usage 映射错误: %v", usage)
	}
}

func TestStreamEncoderSequence(t *testing.T) {
	req := &ir.Request{
		ClientModel: "gpt-5-codex",
		Tools:       []ir.Tool{{Name: "apply_patch", Custom: true}},
	}
	var buf bytes.Buffer
	enc := NewStreamEncoder(&buf, nil, req)

	events := []ir.Event{
		{Kind: ir.EventStart},
		{Kind: ir.EventThinkDelta, Text: "想"},
		{Kind: ir.EventTextDelta, Text: "你"},
		{Kind: ir.EventTextDelta, Text: "好"},
		{Kind: ir.EventToolDelta, ToolIndex: 0, ToolCallID: "call_1", ToolName: "apply_patch", ArgsDelta: `{"input":"*** Begin`},
		{Kind: ir.EventToolDelta, ToolIndex: 0, ArgsDelta: ` Patch"}`},
		{Kind: ir.EventUsage, Usage: &ir.Usage{InputTokens: 10, OutputTokens: 5, TotalTokens: 15}},
		{Kind: ir.EventDone, FinishReason: ir.FinishToolUse},
	}
	for _, ev := range events {
		if err := enc.Write(ev); err != nil {
			t.Fatalf("Write(%s) 报错: %v", ev.Kind, err)
		}
	}
	out := buf.String()

	for _, want := range []string{
		"event: response.created",
		"event: response.in_progress",
		`"type":"reasoning"`,
		"event: response.reasoning_summary_text.delta",
		"event: response.output_item.added",
		"event: response.content_part.added",
		"event: response.output_text.delta",
		`"type":"custom_tool_call"`,
		"event: response.custom_tool_call_input.done",
		`"input":"*** Begin Patch"`,
		"event: response.output_item.done",
		"event: response.completed",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("SSE 缺少 %q\n输出:\n%s", want, out)
		}
	}
	if !strings.HasPrefix(out, "event: response.created") {
		t.Error("必须以 response.created 开始")
	}
	if !strings.Contains(out[strings.LastIndex(out, "event: "):], "event: response.completed") {
		t.Error("最后一个事件必须是 response.completed")
	}

	msgs := enc.StoredMessages()
	if len(msgs) != 1 || len(msgs[0].Parts) != 3 {
		t.Fatalf("StoredMessages = %+v", msgs)
	}
	if !strings.HasPrefix(enc.ResponseID(), "resp_") {
		t.Errorf("ResponseID = %q", enc.ResponseID())
	}
}

func TestMemoryStoreIsolationAndTTL(t *testing.T) {
	store := NewMemoryStore()
	ctx := context.Background()
	store.Put(ctx, "client-a", Session{ID: "resp_1", Messages: []ir.Message{{Role: ir.RoleUser}}}, time.Hour)

	if _, ok := store.Get(ctx, "client-a", "resp_1"); !ok {
		t.Fatal("同 client 应能读取会话")
	}
	if _, ok := store.Get(ctx, "client-b", "resp_1"); ok {
		t.Fatal("跨 client 不得读取会话")
	}

	store.Put(ctx, "client-a", Session{ID: "resp_2"}, time.Millisecond)
	time.Sleep(5 * time.Millisecond)
	if _, ok := store.Get(ctx, "client-a", "resp_2"); ok {
		t.Fatal("过期会话应不可读")
	}
}
