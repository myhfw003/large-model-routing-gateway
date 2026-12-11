// Package responses 实现 OpenAI Responses API 的入站解码、出站编码与会话状态（§4.6）。
package responses

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/myhfw003/large-model-routing-gateway/internal/protocol/ir"
)

// Decoded 是 Responses 请求的解码结果，附带会话语义所需的元数据。
type Decoded struct {
	Request            *ir.Request
	PreviousResponseID string
	Store              bool
}

type requestJSON struct {
	Model              string          `json:"model"`
	Input              json.RawMessage `json:"input"`
	Instructions       *string         `json:"instructions"`
	Tools              []toolJSON      `json:"tools"`
	ToolChoice         json.RawMessage `json:"tool_choice"`
	ParallelToolCalls  *bool           `json:"parallel_tool_calls"`
	Reasoning          *reasoningJSON  `json:"reasoning"`
	Store              *bool           `json:"store"`
	Stream             bool            `json:"stream"`
	Include            []string        `json:"include"`
	MaxOutputTokens    *int            `json:"max_output_tokens"`
	Temperature        *float64        `json:"temperature"`
	TopP               *float64        `json:"top_p"`
	Text               *textJSON       `json:"text"`
	Truncation         string          `json:"truncation"`
	ServiceTier        string          `json:"service_tier"`
	Metadata           json.RawMessage `json:"metadata"`
	PreviousResponseID string          `json:"previous_response_id"`
}

type textJSON struct {
	Format *struct {
		Type string `json:"type"`
	} `json:"format"`
}

type reasoningJSON struct {
	Effort  string `json:"effort"`
	Summary string `json:"summary"`
}

type toolJSON struct {
	Type        string          `json:"type"`
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Parameters  json.RawMessage `json:"parameters"`
	Strict      *bool           `json:"strict"`
	Format      json.RawMessage `json:"format"`
}

type itemJSON struct {
	Type             string          `json:"type"`
	Role             string          `json:"role"`
	Content          json.RawMessage `json:"content"`
	ID               string          `json:"id"`
	CallID           string          `json:"call_id"`
	Name             string          `json:"name"`
	Arguments        string          `json:"arguments"`
	Input            string          `json:"input"`
	Output           json.RawMessage `json:"output"`
	Summary          json.RawMessage `json:"summary"`
	EncryptedContent string          `json:"encrypted_content"`
}

type contentPartJSON struct {
	Type     string          `json:"type"`
	Text     string          `json:"text"`
	ImageURL json.RawMessage `json:"image_url"`
	Refusal  string          `json:"refusal"`
}

var knownTopLevel = map[string]bool{
	"model": true, "input": true, "instructions": true, "tools": true,
	"tool_choice": true, "parallel_tool_calls": true, "reasoning": true,
	"store": true, "stream": true, "include": true, "max_output_tokens": true,
	"temperature": true, "top_p": true, "text": true, "truncation": true,
	"service_tier": true, "metadata": true, "previous_response_id": true,
	"background": true, "prompt": true, "user": true,
}

// Decode 把 Responses API 请求体解码为 IR。
func Decode(body []byte) (*Decoded, error) {
	var in requestJSON
	if err := json.Unmarshal(body, &in); err != nil {
		return nil, fmt.Errorf("解析 Responses 请求: %w", err)
	}

	req := &ir.Request{
		Protocol:    "responses",
		ClientModel: in.Model,
		Model:       in.Model,
		Stream:      in.Stream,
		RawProtocol: json.RawMessage(body),
	}

	if in.Instructions != nil && *in.Instructions != "" {
		req.System = []ir.Part{{Kind: ir.PartText, Text: *in.Instructions}}
	}
	if err := decodeInput(req, in.Input); err != nil {
		return nil, err
	}
	if err := ir.ValidateCounts(len(req.Messages), len(in.Tools)); err != nil {
		return nil, err
	}

	for _, t := range in.Tools {
		switch t.Type {
		case "function":
			params := t.Parameters
			if len(params) == 0 || string(params) == "null" {
				params = json.RawMessage(`{"type":"object","properties":{}}`)
			}
			req.Tools = append(req.Tools, ir.Tool{
				Name: t.Name, Description: t.Description, Parameters: params,
			})
		case "custom":
			// custom tool 映射为「单个自由文本参数」的普通 function（§4.6 第 7 条）。
			req.Tools = append(req.Tools, ir.Tool{
				Name: t.Name, Description: t.Description, Custom: true,
				Parameters: json.RawMessage(`{"type":"object","properties":{"input":{"type":"string"}},"required":["input"]}`),
			})
		default:
			addAbsorbed(&req.Absorbed, "tool.type:"+t.Type)
		}
	}

	req.Params.Temperature = in.Temperature
	req.Params.TopP = in.TopP
	if in.MaxOutputTokens != nil {
		if err := ir.ValidateMaxTokens(*in.MaxOutputTokens); err != nil {
			return nil, err
		}
		req.Params.MaxOutputTokens = *in.MaxOutputTokens
	}
	if in.Reasoning != nil {
		req.Params.ReasoningEffort = in.Reasoning.Effort
	}
	if in.Text != nil && in.Text.Format != nil &&
		(in.Text.Format.Type == "json_object" || in.Text.Format.Type == "json_schema") {
		req.Params.JSONMode = true
	}
	for _, inc := range in.Include {
		if inc == "reasoning.encrypted_content" {
			addAbsorbed(&req.Absorbed, "reasoning.encrypted_content")
		}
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

	store := true
	if in.Store != nil {
		store = *in.Store
	}
	return &Decoded{Request: req, PreviousResponseID: in.PreviousResponseID, Store: store}, nil
}

func decodeInput(req *ir.Request, raw json.RawMessage) error {
	if !isPresent(raw) {
		return nil
	}
	switch raw[0] {
	case '"':
		var s string
		if err := json.Unmarshal(raw, &s); err != nil {
			return fmt.Errorf("解析 input 字符串: %w", err)
		}
		req.Messages = append(req.Messages, ir.Message{
			Role: ir.RoleUser, Parts: []ir.Part{{Kind: ir.PartText, Text: s}},
		})
		return nil
	case '[':
		var items []itemJSON
		if err := json.Unmarshal(raw, &items); err != nil {
			return fmt.Errorf("解析 input items: %w", err)
		}
		for _, item := range items {
			if err := decodeItem(req, item); err != nil {
				return err
			}
		}
		return nil
	default:
		return fmt.Errorf("input 必须是字符串或 item 数组")
	}
}

func decodeItem(req *ir.Request, item itemJSON) error {
	switch item.Type {
	case "message":
		parts, absorbed, err := decodeContent(item.Content)
		if err != nil {
			return err
		}
		req.Absorbed = append(req.Absorbed, absorbed...)
		switch item.Role {
		case "system", "developer":
			req.System = append(req.System, parts...)
		case "assistant":
			req.Messages = append(req.Messages, ir.Message{Role: ir.RoleAssistant, Parts: parts})
		default:
			req.Messages = append(req.Messages, ir.Message{Role: ir.RoleUser, Parts: parts})
		}
		return nil
	case "function_call", "custom_tool_call":
		part := ir.Part{Kind: ir.PartToolUse, ToolCallID: item.CallID, ToolName: item.Name}
		if item.Type == "custom_tool_call" {
			part.Input = synthesizeCustomInput(item.Input)
			req.Absorbed = append(req.Absorbed, "custom_tool_call")
		} else {
			part.Input = normalizeArguments(item.Arguments)
		}
		appendAssistantToolUse(req, part)
		return nil
	case "function_call_output", "custom_tool_call_output":
		out := item.Output
		if !isPresent(out) {
			out = json.RawMessage(`""`)
		}
		if item.Type == "custom_tool_call_output" {
			addAbsorbed(&req.Absorbed, "custom_tool_call_output")
		}
		req.Messages = append(req.Messages, ir.Message{
			Role:  ir.RoleTool,
			Parts: []ir.Part{{Kind: ir.PartToolResult, ToolCallID: item.CallID, Output: out}},
		})
		return nil
	case "reasoning":
		addAbsorbed(&req.Absorbed, "reasoning_item")
		if item.EncryptedContent != "" {
			addAbsorbed(&req.Absorbed, "reasoning.encrypted_content")
		}
		return nil
	case "item_reference":
		addAbsorbed(&req.Absorbed, "item_reference")
		return nil
	default:
		addAbsorbed(&req.Absorbed, "item:"+item.Type)
		return nil
	}
}

func appendAssistantToolUse(req *ir.Request, part ir.Part) {
	n := len(req.Messages)
	if n > 0 && req.Messages[n-1].Role == ir.RoleAssistant {
		req.Messages[n-1].Parts = append(req.Messages[n-1].Parts, part)
		return
	}
	req.Messages = append(req.Messages, ir.Message{Role: ir.RoleAssistant, Parts: []ir.Part{part}})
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
			return nil, nil, fmt.Errorf("解析 message content: %w", err)
		}
		return []ir.Part{{Kind: ir.PartText, Text: s}}, absorbed, nil
	case '[':
		var parts []contentPartJSON
		if err := json.Unmarshal(raw, &parts); err != nil {
			return nil, nil, fmt.Errorf("解析 content parts: %w", err)
		}
		out := make([]ir.Part, 0, len(parts))
		for _, p := range parts {
			switch p.Type {
			case "input_text", "output_text", "text":
				out = append(out, ir.Part{Kind: ir.PartText, Text: p.Text})
			case "input_image":
				u := imageURL(p.ImageURL)
				if u == "" {
					addAbsorbed(&absorbed, "image.empty")
					continue
				}
				out = append(out, decodeImageURL(u))
			case "refusal":
				addAbsorbed(&absorbed, "refusal")
			default:
				addAbsorbed(&absorbed, "content:"+p.Type)
			}
		}
		return out, absorbed, nil
	default:
		return nil, nil, fmt.Errorf("message content 必须是字符串或数组")
	}
}

func imageURL(raw json.RawMessage) string {
	if !isPresent(raw) {
		return ""
	}
	if raw[0] == '"' {
		var s string
		if json.Unmarshal(raw, &s) == nil {
			return s
		}
		return ""
	}
	var obj struct {
		URL string `json:"url"`
	}
	if json.Unmarshal(raw, &obj) == nil {
		return obj.URL
	}
	return ""
}

func decodeImageURL(u string) ir.Part {
	p := ir.Part{Kind: ir.PartImage}
	rest, ok := strings.CutPrefix(u, "data:")
	if ok {
		meta, data, found := strings.Cut(rest, ",")
		if found && strings.Contains(meta, ";base64") {
			p.MediaType = strings.TrimSuffix(meta, ";base64")
			if decoded, err := base64.StdEncoding.DecodeString(data); err == nil {
				p.Data = decoded
				return p
			}
		}
	}
	p.URL = u
	return p
}

func synthesizeCustomInput(text string) json.RawMessage {
	data, _ := json.Marshal(map[string]string{"input": text})
	return data
}

func normalizeArguments(args string) json.RawMessage {
	if args == "" {
		return json.RawMessage(`{}`)
	}
	if json.Valid([]byte(args)) {
		return json.RawMessage(args)
	}
	data, _ := json.Marshal(args)
	return data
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
