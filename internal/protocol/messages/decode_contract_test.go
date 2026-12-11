// Anthropic Messages 解码契约回归测试。
//
// 覆盖 Decode 与 DecodeCountTokens 两条入口：未知顶层字段吸收、
// max_tokens 边界、条数上限、system 两种形态、tool_use / tool_result 映射、
// 生成参数映射。本文件只使用导出的 API（package messages_test）。
package messages_test

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/myhfw003/large-model-routing-gateway/internal/protocol/ir"
	"github.com/myhfw003/large-model-routing-gateway/internal/protocol/messages"
)

func mustDecode(t *testing.T, body string) *ir.Request {
	t.Helper()
	req, err := messages.Decode([]byte(body))
	if err != nil {
		t.Fatalf("Decode() 报错: %v\n请求体: %s", err, body)
	}
	return req
}

func decodeErr(t *testing.T, body string) error {
	t.Helper()
	_, err := messages.Decode([]byte(body))
	if err == nil {
		t.Fatalf("Decode() 应当报错\n请求体: %s", body)
	}
	return err
}

func countTokensErr(t *testing.T, body string) error {
	t.Helper()
	_, err := messages.DecodeCountTokens([]byte(body))
	if err == nil {
		t.Fatalf("DecodeCountTokens() 应当报错\n请求体: %s", body)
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

// bodyWithMessages 生成含 n 条 user 消息的最小请求体。
func bodyWithMessages(n int) string {
	var b strings.Builder
	b.WriteString(`{"model":"m","max_tokens":10,"messages":[`)
	for i := 0; i < n; i++ {
		if i > 0 {
			b.WriteString(",")
		}
		b.WriteString(`{"role":"user","content":"x"}`)
	}
	b.WriteString(`]}`)
	return b.String()
}

// bodyWithTools 生成含 n 个工具的最小请求体。
func bodyWithTools(n int) string {
	var b strings.Builder
	b.WriteString(`{"model":"m","max_tokens":10,"messages":[{"role":"user","content":"hi"}],"tools":[`)
	for i := 0; i < n; i++ {
		if i > 0 {
			b.WriteString(",")
		}
		fmt.Fprintf(&b, `{"name":"t%d","input_schema":{"type":"object"}}`, i)
	}
	b.WriteString(`]}`)
	return b.String()
}

// 契约 1：未知顶层字段记入 Absorbed，形如 "field:xxx"。
func TestContractUnknownTopLevelFieldAbsorbed(t *testing.T) {
	body := `{"model":"m","max_tokens":10,"messages":[{"role":"user","content":"hi"}],
	  "some_beta_field":true,"another_unknown":{"a":1}}`
	req := mustDecode(t, body)
	for _, want := range []string{"field:some_beta_field", "field:another_unknown"} {
		if !hasAbsorbed(req, want) {
			t.Errorf("Absorbed 缺少 %q，实际 %v", want, req.Absorbed)
		}
	}
}

// 契约 1b：已知顶层字段不得被当成未知字段吸收。
func TestContractKnownTopLevelFieldsNotAbsorbed(t *testing.T) {
	body := `{
	  "model":"m",
	  "max_tokens":10,
	  "system":"你是助手",
	  "messages":[{"role":"user","content":"hi"}],
	  "tools":[{"name":"Read","input_schema":{"type":"object"}}],
	  "temperature":0.2,
	  "top_p":0.9,
	  "top_k":40,
	  "stop_sequences":["STOP"],
	  "stream":true,
	  "thinking":{"type":"enabled","budget_tokens":1024},
	  "output_config":{"effort":"high"},
	  "context_management":{"edits":[]},
	  "metadata":{"user_id":"u1"},
	  "tool_choice":{"type":"auto"},
	  "service_tier":"standard"
	}`
	req := mustDecode(t, body)
	for _, a := range req.Absorbed {
		if strings.HasPrefix(a, "field:") {
			t.Errorf("已知字段被当成未知字段吸收: %q（全部 %v）", a, req.Absorbed)
		}
	}
	// 这些字段本身有专属的吸收标记，仍然要出现。
	for _, want := range []string{"context_management", "tool_choice"} {
		if !hasAbsorbed(req, want) {
			t.Errorf("Absorbed 缺少 %q，实际 %v", want, req.Absorbed)
		}
	}
}

// 契约 2：max_tokens 边界。Decode 要求必填且大于 0，DecodeCountTokens 不要求。
func TestContractMaxTokensBounds(t *testing.T) {
	const limit = ir.MaxTokensLimit // 1048576
	msg := `"messages":[{"role":"user","content":"hi"}]`

	t.Run("Decode 缺 max_tokens 报错", func(t *testing.T) {
		err := decodeErr(t, `{"model":"m",`+msg+`}`)
		if !strings.Contains(err.Error(), "max_tokens") {
			t.Errorf("错误信息应提到 max_tokens，实际 %q", err.Error())
		}
	})
	t.Run("Decode max_tokens 为 0 报错", func(t *testing.T) {
		if err := decodeErr(t, `{"model":"m","max_tokens":0,`+msg+`}`); err == nil {
			t.Error("max_tokens 为 0 应当报错")
		}
	})
	t.Run("Decode max_tokens 为负报错", func(t *testing.T) {
		if err := decodeErr(t, `{"model":"m","max_tokens":-1,`+msg+`}`); err == nil {
			t.Error("max_tokens 为负应当报错")
		}
	})
	t.Run("Decode max_tokens 恰好等于上限合法", func(t *testing.T) {
		req := mustDecode(t, fmt.Sprintf(`{"model":"m","max_tokens":%d,%s}`, limit, msg))
		if req.Params.MaxOutputTokens != limit {
			t.Errorf("MaxOutputTokens = %d，期望 %d", req.Params.MaxOutputTokens, limit)
		}
	})
	t.Run("Decode max_tokens 超上限一个报错", func(t *testing.T) {
		err := decodeErr(t, fmt.Sprintf(`{"model":"m","max_tokens":%d,%s}`, limit+1, msg))
		if !strings.Contains(err.Error(), "超过上限") || !strings.Contains(err.Error(), fmt.Sprint(limit)) {
			t.Errorf("错误信息应说明上限 %d，实际 %q", limit, err.Error())
		}
	})

	t.Run("DecodeCountTokens 不要求 max_tokens", func(t *testing.T) {
		req, err := messages.DecodeCountTokens([]byte(`{"model":"m",` + msg + `}`))
		if err != nil {
			t.Fatalf("DecodeCountTokens() 不应要求 max_tokens: %v", err)
		}
		if req.Params.MaxOutputTokens != 0 {
			t.Errorf("MaxOutputTokens = %d，期望 0", req.Params.MaxOutputTokens)
		}
	})
	t.Run("DecodeCountTokens max_tokens 为负报错", func(t *testing.T) {
		err := countTokensErr(t, `{"model":"m","max_tokens":-1,`+msg+`}`)
		if !strings.Contains(err.Error(), "不能为负") {
			t.Errorf("错误信息 %q 不含 %q", err.Error(), "不能为负")
		}
	})
	t.Run("DecodeCountTokens max_tokens 超上限报错", func(t *testing.T) {
		err := countTokensErr(t, fmt.Sprintf(`{"model":"m","max_tokens":%d,%s}`, limit+1, msg))
		if !strings.Contains(err.Error(), "超过上限") {
			t.Errorf("错误信息 %q 不含 %q", err.Error(), "超过上限")
		}
	})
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

// 契约 4：system 字段的字符串形态与内容块数组形态。
func TestContractSystemStringForm(t *testing.T) {
	req := mustDecode(t, `{"model":"m","max_tokens":10,"system":"你是助手",
	  "messages":[{"role":"user","content":"hi"}]}`)
	if len(req.System) != 1 {
		t.Fatalf("System 段数 = %d，期望 1: %+v", len(req.System), req.System)
	}
	if req.System[0].Kind != ir.PartText || req.System[0].Text != "你是助手" {
		t.Errorf("system 字符串解析错误: %+v", req.System[0])
	}
}

func TestContractSystemBlockArrayForm(t *testing.T) {
	req := mustDecode(t, `{"model":"m","max_tokens":10,"system":[
	  {"type":"text","text":"你是 Claude Code"},
	  {"type":"text","text":"遵守规则","cache_control":{"type":"ephemeral","ttl":"5m"}},
	  {"type":"image","source":{"type":"base64","media_type":"image/png","data":"aGVsbG8="}}
	],"messages":[{"role":"user","content":"hi"}]}`)

	if len(req.System) != 2 {
		t.Fatalf("System 段数 = %d，期望 2（非 text 块被剥离）: %+v", len(req.System), req.System)
	}
	if req.System[0].Kind != ir.PartText || req.System[0].Text != "你是 Claude Code" {
		t.Errorf("第一个 system 块解析错误: %+v", req.System[0])
	}
	if req.System[1].Text != "遵守规则" || req.System[1].CacheControl == nil ||
		req.System[1].CacheControl.Type != "ephemeral" || req.System[1].CacheControl.TTL != "5m" {
		t.Errorf("system 块的 cache_control 应保真: %+v", req.System[1])
	}
	if !hasAbsorbed(req, "cache_control") {
		t.Errorf("cache_control 应记入 Absorbed，实际 %v", req.Absorbed)
	}
	if !hasAbsorbed(req, "system.block:image") {
		t.Errorf("system 中的非 text 块应记入 Absorbed，实际 %v", req.Absorbed)
	}
}

// 契约 5：tool_use / tool_result 的 role、tool_call_id、工具名映射。
func TestContractToolUseToolResultMapping(t *testing.T) {
	body := `{
	  "model":"m",
	  "max_tokens":10,
	  "messages":[
	    {"role":"assistant","content":[
	      {"type":"text","text":"先读文件"},
	      {"type":"tool_use","id":"toolu_1","name":"Read","input":{"path":"a.txt"}}
	    ]},
	    {"role":"user","content":[
	      {"type":"tool_result","tool_use_id":"toolu_1","content":"文件内容"}
	    ]}
	  ]
	}`
	req := mustDecode(t, body)
	if len(req.Messages) != 2 {
		t.Fatalf("消息数 = %d，期望 2: %+v", len(req.Messages), req.Messages)
	}

	assistant := req.Messages[0]
	if assistant.Role != ir.RoleAssistant {
		t.Errorf("tool_use 所在消息 role = %q，期望 %q", assistant.Role, ir.RoleAssistant)
	}
	if len(assistant.Parts) != 2 {
		t.Fatalf("assistant parts = %d，期望 2: %+v", len(assistant.Parts), assistant.Parts)
	}
	use := assistant.Parts[1]
	if use.Kind != ir.PartToolUse || use.ToolCallID != "toolu_1" || use.ToolName != "Read" {
		t.Errorf("tool_use 映射错误: %+v", use)
	}
	var input map[string]string
	if err := json.Unmarshal(use.Input, &input); err != nil || input["path"] != "a.txt" {
		t.Errorf("tool_use input = %s, err=%v", use.Input, err)
	}

	// Anthropic 协议里 tool_result 属于 user 消息，网关保持这一形态，不转成 RoleTool。
	result := req.Messages[1]
	if result.Role != ir.RoleUser {
		t.Errorf("tool_result 所在消息 role = %q，期望 %q", result.Role, ir.RoleUser)
	}
	if len(result.Parts) != 1 || result.Parts[0].Kind != ir.PartToolResult {
		t.Fatalf("tool_result 段错误: %+v", result.Parts)
	}
	if result.Parts[0].ToolCallID != "toolu_1" {
		t.Errorf("tool_result tool_use_id = %q，期望 toolu_1", result.Parts[0].ToolCallID)
	}
	var out string
	if err := json.Unmarshal(result.Parts[0].Output, &out); err != nil || out != "文件内容" {
		t.Errorf("tool_result output = %s, err=%v", result.Parts[0].Output, err)
	}
}

// 契约 5b：tool_use 缺 input 时归一为 {}；tool_result 缺 content 时归一为空字符串。
func TestContractToolUseDefaults(t *testing.T) {
	req := mustDecode(t, `{"model":"m","max_tokens":10,"messages":[
	  {"role":"assistant","content":[{"type":"tool_use","id":"toolu_2","name":"Noop"}]},
	  {"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_2"}]}
	]}`)
	if got := string(req.Messages[0].Parts[0].Input); got != `{}` {
		t.Errorf("缺 input 的 tool_use 应归一为 {}，实际 %s", got)
	}
	if got := string(req.Messages[1].Parts[0].Output); got != `""` {
		t.Errorf("缺 content 的 tool_result 应归一为 \"\"，实际 %s", got)
	}
}

// 契约 6：流式标志、temperature、top_p、stop_sequences 的映射。
func TestContractGenParamsMapping(t *testing.T) {
	t.Run("完整参数", func(t *testing.T) {
		req := mustDecode(t, `{"model":"m","max_tokens":1024,"stream":true,"temperature":0.2,"top_p":0.9,
		  "stop_sequences":["STOP","END"],"messages":[{"role":"user","content":"hi"}]}`)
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
			req.Params.StopSequences[0] != "STOP" || req.Params.StopSequences[1] != "END" {
			t.Errorf("stop_sequences 映射错误: %v", req.Params.StopSequences)
		}
		if req.Params.MaxOutputTokens != 1024 {
			t.Errorf("MaxOutputTokens = %d，期望 1024", req.Params.MaxOutputTokens)
		}
	})

	t.Run("参数缺省", func(t *testing.T) {
		req := mustDecode(t, `{"model":"m","max_tokens":10,"messages":[{"role":"user","content":"hi"}]}`)
		if req.Stream {
			t.Error("stream 缺省应为 false")
		}
		if req.Params.Temperature != nil || req.Params.TopP != nil {
			t.Errorf("temperature / top_p 缺省应为 nil，实际 %v / %v", req.Params.Temperature, req.Params.TopP)
		}
		if len(req.Params.StopSequences) != 0 {
			t.Errorf("stop_sequences 缺省应为空，实际 %v", req.Params.StopSequences)
		}
	})
}
