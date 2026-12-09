// Package cache 实现 L1 精确缓存与稳定前缀哈希（§7.2 / §8）。
//
// 缓存 key 必须包含 clientID 与 agent，避免不同用户/Agent 命中彼此结果（§4.14）。
package cache

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"time"

	"github.com/myhfw003/large-model-routing-gateway/internal/protocol/ir"
	"github.com/myhfw003/large-model-routing-gateway/internal/router"
)

// Entry 是缓存的完整响应，决策也一并保存以便回放。
type Entry struct {
	Body     []byte          `json:"body"`
	Decision router.Decision `json:"decision"`
}

// Cache 是 L1 缓存接口。
type Cache interface {
	Get(ctx context.Context, key string) (Entry, bool)
	Set(ctx context.Context, key string, entry Entry, ttl time.Duration)
}

// Key 按 clientID + agent + 规范化请求计算缓存键。
func Key(clientID, agent string, req *ir.Request) string {
	data := canonicalRequest(clientID, agent, req, true, true)
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// PrefixHash 计算上游实际看到的前缀哈希，用于验证稳定前缀（§7）。
//
// 只包含 system + tools + messages，不含生成参数。thinking 会作为
// reasoning_content 转发上游（DeepSeek / MiniMax 的 thinking 模式要求回传），
// 所以计入哈希；cache_control 不转发，不计入；signature 不转发，也不计入。
func PrefixHash(req *ir.Request) string {
	data := canonicalRequest("", "", req, false, false)
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

type canonicalPart struct {
	Kind       string `json:"kind"`
	Text       string `json:"text,omitempty"`
	MediaType  string `json:"media_type,omitempty"`
	DataHash   string `json:"data_hash,omitempty"`
	URL        string `json:"url,omitempty"`
	ToolCallID string `json:"tool_call_id,omitempty"`
	ToolName   string `json:"tool_name,omitempty"`
	Input      any    `json:"input,omitempty"`
	Output     any    `json:"output,omitempty"`
}

type canonicalMessage struct {
	Role  string          `json:"role"`
	Name  string          `json:"name,omitempty"`
	Parts []canonicalPart `json:"parts"`
}

type canonicalTool struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Parameters  any    `json:"parameters"`
}

type canonicalParams struct {
	Temperature     *float64 `json:"temperature,omitempty"`
	TopP            *float64 `json:"top_p,omitempty"`
	MaxOutputTokens int      `json:"max_output_tokens,omitempty"`
	ReasoningEffort string   `json:"reasoning_effort,omitempty"`
	ThinkingType    string   `json:"thinking_type,omitempty"`
	ThinkingBudget  int      `json:"thinking_budget,omitempty"`
	StopSequences   []string `json:"stop_sequences,omitempty"`
	JSONMode        bool     `json:"json_mode,omitempty"`
}

type canonicalPayload struct {
	Client      string             `json:"client,omitempty"`
	Agent       string             `json:"agent,omitempty"`
	Protocol    string             `json:"protocol"`
	ClientModel string             `json:"client_model"`
	Model       string             `json:"model"`
	Pin         string             `json:"pin,omitempty"`
	Quality     string             `json:"quality,omitempty"`
	System      []canonicalPart    `json:"system"`
	Messages    []canonicalMessage `json:"messages"`
	Tools       []canonicalTool    `json:"tools"`
	Params      *canonicalParams   `json:"params,omitempty"`
}

func canonicalRequest(clientID, agent string, req *ir.Request, withParams, withIdentity bool) []byte {
	out := canonicalPayload{
		Protocol:    req.Protocol,
		ClientModel: req.ClientModel,
		Model:       req.Model,
		System:      make([]canonicalPart, 0, len(req.System)),
		Messages:    make([]canonicalMessage, 0, len(req.Messages)),
		Tools:       make([]canonicalTool, 0, len(req.Tools)),
	}
	if withIdentity {
		out.Client = clientID
		out.Agent = agent
		out.Quality = req.Hints.Quality
		if req.Pin != nil {
			out.Pin = req.Pin.Provider + "/" + req.Pin.Model
		}
	}
	for _, p := range req.System {
		out.System = append(out.System, canonPart(p))
	}
	for _, m := range req.Messages {
		msg := canonicalMessage{Role: string(m.Role), Name: m.Name}
		for _, p := range m.Parts {
			// thinking 的文本会作为 reasoning_content 转发上游，
			// 所以必须计入缓存键与前缀哈希；signature 不转发，canonPart 不包含它。
			msg.Parts = append(msg.Parts, canonPart(p))
		}
		out.Messages = append(out.Messages, msg)
	}
	for _, t := range req.Tools {
		out.Tools = append(out.Tools, canonicalTool{
			Name: t.Name, Description: t.Description, Parameters: canonicalJSON(t.Parameters),
		})
	}
	if withParams {
		out.Params = &canonicalParams{
			Temperature: req.Params.Temperature, TopP: req.Params.TopP,
			MaxOutputTokens: req.Params.MaxOutputTokens,
			ReasoningEffort: req.Params.ReasoningEffort,
			ThinkingType:    req.Params.ThinkingType,
			ThinkingBudget:  req.Params.ThinkingBudget,
			StopSequences:   req.Params.StopSequences,
			JSONMode:        req.Params.JSONMode,
		}
	}
	data, _ := json.Marshal(out)
	return data
}

func canonPart(p ir.Part) canonicalPart {
	out := canonicalPart{
		Kind: p.Kind, Text: p.Text, MediaType: p.MediaType, URL: p.URL,
		ToolCallID: p.ToolCallID, ToolName: p.ToolName,
	}
	if len(p.Data) > 0 {
		sum := sha256.Sum256(p.Data)
		out.DataHash = hex.EncodeToString(sum[:])
	}
	if len(p.Input) > 0 {
		out.Input = canonicalJSON(p.Input)
	}
	if len(p.Output) > 0 {
		out.Output = canonicalJSON(p.Output)
	}
	return out
}

// canonicalJSON 把 JSON 解析为通用结构后重新序列化，消除 key 顺序与空白差异。
func canonicalJSON(raw json.RawMessage) any {
	if len(raw) == 0 {
		return nil
	}
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return string(raw)
	}
	return v
}
