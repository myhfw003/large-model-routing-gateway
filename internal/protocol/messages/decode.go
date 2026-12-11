// Package messages 实现 Anthropic Messages 协议的入站解码与出站编码（§4.4 / §4.11）。
package messages

import (
	"encoding/base64"
	"encoding/json"
	"fmt"

	"github.com/myhfw003/large-model-routing-gateway/internal/protocol/ir"
)

type requestJSON struct {
	Model             string          `json:"model"`
	MaxTokens         *int            `json:"max_tokens"`
	System            json.RawMessage `json:"system"`
	Messages          []messageJSON   `json:"messages"`
	Tools             []toolJSON      `json:"tools"`
	Temperature       *float64        `json:"temperature"`
	TopP              *float64        `json:"top_p"`
	TopK              *int            `json:"top_k"`
	StopSequences     []string        `json:"stop_sequences"`
	Stream            bool            `json:"stream"`
	Thinking          *thinkingJSON   `json:"thinking"`
	OutputConfig      *outputJSON     `json:"output_config"`
	ContextManagement json.RawMessage `json:"context_management"`
	Metadata          json.RawMessage `json:"metadata"`
	ToolChoice        json.RawMessage `json:"tool_choice"`
}

type outputJSON struct {
	Effort string `json:"effort"`
}

type thinkingJSON struct {
	Type         string `json:"type"`
	BudgetTokens int    `json:"budget_tokens"`
}

type messageJSON struct {
	Role    string          `json:"role"`
	Content json.RawMessage `json:"content"`
}

type blockJSON struct {
	Type         string            `json:"type"`
	Text         string            `json:"text"`
	CacheControl *cacheControlJSON `json:"cache_control"`
	Source       *imageSourceJSON  `json:"source"`
	ID           string            `json:"id"`
	Name         string            `json:"name"`
	Input        json.RawMessage   `json:"input"`
	ToolUseID    string            `json:"tool_use_id"`
	Content      json.RawMessage   `json:"content"`
	IsError      bool              `json:"is_error"`
	Thinking     string            `json:"thinking"`
	Signature    string            `json:"signature"`
	ToolName     string            `json:"tool_name"`
}

type imageSourceJSON struct {
	Type      string `json:"type"`
	MediaType string `json:"media_type"`
	Data      string `json:"data"`
	URL       string `json:"url"`
}

type cacheControlJSON struct {
	Type string `json:"type"`
	TTL  string `json:"ttl"`
}

type toolJSON struct {
	Name         string            `json:"name"`
	Description  string            `json:"description"`
	InputSchema  json.RawMessage   `json:"input_schema"`
	CacheControl *cacheControlJSON `json:"cache_control"`
	Strict       *bool             `json:"strict"`
	DeferLoading *bool             `json:"defer_loading"`
	Type         string            `json:"type"`
}

var knownTopLevel = map[string]bool{
	"model": true, "max_tokens": true, "system": true, "messages": true,
	"tools": true, "temperature": true, "top_p": true, "top_k": true,
	"stop_sequences": true, "stream": true, "thinking": true, "output_config": true,
	"context_management": true, "metadata": true, "tool_choice": true, "service_tier": true,
}

// Decode 把 Anthropic Messages 请求体解码为 IR，要求 max_tokens 必填。
func Decode(body []byte) (*ir.Request, error) { return decode(body, true) }

// DecodeCountTokens 解码 count_tokens 请求；该端点不要求 max_tokens。
func DecodeCountTokens(body []byte) (*ir.Request, error) { return decode(body, false) }

func decode(body []byte, requireMaxTokens bool) (*ir.Request, error) {
	var in requestJSON
	if err := json.Unmarshal(body, &in); err != nil {
		return nil, fmt.Errorf("解析 Messages 请求: %w", err)
	}
	if len(in.Messages) == 0 {
		return nil, fmt.Errorf("messages 不能为空")
	}
	if err := ir.ValidateCounts(len(in.Messages), len(in.Tools)); err != nil {
		return nil, err
	}
	if requireMaxTokens {
		if in.MaxTokens == nil || *in.MaxTokens <= 0 {
			return nil, fmt.Errorf("max_tokens 必填且必须大于 0")
		}
	}
	if in.MaxTokens != nil {
		if err := ir.ValidateMaxTokens(*in.MaxTokens); err != nil {
			return nil, err
		}
	}

	req := &ir.Request{
		Protocol:    "messages",
		ClientModel: in.Model,
		Model:       in.Model,
		Stream:      in.Stream,
		RawProtocol: json.RawMessage(body),
	}

	system, absorbed, err := decodeSystem(in.System)
	if err != nil {
		return nil, err
	}
	req.System = system
	req.Absorbed = append(req.Absorbed, absorbed...)

	for _, m := range in.Messages {
		if err := decodeMessage(req, m); err != nil {
			return nil, err
		}
	}

	for _, t := range in.Tools {
		if t.Type == "advisor" || t.Name == "advisor" {
			addAbsorbed(&req.Absorbed, "advisor_tool")
			continue
		}
		if t.Type != "" && t.Type != "custom" {
			addAbsorbed(&req.Absorbed, "tool.type:"+t.Type)
			continue
		}
		if t.Strict != nil {
			addAbsorbed(&req.Absorbed, "tool.strict")
		}
		if t.DeferLoading != nil {
			addAbsorbed(&req.Absorbed, "tool.defer_loading")
		}
		params := t.InputSchema
		if len(params) == 0 || string(params) == "null" {
			params = json.RawMessage(`{"type":"object","properties":{}}`)
		}
		tool := ir.Tool{Name: t.Name, Description: t.Description, Parameters: params}
		if t.CacheControl != nil {
			tool.CacheControl = toCacheControl(t.CacheControl)
			addAbsorbed(&req.Absorbed, "cache_control")
		}
		req.Tools = append(req.Tools, tool)
	}

	req.Params.Temperature = in.Temperature
	req.Params.TopP = in.TopP
	if in.MaxTokens != nil {
		req.Params.MaxOutputTokens = *in.MaxTokens
	}
	req.Params.StopSequences = in.StopSequences

	if in.Thinking != nil {
		req.Params.ThinkingType = in.Thinking.Type
		req.Params.ThinkingBudget = in.Thinking.BudgetTokens
		if in.Thinking.Type == "adaptive" {
			addAbsorbed(&req.Absorbed, "thinking.adaptive")
		}
	}
	if in.OutputConfig != nil && in.OutputConfig.Effort != "" {
		req.Params.ReasoningEffort = in.OutputConfig.Effort
	}
	if isPresent(in.ContextManagement) {
		addAbsorbed(&req.Absorbed, "context_management")
	}
	if isPresent(in.ToolChoice) {
		addAbsorbed(&req.Absorbed, "tool_choice")
	}

	var rawTop map[string]json.RawMessage
	if err := json.Unmarshal(body, &rawTop); err == nil {
		for k := range rawTop {
			if !knownTopLevel[k] {
				addAbsorbed(&req.Absorbed, "field:"+k)
			}
		}
	}

	return req, nil
}

func decodeSystem(raw json.RawMessage) ([]ir.Part, []string, error) {
	if !isPresent(raw) {
		return nil, nil, nil
	}
	var absorbed []string
	switch raw[0] {
	case '"':
		var s string
		if err := json.Unmarshal(raw, &s); err != nil {
			return nil, nil, fmt.Errorf("解析 system 字符串: %w", err)
		}
		return []ir.Part{{Kind: ir.PartText, Text: s}}, absorbed, nil
	case '[':
		var blocks []blockJSON
		if err := json.Unmarshal(raw, &blocks); err != nil {
			return nil, nil, fmt.Errorf("解析 system 数组: %w", err)
		}
		parts := make([]ir.Part, 0, len(blocks))
		for _, b := range blocks {
			if b.Type != "text" {
				addAbsorbed(&absorbed, "system.block:"+b.Type)
				continue
			}
			parts = append(parts, textPart(b.Text, b.CacheControl, &absorbed))
		}
		return parts, absorbed, nil
	default:
		return nil, nil, fmt.Errorf("system 必须是字符串或内容数组")
	}
}

func decodeMessage(req *ir.Request, m messageJSON) error {
	switch m.Role {
	case "user", "assistant":
		parts, absorbed, err := decodeContent(m.Content)
		if err != nil {
			return err
		}
		role := ir.RoleUser
		if m.Role == "assistant" {
			role = ir.RoleAssistant
		}
		req.Messages = append(req.Messages, ir.Message{Role: role, Parts: parts})
		req.Absorbed = append(req.Absorbed, absorbed...)
		return nil
	case "system":
		// Claude Code 的提醒与附件：转为 user 消息前缀，不并入最前面的 system（§4.11）。
		parts, absorbed, err := decodeContent(m.Content)
		if err != nil {
			return err
		}
		req.Messages = append(req.Messages, ir.Message{Role: ir.RoleSystem, Parts: parts})
		req.Absorbed = append(req.Absorbed, absorbed...)
		addAbsorbed(&req.Absorbed, "mid_conversation_system")
		return nil
	default:
		return fmt.Errorf("不支持的消息角色 %q", m.Role)
	}
}

func decodeContent(raw json.RawMessage) ([]ir.Part, []string, error) {
	if !isPresent(raw) {
		return nil, nil, nil
	}
	var absorbed []string
	switch raw[0] {
	case '"':
		var s string
		if err := json.Unmarshal(raw, &s); err != nil {
			return nil, nil, fmt.Errorf("解析 content 字符串: %w", err)
		}
		return []ir.Part{{Kind: ir.PartText, Text: s}}, absorbed, nil
	case '[':
		var blocks []blockJSON
		if err := json.Unmarshal(raw, &blocks); err != nil {
			return nil, nil, fmt.Errorf("解析 content 数组: %w", err)
		}
		parts := make([]ir.Part, 0, len(blocks))
		for _, b := range blocks {
			switch b.Type {
			case "text":
				parts = append(parts, textPart(b.Text, b.CacheControl, &absorbed))
			case "image":
				p, err := imagePart(b.Source, b.CacheControl, &absorbed)
				if err != nil {
					return nil, nil, err
				}
				if p.Kind != "" {
					parts = append(parts, p)
				}
			case "tool_use":
				input := b.Input
				if len(input) == 0 || string(input) == "null" {
					input = json.RawMessage(`{}`)
				}
				parts = append(parts, ir.Part{
					Kind: ir.PartToolUse, ToolCallID: b.ID, ToolName: b.Name,
					Input: input, CacheControl: toCacheControl(b.CacheControl),
				})
				if b.CacheControl != nil {
					addAbsorbed(&absorbed, "cache_control")
				}
			case "tool_result":
				out := b.Content
				if !isPresent(out) {
					out = json.RawMessage(`""`)
				}
				parts = append(parts, ir.Part{
					Kind: ir.PartToolResult, ToolCallID: b.ToolUseID,
					Output: out, CacheControl: toCacheControl(b.CacheControl),
				})
				if b.CacheControl != nil {
					addAbsorbed(&absorbed, "cache_control")
				}
				if containsImageBlock(b.Content) {
					addAbsorbed(&absorbed, "tool_result.image")
				}
			case "thinking":
				parts = append(parts, ir.Part{
					Kind: ir.PartThinking, Text: b.Thinking, Signature: b.Signature,
				})
			case "redacted_thinking":
				addAbsorbed(&absorbed, "redacted_thinking")
			case "tool_reference":
				addAbsorbed(&absorbed, "tool_reference")
			default:
				addAbsorbed(&absorbed, "block:"+b.Type)
			}
		}
		return parts, absorbed, nil
	default:
		return nil, nil, fmt.Errorf("content 必须是字符串或内容数组")
	}
}

func textPart(text string, cc *cacheControlJSON, absorbed *[]string) ir.Part {
	p := ir.Part{Kind: ir.PartText, Text: text}
	if cc != nil {
		p.CacheControl = toCacheControl(cc)
		addAbsorbed(absorbed, "cache_control")
	}
	return p
}

func imagePart(src *imageSourceJSON, cc *cacheControlJSON, absorbed *[]string) (ir.Part, error) {
	if src == nil {
		return ir.Part{}, nil
	}
	p := ir.Part{Kind: ir.PartImage, MediaType: src.MediaType, CacheControl: toCacheControl(cc)}
	switch src.Type {
	case "base64":
		data, err := base64.StdEncoding.DecodeString(src.Data)
		if err != nil {
			return ir.Part{}, fmt.Errorf("图片 base64 解码失败: %w", err)
		}
		p.Data = data
	case "url":
		p.URL = src.URL
	default:
		addAbsorbed(absorbed, "image.source:"+src.Type)
		return ir.Part{}, nil
	}
	if cc != nil {
		addAbsorbed(absorbed, "cache_control")
	}
	return p, nil
}

func containsImageBlock(raw json.RawMessage) bool {
	if !isPresent(raw) || raw[0] != '[' {
		return false
	}
	var blocks []blockJSON
	if err := json.Unmarshal(raw, &blocks); err != nil {
		return false
	}
	for _, b := range blocks {
		if b.Type == "image" {
			return true
		}
	}
	return false
}

func toCacheControl(cc *cacheControlJSON) *ir.CacheControl {
	if cc == nil {
		return nil
	}
	return &ir.CacheControl{Type: cc.Type, TTL: cc.TTL}
}

func isPresent(raw json.RawMessage) bool {
	return len(raw) > 0 && string(raw) != "null"
}

func addAbsorbed(list *[]string, item string) {
	for _, v := range *list {
		if v == item {
			return
		}
	}
	*list = append(*list, item)
}
