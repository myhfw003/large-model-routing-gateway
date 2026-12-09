package chat

import (
	"testing"

	"github.com/myhfw003/large-model-routing-gateway/internal/protocol/ir"
)

// 入站 chat 请求里 assistant 的 reasoning_content 必须解码成 thinking part。
//
// DeepSeek / MiniMax 的 thinking 模式要求工具调用后把上一轮 reasoning_content
// 原样回传，否则上游报 400「must be passed back to the API」。
// 丢弃它就等于丢掉上游要的东西。
func TestDecodeReasoningContentToThinkingPart(t *testing.T) {
	body := `{
	  "model": "auto",
	  "messages": [
	    {"role": "user", "content": "查北京天气"},
	    {"role": "assistant", "content": "", "reasoning_content": "我需要调用工具查天气",
	     "tool_calls": [{"id": "c1", "type": "function",
	       "function": {"name": "get_weather", "arguments": "{\"city\":\"北京\"}"}}]},
	    {"role": "tool", "tool_call_id": "c1", "content": "晴 25度"}
	  ]
	}`

	req, err := Decode([]byte(body))
	if err != nil {
		t.Fatalf("Decode() 报错: %v", err)
	}
	if len(req.Messages) != 3 {
		t.Fatalf("消息数 = %d，期望 3", len(req.Messages))
	}

	assistant := req.Messages[1]
	// 思考在前、工具调用在后：语义上先思考再调工具。
	if len(assistant.Parts) != 2 {
		t.Fatalf("assistant parts = %+v，期望 2 个（thinking + tool_use）", assistant.Parts)
	}
	if assistant.Parts[0].Kind != ir.PartThinking {
		t.Errorf("parts[0].Kind = %q，期望 thinking", assistant.Parts[0].Kind)
	}
	if assistant.Parts[0].Text != "我需要调用工具查天气" {
		t.Errorf("thinking 文本 = %q", assistant.Parts[0].Text)
	}
	if assistant.Parts[1].Kind != ir.PartToolUse || assistant.Parts[1].ToolName != "get_weather" {
		t.Errorf("parts[1] = %+v，期望 tool_use", assistant.Parts[1])
	}
}

// 没有 reasoning_content 时不应凭空造出 thinking part。
func TestDecodeWithoutReasoningContent(t *testing.T) {
	body := `{
	  "model": "auto",
	  "messages": [
	    {"role": "user", "content": "你好"},
	    {"role": "assistant", "content": "你好呀"}
	  ]
	}`
	req, err := Decode([]byte(body))
	if err != nil {
		t.Fatalf("Decode() 报错: %v", err)
	}
	assistant := req.Messages[1]
	for _, p := range assistant.Parts {
		if p.Kind == ir.PartThinking {
			t.Errorf("不应凭空产生 thinking part: %+v", assistant.Parts)
		}
	}
	if len(assistant.Parts) != 1 || assistant.Parts[0].Kind != ir.PartText {
		t.Errorf("assistant parts = %+v，期望单个 text", assistant.Parts)
	}
}
