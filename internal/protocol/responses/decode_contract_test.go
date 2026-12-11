// OpenAI Responses 解码契约回归测试。
//
// 覆盖 Decode 的对外行为：未知顶层字段吸收、max_output_tokens 边界、
// 条数上限、function_call / function_call_output 映射、生成参数映射。
// 本文件只使用导出的 API（package responses_test）。
package responses_test

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/myhfw003/large-model-routing-gateway/internal/protocol/ir"
	"github.com/myhfw003/large-model-routing-gateway/internal/protocol/responses"
)

func mustDecode(t *testing.T, body string) *ir.Request {
	t.Helper()
	d, err := responses.Decode([]byte(body))
	if err != nil {
		t.Fatalf("Decode() 报错: %v\n请求体: %s", err, body)
	}
	return d.Request
}

func decodeErr(t *testing.T, body string) error {
	t.Helper()
	_, err := responses.Decode([]byte(body))
	if err == nil {
		t.Fatalf("Decode() 应当报错\n请求体: %s", body)
	}
	return err
}

func hasAbsorbed(req *ir.Request, item string) bool {
	for _, a := range req.Absorbed {
		if a == item {
			return true
		}
	}
	return false
}

// bodyWithMessages 生成含 n 条 user message item 的最小请求体。
func bodyWithMessages(n int) string {
	var b strings.Builder
	b.WriteString(`{"model":"auto","input":[`)
	for i := 0; i < n; i++ {
		if i > 0 {
			b.WriteString(",")
		}
		b.WriteString(`{"type":"message","role":"user","content":"x"}`)
	}
	b.WriteString(`]}`)
	return b.String()
}

// bodyWithTools 生成含 n 个 function 工具的最小请求体。
func bodyWithTools(n int) string {
	var b strings.Builder
	b.WriteString(`{"model":"auto","input":"hi","tools":[`)
	for i := 0; i < n; i++ {
		if i > 0 {
			b.WriteString(",")
		}
		fmt.Fprintf(&b, `{"type":"function","name":"t%d","parameters":{"type":"object"}}`, i)
	}
	b.WriteString(`]}`)
	return b.String()
}

// 契约 1：未知顶层字段记入 Absorbed，形如 "field:xxx"。
func TestContractUnknownTopLevelFieldAbsorbed(t *testing.T) {
	body := `{"model":"auto","input":"hi","some_new_field":1,"another_unknown":{"a":1}}`
	req := mustDecode(t, body)
	for _, want := range []string{"field:some_new_field", "field:another_unknown"} {
		if !hasAbsorbed(req, want) {
			t.Errorf("Absorbed 缺少 %q，实际 %v", want, req.Absorbed)
		}
	}
}

// 契约 1b：已知顶层字段不得被当成未知字段吸收。
func TestContractKnownTopLevelFieldsNotAbsorbed(t *testing.T) {
	body := `{
	  "model":"auto",
	  "input":"hi",
	  "instructions":"你是 Codex",
	  "tools":[{"type":"function","name":"shell","parameters":{"type":"object"}}],
	  "tool_choice":{"type":"auto"},
	  "parallel_tool_calls":true,
	  "reasoning":{"effort":"high","summary":"auto"},
	  "store":false,
	  "stream":true,
	  "include":["reasoning.encrypted_content"],
	  "max_output_tokens":4096,
	  "temperature":0.2,
	  "top_p":0.9,
	  "text":{"format":{"type":"json_object"}},
	  "truncation":"auto",
	  "service_tier":"default",
	  "metadata":{"k":"v"},
	  "previous_response_id":"resp_prev",
	  "background":false,
	  "prompt":{"id":"pmpt_1"},
	  "user":"u1"
	}`
	req := mustDecode(t, body)
	for _, a := range req.Absorbed {
		if strings.HasPrefix(a, "field:") {
			t.Errorf("已知字段被当成未知字段吸收: %q（全部 %v）", a, req.Absorbed)
		}
	}
	// 这些字段本身有专属的吸收标记，仍然要出现。
	for _, want := range []string{"tool_choice", "reasoning.encrypted_content"} {
		if !hasAbsorbed(req, want) {
			t.Errorf("Absorbed 缺少 %q，实际 %v", want, req.Absorbed)
		}
	}
}

// 契约 2：max_output_tokens 的取值边界。
func TestContractMaxOutputTokensBounds(t *testing.T) {
	const limit = ir.MaxTokensLimit // 1048576
	cases := []struct {
		name    string
		value   int
		wantErr string
	}{
		{"负数", -1, "不能为负"},
		{"零值合法", 0, ""},
		{"普通值", 4096, ""},
		{"恰好等于上限", limit, ""},
		{"超上限一个", limit + 1, "超过上限"},
		{"天文数字", 1000000000, "超过上限"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			body := fmt.Sprintf(`{"model":"auto","input":"hi","max_output_tokens":%d}`, c.value)
			if c.wantErr != "" {
				err := decodeErr(t, body)
				if !strings.Contains(err.Error(), c.wantErr) {
					t.Errorf("错误信息 %q 不含 %q", err.Error(), c.wantErr)
				}
				if c.wantErr == "超过上限" && !strings.Contains(err.Error(), fmt.Sprint(limit)) {
					t.Errorf("超限错误应说明上限 %d，实际 %q", limit, err.Error())
				}
				return
			}
			req := mustDecode(t, body)
			if req.Params.MaxOutputTokens != c.value {
				t.Errorf("MaxOutputTokens = %d，期望 %d", req.Params.MaxOutputTokens, c.value)
			}
		})
	}
}

// 契约 3：消息条数与工具数量上限，超限要说明是哪一项。
func TestContractCountLimits(t *testing.T) {
	t.Run("消息条数恰好等于上限", func(t *testing.T) {
		req := mustDecode(t, bodyWithMessages(ir.MaxMessagesLimit))
		if len(req.Messages) != ir.MaxMessagesLimit {
			t.Errorf("消息数 = %d，期望 %d", len(req.Messages), ir.MaxMessagesLimit)
		}
	})
	t.Run("消息条数超限", func(t *testing.T) {
		err := decodeErr(t, bodyWithMessages(ir.MaxMessagesLimit+1))
		if !strings.Contains(err.Error(), "消息条数") {
			t.Errorf("错误信息应指明是消息条数，实际 %q", err.Error())
		}
		if !strings.Contains(err.Error(), fmt.Sprint(ir.MaxMessagesLimit)) {
			t.Errorf("错误信息应说明上限 %d，实际 %q", ir.MaxMessagesLimit, err.Error())
		}
	})
	t.Run("工具数量恰好等于上限", func(t *testing.T) {
		req := mustDecode(t, bodyWithTools(ir.MaxToolsLimit))
		if len(req.Tools) != ir.MaxToolsLimit {
			t.Errorf("工具数 = %d，期望 %d", len(req.Tools), ir.MaxToolsLimit)
		}
	})
	t.Run("工具数量超限", func(t *testing.T) {
		err := decodeErr(t, bodyWithTools(ir.MaxToolsLimit+1))
		if !strings.Contains(err.Error(), "工具数量") {
			t.Errorf("错误信息应指明是工具数量，实际 %q", err.Error())
		}
		if !strings.Contains(err.Error(), fmt.Sprint(ir.MaxToolsLimit)) {
			t.Errorf("错误信息应说明上限 %d，实际 %q", ir.MaxToolsLimit, err.Error())
		}
	})
}

// 契约 5：function_call / function_call_output 的 role、call_id、工具名映射。
func TestContractToolUseToolResultMapping(t *testing.T) {
	body := `{
	  "model":"auto",
	  "input":[
	    {"type":"message","role":"user","content":[{"type":"input_text","text":"读文件"}]},
	    {"type":"function_call","call_id":"call_1","name":"shell","arguments":"{\"cmd\":\"ls\"}"},
	    {"type":"function_call","call_id":"call_2","name":"write","arguments":""},
	    {"type":"function_call_output","call_id":"call_1","output":"a.txt"}
	  ]
	}`
	req := mustDecode(t, body)
	if len(req.Messages) != 3 {
		t.Fatalf("消息数 = %d，期望 3（user + assistant + tool）: %+v", len(req.Messages), req.Messages)
	}

	if req.Messages[0].Role != ir.RoleUser {
		t.Errorf("首条消息 role = %q，期望 %q", req.Messages[0].Role, ir.RoleUser)
	}

	// 连续的 function_call 合并进同一条 assistant 消息。
	assistant := req.Messages[1]
	if assistant.Role != ir.RoleAssistant {
		t.Errorf("function_call 所在消息 role = %q，期望 %q", assistant.Role, ir.RoleAssistant)
	}
	if len(assistant.Parts) != 2 {
		t.Fatalf("assistant parts = %d，期望 2: %+v", len(assistant.Parts), assistant.Parts)
	}
	use1 := assistant.Parts[0]
	if use1.Kind != ir.PartToolUse || use1.ToolCallID != "call_1" || use1.ToolName != "shell" {
		t.Errorf("tool_use 映射错误: %+v", use1)
	}
	var args map[string]string
	if err := json.Unmarshal(use1.Input, &args); err != nil || args["cmd"] != "ls" {
		t.Errorf("function_call arguments = %s, err=%v", use1.Input, err)
	}
	use2 := assistant.Parts[1]
	if use2.Kind != ir.PartToolUse || use2.ToolCallID != "call_2" || use2.ToolName != "write" {
		t.Errorf("第二个 tool_use 映射错误: %+v", use2)
	}
	if string(use2.Input) != `{}` {
		t.Errorf("空 arguments 应归一为 {}，实际 %s", use2.Input)
	}

	tool := req.Messages[2]
	if tool.Role != ir.RoleTool {
		t.Errorf("function_call_output 所在消息 role = %q，期望 %q", tool.Role, ir.RoleTool)
	}
	if len(tool.Parts) != 1 || tool.Parts[0].Kind != ir.PartToolResult {
		t.Fatalf("tool_result 段错误: %+v", tool.Parts)
	}
	if tool.Parts[0].ToolCallID != "call_1" {
		t.Errorf("tool_result call_id = %q，期望 call_1", tool.Parts[0].ToolCallID)
	}
	var out string
	if err := json.Unmarshal(tool.Parts[0].Output, &out); err != nil || out != "a.txt" {
		t.Errorf("tool_result output = %s, err=%v", tool.Parts[0].Output, err)
	}
}

// 契约 5b：custom_tool_call 映射为单自由文本参数，并记入 Absorbed。
func TestContractCustomToolCallMapping(t *testing.T) {
	body := `{
	  "model":"auto",
	  "input":[
	    {"type":"custom_tool_call","call_id":"call_9","name":"apply_patch","input":"*** Begin Patch"},
	    {"type":"custom_tool_call_output","call_id":"call_9","output":"done"}
	  ]
	}`
	req := mustDecode(t, body)
	if len(req.Messages) != 2 {
		t.Fatalf("消息数 = %d，期望 2: %+v", len(req.Messages), req.Messages)
	}
	use := req.Messages[0].Parts[0]
	if req.Messages[0].Role != ir.RoleAssistant || use.Kind != ir.PartToolUse {
		t.Fatalf("custom_tool_call 映射错误: %+v", req.Messages[0])
	}
	if use.ToolCallID != "call_9" || use.ToolName != "apply_patch" {
		t.Errorf("custom_tool_call 的 call_id / 工具名错误: %+v", use)
	}
	var args map[string]string
	if err := json.Unmarshal(use.Input, &args); err != nil || args["input"] != "*** Begin Patch" {
		t.Errorf("custom tool input = %s, err=%v", use.Input, err)
	}
	if req.Messages[1].Role != ir.RoleTool || req.Messages[1].Parts[0].ToolCallID != "call_9" {
		t.Errorf("custom_tool_call_output 映射错误: %+v", req.Messages[1])
	}
	for _, want := range []string{"custom_tool_call", "custom_tool_call_output"} {
		if !hasAbsorbed(req, want) {
			t.Errorf("Absorbed 缺少 %q，实际 %v", want, req.Absorbed)
		}
	}
}

// 契约 6：流式标志、temperature、top_p 的映射。
//
// Responses 协议没有 stop 字段，StopSequences 恒为空。
func TestContractGenParamsMapping(t *testing.T) {
	t.Run("完整参数", func(t *testing.T) {
		req := mustDecode(t, `{"model":"auto","input":"hi","stream":true,"temperature":0.2,"top_p":0.9}`)
		if !req.Stream {
			t.Error("stream 应为 true")
		}
		if req.Params.Temperature == nil || *req.Params.Temperature != 0.2 {
			t.Errorf("temperature = %v，期望 0.2", req.Params.Temperature)
		}
		if req.Params.TopP == nil || *req.Params.TopP != 0.9 {
			t.Errorf("top_p = %v，期望 0.9", req.Params.TopP)
		}
		if len(req.Params.StopSequences) != 0 {
			t.Errorf("Responses 协议无 stop 字段，StopSequences 应为空，实际 %v", req.Params.StopSequences)
		}
	})

	t.Run("参数缺省", func(t *testing.T) {
		d, err := responses.Decode([]byte(`{"model":"auto","input":"hi"}`))
		if err != nil {
			t.Fatalf("Decode() 报错: %v", err)
		}
		if d.Request.Stream {
			t.Error("stream 缺省应为 false")
		}
		if d.Request.Params.Temperature != nil || d.Request.Params.TopP != nil {
			t.Errorf("temperature / top_p 缺省应为 nil，实际 %v / %v",
				d.Request.Params.Temperature, d.Request.Params.TopP)
		}
		if !d.Store {
			t.Error("store 缺省应默认为 true")
		}
	})
}
