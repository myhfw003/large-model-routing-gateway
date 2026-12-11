// Package chat 实现 OpenAI Chat Completions 协议的入站解码与出站编码（§4.4 / §4.5）。
package chat

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/myhfw003/large-model-routing-gateway/internal/protocol/ir"
)

type requestJSON struct {
	Model               string              `json:"model"`
	Messages            []messageJSON       `json:"messages"`
	Tools               []toolJSON          `json:"tools"`
	Temperature         *float64            `json:"temperature"`
	TopP                *float64            `json:"top_p"`
	MaxTokens           *int                `json:"max_tokens"`
	MaxCompletionTokens *int                `json:"max_completion_tokens"`
	Stop                json.RawMessage     `json:"stop"`
	ResponseFormat      *responseFormatJSON `json:"response_format"`
	ReasoningEffort     string              `json:"reasoning_effort"`
	Stream              bool                `json:"stream"`
	StreamOptions       *struct {
		IncludeUsage bool `json:"include_usage"`
	} `json:"stream_options"`
}

type responseFormatJSON struct {
	Type string `json:"type"`
}

// knownTopLevel 是 Chat Completions 规范里的顶层字段。
//
// 不在表里的顶层字段会被记入「已吸收」（客户端发了但网关不支持的字段），
// 让用户知道它被静默忽略了。表里包含网关没有使用的规范字段（如 n、user），
// 它们是协议的一部分，不算「网关不支持」。
var knownTopLevel = map[string]bool{
	"model": true, "messages": true, "tools": true, "tool_choice": true,
	"functions": true, "function_call": true, "parallel_tool_calls": true,
	"temperature": true, "top_p": true, "n": true, "stream": true,
	"stream_options": true, "stop": true, "max_tokens": true,
	"max_completion_tokens": true, "presence_penalty": true,
	"frequency_penalty": true, "logit_bias": true, "user": true, "seed": true,
	"response_format": true, "logprobs": true, "top_logprobs": true,
	"service_tier": true, "metadata": true, "store": true,
	"reasoning_effort": true, "modalities": true, "audio": true,
	"prediction": true,
}

type messageJSON struct {
	Role       string          `json:"role"`
	Content    json.RawMessage `json:"content"`
	Name       string          `json:"name"`
	ToolCalls  []toolCallJSON  `json:"tool_calls"`
	ToolCallID string          `json:"tool_call_id"`
	// ReasoningContent 是 assistant 历史消息里的思考内容。
	//
	// DeepSeek / MiniMax 的 thinking 模式要求工具调用后把上一轮
	// reasoning_content 原样回传，否则上游报 400。
	// 客户端用 Chat Completions 协议发请求时该字段就在这里。
	ReasoningContent string `json:"reasoning_content"`
}

type toolCallJSON struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

type toolJSON struct {
	Type     string `json:"type"`
	Function struct {
		Name        string          `json:"name"`
		Description string          `json:"description"`
		Parameters  json.RawMessage `json:"parameters"`
	} `json:"function"`
}

type contentPartJSON struct {
	Type     string `json:"type"`
	Text     string `json:"text"`
	ImageURL *struct {
		URL string `json:"url"`
	} `json:"image_url"`
}

// Decode 把 Chat Completions 请求体解码为 IR。
func Decode(body []byte) (*ir.Request, error) {
	var in requestJSON
	if err := json.Unmarshal(body, &in); err != nil {
		return nil, fmt.Errorf("解析 Chat Completions 请求: %w", err)
	}
	if len(in.Messages) == 0 {
		return nil, fmt.Errorf("messages 不能为空")
	}

	req := &ir.Request{
		Protocol:    "chat",
		ClientModel: in.Model,
		Model:       in.Model,
		Stream:      in.Stream,
		RawProtocol: json.RawMessage(body),
	}

	if err := ir.ValidateCounts(len(in.Messages), len(in.Tools)); err != nil {
		return nil, err
	}
	for _, m := range in.Messages {
		if err := appendMessage(req, m); err != nil {
			return nil, err
		}
	}

	for _, t := range in.Tools {
		if t.Type != "" && t.Type != "function" {
			// 非 function 类型的工具网关不支持，要记下来而不是静默跳过。
			addAbsorbed(&req.Absorbed, "tool.type:"+t.Type)
			continue
		}
		params := t.Function.Parameters
		if len(params) == 0 {
			params = json.RawMessage(`{"type":"object","properties":{}}`)
		}
		req.Tools = append(req.Tools, ir.Tool{
			Name:        t.Function.Name,
			Description: t.Function.Description,
			Parameters:  params,
		})
	}

	req.Params.Temperature = in.Temperature
	req.Params.TopP = in.TopP
	// 两个字段都要校验：只校验先命中的那个，另一个传负数会被漏过去。
	if in.MaxCompletionTokens != nil {
		if err := ir.ValidateMaxTokens(*in.MaxCompletionTokens); err != nil {
			return nil, err
		}
	}
	if in.MaxTokens != nil {
		if err := ir.ValidateMaxTokens(*in.MaxTokens); err != nil {
			return nil, err
		}
	}
	switch {
	case in.MaxCompletionTokens != nil:
		req.Params.MaxOutputTokens = *in.MaxCompletionTokens
	case in.MaxTokens != nil:
		req.Params.MaxOutputTokens = *in.MaxTokens
	}
	req.Params.ReasoningEffort = in.ReasoningEffort
	if in.ResponseFormat != nil &&
		(in.ResponseFormat.Type == "json_object" || in.ResponseFormat.Type == "json_schema") {
		req.Params.JSONMode = true
	}
	stops, err := decodeStop(in.Stop)
	if err != nil {
		return nil, err
	}
	req.Params.StopSequences = stops

	// 探测未知顶层字段：只扫顶层键，不把整个 body 再反序列化一遍。
	// 与 messages / responses 两个协议保持一致——
	// 客户端发了网关不支持的字段时，要明确告诉它，而不是静默忽略。
	for _, k := range ir.TopLevelKeysOrNil(body) {
		if !knownTopLevel[k] {
			addAbsorbed(&req.Absorbed, "field:"+k)
		}
	}

	return req, nil
}

func appendMessage(req *ir.Request, m messageJSON) error {
	switch m.Role {
	case "system", "developer":
		parts, err := decodeContent(m.Content)
		if err != nil {
			return err
		}
		req.System = append(req.System, parts...)
		return nil
	case "user":
		parts, err := decodeContent(m.Content)
		if err != nil {
			return err
		}
		req.Messages = append(req.Messages, ir.Message{Role: ir.RoleUser, Parts: parts, Name: m.Name})
		return nil
	case "assistant":
		var parts []ir.Part
		// 思考内容放在最前面：语义上先思考、再回答、再调工具（§4.11）。
		// 不回传会让 DeepSeek / MiniMax 的 thinking 模式报 400。
		if m.ReasoningContent != "" {
			parts = append(parts, ir.Part{Kind: ir.PartThinking, Text: m.ReasoningContent})
		}
		content, err := decodeContent(m.Content)
		if err != nil {
			return err
		}
		parts = append(parts, content...)
		for _, tc := range m.ToolCalls {
			parts = append(parts, ir.Part{
				Kind:       ir.PartToolUse,
				ToolCallID: tc.ID,
				ToolName:   tc.Function.Name,
				Input:      normalizeArguments(tc.Function.Arguments),
			})
		}
		req.Messages = append(req.Messages, ir.Message{Role: ir.RoleAssistant, Parts: parts, Name: m.Name})
		return nil
	case "tool", "function":
		text := rawContentText(m.Content)
		out, _ := json.Marshal(text)
		req.Messages = append(req.Messages, ir.Message{
			Role: ir.RoleTool,
			Parts: []ir.Part{{
				Kind:       ir.PartToolResult,
				ToolCallID: m.ToolCallID,
				Output:     out,
			}},
			Name: m.Name,
		})
		return nil
	default:
		return fmt.Errorf("不支持的消息角色 %q", m.Role)
	}
}

func decodeContent(raw json.RawMessage) ([]ir.Part, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, nil
	}
	switch raw[0] {
	case '"':
		var s string
		if err := json.Unmarshal(raw, &s); err != nil {
			return nil, fmt.Errorf("解析 content 字符串: %w", err)
		}
		if s == "" {
			return nil, nil
		}
		return []ir.Part{{Kind: ir.PartText, Text: s}}, nil
	case '[':
		var parts []contentPartJSON
		if err := json.Unmarshal(raw, &parts); err != nil {
			return nil, fmt.Errorf("解析 content 数组: %w", err)
		}
		out := make([]ir.Part, 0, len(parts))
		for _, p := range parts {
			switch p.Type {
			case "text", "input_text":
				out = append(out, ir.Part{Kind: ir.PartText, Text: p.Text})
			case "image_url":
				if p.ImageURL == nil || p.ImageURL.URL == "" {
					continue
				}
				out = append(out, decodeImageURL(p.ImageURL.URL))
			}
		}
		return out, nil
	default:
		return nil, fmt.Errorf("content 必须是字符串或内容数组")
	}
}

func decodeImageURL(u string) ir.Part {
	p := ir.Part{Kind: ir.PartImage}
	if !strings.HasPrefix(u, "data:") {
		p.URL = u
		return p
	}
	// data:<media-type>;base64,<data>
	rest := strings.TrimPrefix(u, "data:")
	meta, data, ok := strings.Cut(rest, ",")
	if !ok || !strings.Contains(meta, ";base64") {
		p.URL = u
		return p
	}
	p.MediaType = strings.TrimSuffix(meta, ";base64")
	decoded, err := base64.StdEncoding.DecodeString(data)
	if err != nil {
		p.URL = u
		return p
	}
	p.Data = decoded
	return p
}

func normalizeArguments(args string) json.RawMessage {
	args = strings.TrimSpace(args)
	if args == "" {
		return json.RawMessage(`{}`)
	}
	if json.Valid([]byte(args)) {
		return json.RawMessage(args)
	}
	quoted, _ := json.Marshal(args)
	return quoted
}

func rawContentText(raw json.RawMessage) string {
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	switch raw[0] {
	case '"':
		var s string
		if err := json.Unmarshal(raw, &s); err == nil {
			return s
		}
	case '[':
		var parts []contentPartJSON
		if err := json.Unmarshal(raw, &parts); err == nil {
			var b strings.Builder
			for _, p := range parts {
				b.WriteString(p.Text)
			}
			return b.String()
		}
	}
	return string(raw)
}

func decodeStop(raw json.RawMessage) ([]string, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, nil
	}
	switch raw[0] {
	case '"':
		var s string
		if err := json.Unmarshal(raw, &s); err != nil {
			return nil, fmt.Errorf("解析 stop: %w", err)
		}
		return []string{s}, nil
	case '[':
		var stops []string
		if err := json.Unmarshal(raw, &stops); err != nil {
			return nil, fmt.Errorf("解析 stop 数组: %w", err)
		}
		return stops, nil
	default:
		return nil, fmt.Errorf("stop 必须是字符串或字符串数组")
	}
}

// addAbsorbed 记录一条「客户端发了但网关没有采用」的信息。
func addAbsorbed(list *[]string, item string) {
	for _, s := range *list {
		if s == item {
			return
		}
	}
	*list = append(*list, item)
}
