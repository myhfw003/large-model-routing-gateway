// Chat Completions 解码契约回归测试。
//
// 只针对 Decode 的对外行为立约：未知字段的处理、max_tokens 边界、
// 条数上限、tool_use / tool_result 映射、生成参数映射。
// 本文件只使用导出的 API（package chat_test），不依赖包内实现细节。
package chat_test

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/myhfw003/large-model-routing-gateway/internal/protocol/chat"
	"github.com/myhfw003/large-model-routing-gateway/internal/protocol/ir"
)

func mustDecode(t *testing.T, body string) *ir.Request {
	t.Helper()
	req, err := chat.Decode([]byte(body))
	if err != nil {
		t.Fatalf("Decode() 报错: %v\n请求体: %s", err, body)
	}
	return req
}

func decodeErr(t *testing.T, body string) error {
	t.Helper()
	_, err := chat.Decode([]byte(body))
	if err == nil {
		t.Fatalf("Decode() 应当报错\n请求体: %s", body)
	}
	return err
}

// bodyWithMessages 生成含 n 条 user 消息的最小请求体。
func bodyWithMessages(n int) string {
	var b strings.Builder
	b.WriteString(`{"model":"auto","messages":[`)
	for i := 0; i < n; i++ {
		if i > 0 {
			b.WriteString(",")
		}
		b.WriteString(`{"role":"user","content":"x"}`)
	}
	b.WriteString(`]}`)
	return b.String()
}

// bodyWithTools 生成含 n 个 function 工具的最小请求体。
func bodyWithTools(n int) string {
	var b strings.Builder
	b.WriteString(`{"model":"auto","messages":[{"role":"user","content":"hi"}],"tools":[`)
	for i := 0; i < n; i++ {
		if i > 0 {
			b.WriteString(",")
		}
		fmt.Fprintf(&b, `{"type":"function","function":{"name":"t%d","parameters":{"type":"object"}}}`, i)
	}
	b.WriteString(`]}`)
	return b.String()
}

// 契约 1：未知顶层字段。
//
// 原文必须留在 RawProtocol（不得静默丢弃）。
//
// 已知偏差：与 messages / responses 不同，chat 的 Decode 目前没有
// 顶层未知字段的吸收逻辑，不会写 "field:xxx"。这里按当前行为立约并显式注明，
// 修复后本用例会失败，届时应当改成断言 "field:seed" 被吸收。
func TestContractUnknownTopLevelField(t *testing.T) {
	body := `{"model":"auto","messages":[{"role":"user","content":"hi"}],"seed":42,"logit_bias":{"1234":1}}`
	req := mustDecode(t, body)

	raw, ok := req.RawProtocol.(json.RawMessage)
	if !ok {
		t.Fatalf("RawProtocol 类型 = %T，期望 json.RawMessage", req.RawProtocol)
	}
	for _, want := range []string{`"seed":42`, `"logit_bias"`} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("RawProtocol 应保留未知字段原文，缺少 %q: %s", want, raw)
		}
	}
	for _, a := range req.Absorbed {
		if strings.HasPrefix(a, "field:") {
			t.Errorf("当前 chat 不记录未知顶层字段，出现 %q 属于行为变化，请更新本用例", a)
		}
	}
}

// 契约 1b：已知字段不会出现在 Absorbed 里（chat 当前整体不写 Absorbed）。
func TestContractKnownFieldsNotAbsorbed(t *testing.T) {
	body := `{
	  "model":"auto",
	  "stream":true,
	  "temperature":0.2,
	  "top_p":0.9,
	  "max_tokens":128,
	  "stop":["END"],
	  "reasoning_effort":"high",
	  "response_format":{"type":"json_object"},
	  "messages":[{"role":"user","content":"hi"}],
	  "tools":[{"type":"function","function":{"name":"read"}}]
	}`
	req := mustDecode(t, body)
	for _, a := range req.Absorbed {
		if strings.HasPrefix(a, "field:") {
			t.Errorf("已知字段被当成未知字段吸收: %q（全部 %v）", a, req.Absorbed)
		}
	}
}

// 契约 2：max_tokens 与 max_completion_tokens 的取值边界。
func TestContractMaxTokensBounds(t *testing.T) {
	const limit = ir.MaxTokensLimit // 1048576
	cases := []struct {
		name    string
		field   string
		value   int
		wantErr string
	}{
		{"max_tokens 负数", "max_tokens", -1, "不能为负"},
		{"max_tokens 零值合法", "max_tokens", 0, ""},
		{"max_tokens 普通值", "max_tokens", 128, ""},
		{"max_tokens 恰好等于上限", "max_tokens", limit, ""},
		{"max_tokens 超上限一个", "max_tokens", limit + 1, "超过上限"},
		{"max_tokens 天文数字", "max_tokens", 1000000000, "超过上限"},
		{"max_completion_tokens 负数", "max_completion_tokens", -5, "不能为负"},
		{"max_completion_tokens 零值合法", "max_completion_tokens", 0, ""},
		{"max_completion_tokens 恰好等于上限", "max_completion_tokens", limit, ""},
		{"max_completion_tokens 超上限一个", "max_completion_tokens", limit + 1, "超过上限"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			body := fmt.Sprintf(`{"model":"auto","messages":[{"role":"user","content":"hi"}],%q:%d}`, c.field, c.value)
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

// 契约 2b：两个字段同时存在时 max_completion_tokens 优先。
func TestContractMaxCompletionTokensPrecedence(t *testing.T) {
	body := `{"model":"auto","messages":[{"role":"user","content":"hi"}],"max_tokens":100,"max_completion_tokens":200}`
	req := mustDecode(t, body)
	if req.Params.MaxOutputTokens != 200 {
		t.Errorf("MaxOutputTokens = %d，期望 200（max_completion_tokens 优先）", req.Params.MaxOutputTokens)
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

// 契约 5：tool_use / tool_result 的 role、tool_call_id、工具名映射。
func TestContractToolUseToolResultMapping(t *testing.T) {
	body := `{
	  "model":"auto",
	  "messages":[
	    {"role":"assistant","content":"先读文件","tool_calls":[
	      {"id":"call_1","type":"function","function":{"name":"read","arguments":"{\"path\":\"a.txt\"}"}},
	      {"id":"call_2","type":"function","function":{"name":"write","arguments":""}}
	    ]},
	    {"role":"tool","tool_call_id":"call_1","content":"文件内容"}
	  ]
	}`
	req := mustDecode(t, body)
	if len(req.Messages) != 2 {
		t.Fatalf("消息数 = %d，期望 2: %+v", len(req.Messages), req.Messages)
	}

	assistant := req.Messages[0]
	if assistant.Role != ir.RoleAssistant {
		t.Errorf("tool_calls 所在消息 role = %q，期望 %q", assistant.Role, ir.RoleAssistant)
	}
	if len(assistant.Parts) != 3 {
		t.Fatalf("assistant parts = %d，期望 3（文本 + 两次工具调用）: %+v", len(assistant.Parts), assistant.Parts)
	}
	if assistant.Parts[0].Kind != ir.PartText || assistant.Parts[0].Text != "先读文件" {
		t.Errorf("文本段错误: %+v", assistant.Parts[0])
	}
	use1 := assistant.Parts[1]
	if use1.Kind != ir.PartToolUse || use1.ToolCallID != "call_1" || use1.ToolName != "read" {
		t.Errorf("tool_use 映射错误: %+v", use1)
	}
	if string(use1.Input) != `{"path":"a.txt"}` {
		t.Errorf("tool_use input = %s", use1.Input)
	}
	use2 := assistant.Parts[2]
	if use2.Kind != ir.PartToolUse || use2.ToolCallID != "call_2" || use2.ToolName != "write" {
		t.Errorf("第二个 tool_use 映射错误: %+v", use2)
	}
	if string(use2.Input) != `{}` {
		t.Errorf("空 arguments 应归一为 {}，实际 %s", use2.Input)
	}

	tool := req.Messages[1]
	if tool.Role != ir.RoleTool {
		t.Errorf("tool 消息 role = %q，期望 %q", tool.Role, ir.RoleTool)
	}
	if len(tool.Parts) != 1 || tool.Parts[0].Kind != ir.PartToolResult {
		t.Fatalf("tool_result 段错误: %+v", tool.Parts)
	}
	if tool.Parts[0].ToolCallID != "call_1" {
		t.Errorf("tool_result tool_call_id = %q，期望 call_1", tool.Parts[0].ToolCallID)
	}
	var out string
	if err := json.Unmarshal(tool.Parts[0].Output, &out); err != nil {
		t.Fatalf("tool_result output 应是 JSON 字符串: %v（%s）", err, tool.Parts[0].Output)
	}
	if out != "文件内容" {
		t.Errorf("tool_result output = %q，期望 文件内容", out)
	}
}

// 契约 6：流式标志、temperature、top_p、stop 的映射。
func TestContractGenParamsMapping(t *testing.T) {
	t.Run("完整参数", func(t *testing.T) {
		body := `{"model":"auto","stream":true,"temperature":0.2,"top_p":0.9,
		  "stop":["END","STOP"],"messages":[{"role":"user","content":"hi"}]}`
		req := mustDecode(t, body)
		if !req.Stream {
			t.Error("stream 应为 true")
		}
		if req.Params.Temperature == nil || *req.Params.Temperature != 0.2 {
			t.Errorf("temperature = %v，期望 0.2", req.Params.Temperature)
		}
		if req.Params.TopP == nil || *req.Params.TopP != 0.9 {
			t.Errorf("top_p = %v，期望 0.9", req.Params.TopP)
		}
		if len(req.Params.StopSequences) != 2 ||
			req.Params.StopSequences[0] != "END" || req.Params.StopSequences[1] != "STOP" {
			t.Errorf("stop 数组映射错误: %v", req.Params.StopSequences)
		}
	})

	t.Run("stop 为单个字符串", func(t *testing.T) {
		req := mustDecode(t, `{"model":"auto","stop":"END","messages":[{"role":"user","content":"hi"}]}`)
		if len(req.Params.StopSequences) != 1 || req.Params.StopSequences[0] != "END" {
			t.Errorf("stop 字符串应映射为单元素切片，实际 %v", req.Params.StopSequences)
		}
	})

	t.Run("参数缺省", func(t *testing.T) {
		req := mustDecode(t, `{"model":"auto","messages":[{"role":"user","content":"hi"}]}`)
		if req.Stream {
			t.Error("stream 缺省应为 false")
		}
		if req.Params.Temperature != nil || req.Params.TopP != nil {
			t.Errorf("temperature / top_p 缺省应为 nil，实际 %v / %v", req.Params.Temperature, req.Params.TopP)
		}
		if len(req.Params.StopSequences) != 0 {
			t.Errorf("stop 缺省应为空，实际 %v", req.Params.StopSequences)
		}
	})

	t.Run("system 与 developer 角色并入 System", func(t *testing.T) {
		req := mustDecode(t, `{"model":"auto","messages":[
		  {"role":"system","content":"你是助手"},
		  {"role":"developer","content":"用中文回答"},
		  {"role":"user","content":"hi"}
		]}`)
		if len(req.System) != 2 || req.System[0].Text != "你是助手" || req.System[1].Text != "用中文回答" {
			t.Errorf("system / developer 应并入 System: %+v", req.System)
		}
		if len(req.Messages) != 1 || req.Messages[0].Role != ir.RoleUser {
			t.Errorf("Messages 应只剩一条 user: %+v", req.Messages)
		}
	})
}
