// Package ir 定义网关的统一内部表示（Internal Representation）。
//
// 三套入站协议（Chat Completions / Anthropic Messages / OpenAI Responses）
// 在协议层解码为同一套 Request，上游统一转换为 OpenAI Chat Completions。
// 路由、额度、成本、日志全部只依赖本包的类型，不感知客户端协议差异（§4.1 / §4.3）。
package ir

import "encoding/json"

// Role 是消息角色。
type Role string

// 消息角色取值。
const (
	RoleSystem    Role = "system"
	RoleUser      Role = "user"
	RoleAssistant Role = "assistant"
	RoleTool      Role = "tool"
)

// Part 类型。
const (
	PartText       = "text"
	PartImage      = "image"
	PartThinking   = "thinking"
	PartToolUse    = "tool_use"
	PartToolResult = "tool_result"
)

// CacheControl 是 Anthropic prompt caching 标记。
//
// 上游 DeepSeek / MiniMax 的 OpenAI 兼容端点使用自动前缀缓存，
// 不接受该字段；网关在 IR 保真并记日志，不转发（§4.11）。
type CacheControl struct {
	Type string `json:"type"`          // "ephemeral"
	TTL  string `json:"ttl,omitempty"` // "5m" | "1h"
}

// Part 是消息内容的一段。
type Part struct {
	Kind         string // text | image | thinking | tool_use | tool_result
	Text         string
	MediaType    string
	Data         []byte // image 的内联字节（base64 解码后）
	URL          string // image 的远程地址；与 Data 二选一
	ToolCallID   string
	ToolName     string
	Input        json.RawMessage // tool_use 的入参（JSON）
	Output       json.RawMessage // tool_result 的内容（JSON 或纯文本）
	Signature    string          // thinking 块签名；转 Chat Completions 时整块剥离
	CacheControl *CacheControl
}

// Message 是一条对话消息。
type Message struct {
	Role  Role
	Parts []Part
	Name  string
}

// Tool 是一个工具定义。
type Tool struct {
	Name         string
	Description  string
	Parameters   json.RawMessage // JSON Schema
	CacheControl *CacheControl   // Anthropic tools[].cache_control，保真但不转发上游
	Custom       bool            // Responses API custom tool：上游按单自由文本参数映射
}

// GenParams 是生成参数。
type GenParams struct {
	Temperature     *float64
	TopP            *float64
	MaxOutputTokens int
	ReasoningEffort string // "" | low | medium | high | xhigh | max
	ThinkingType    string // "" | enabled | adaptive
	ThinkingBudget  int
	StopSequences   []string
	JSONMode        bool
}

// 路由档位别名。
const (
	AliasAuto       = "auto"
	AliasAutoStrong = "auto:strong"
	AliasAutoCheap  = "auto:cheap"
)

// Hints 是客户端扩展头归一化后的路由偏好。
type Hints struct {
	Quality    string  // high | balanced | cheap
	MaxCost    float64 // 元，0 = 不限
	CacheOff   bool
	Deferrable bool
	Trace      bool
	PinOff     bool // X-GW-Pin: off，跳过 Agent / 虚拟 Key / 全局 pin
	ShadowOff  bool // X-GW-Shadow: off，本次请求不参与影子流量
}

// Pin 表示固定模型（§5.7）。非 nil 时跳过复杂度评分与效用打分。
type Pin struct {
	Provider string // 厂商名：deepseek | minimax
	Model    string // 模型 ID：deepseek-v4-pro | MiniMax-M4
	Source   string // header | request | alias | agent | client | global
}

// Request 是一次请求的统一内部表示。
type Request struct {
	RequestID    string
	Protocol     string // chat | messages | responses
	AgentProfile string // claude-code | codex | minimax-code | workbuddy | openai-generic | ""
	ClientModel  string // Agent 原始模型名，响应中原样回写
	Model        string // 别名解析后的目标：auto | auto:cheap | auto:strong | 模型 ID
	Pin          *Pin   // 非 nil 表示固定模型
	// StickyModel 是会话粘性提示：上一轮实际调用的模型（provider/model）。
	// 由网关填写，路由在打分时给它一点加成，以保住上游的前缀缓存（§7）。
	StickyModel string
	// SessionID 是当前会话的标识（网关算出的会话键，或客户端自带的会话头）。
	// 有些上游（如 OpenCode）要求请求带会话标识头。
	SessionID string
	// IntentHint 是意图分类器给出的档位（simple / standard / complex）。
	// 非空时复杂度评分按它直接定档（§5.2）。
	IntentHint string
	// AllowPaygFallback 表示本次请求允许在「订阅模型一个都接不了」时改用按量模型。
	//
	// 由网关填写：配置的 routing.allow_payg_fallback（永久开关）与临时开关
	// （llmgw payg on）任一为真即为真。路由侧只在订阅模型全部落选时才把按量模型
	// 放进候选集，所以这个开关开着也不会在额度充足时花钱（§6.5）。
	AllowPaygFallback bool
	System            []Part
	Messages          []Message
	Tools             []Tool
	Params            GenParams
	Stream            bool
	Beta              bool
	// StoreResponse 为 Responses API 的 store 语义：成功后由服务端保存会话状态。
	StoreResponse bool
	Hints         Hints
	Absorbed      []string // 被兼容层吸收或剥离的字段名
	RawProtocol   any      // 原请求原文，未知字段不得静默丢弃
}

// Usage 是统一后的用量口径。
type Usage struct {
	InputTokens      int
	OutputTokens     int
	CacheReadTokens  int
	CacheWriteTokens int
	TotalTokens      int
	Estimated        bool // 上游未返回 usage，本地估算
}

// Normalize 在 TotalTokens 缺失时按输入 + 输出补全。
func (u Usage) Normalize() Usage {
	if u.TotalTokens == 0 {
		u.TotalTokens = u.InputTokens + u.OutputTokens
	}
	return u
}

// Event 是流式响应中的一个统一事件。
type Event struct {
	Kind         string // start | text_delta | thinking_delta | tool_call_delta | usage | ping | done | error
	Text         string
	ToolCallID   string
	ToolName     string
	ToolIndex    int
	ArgsDelta    string
	Usage        *Usage
	FinishReason string
	Err          error
}

// 流式事件类型。
const (
	EventStart      = "start"
	EventTextDelta  = "text_delta"
	EventThinkDelta = "thinking_delta"
	EventToolDelta  = "tool_call_delta"
	EventUsage      = "usage"
	EventPing       = "ping"
	EventDone       = "done"
	EventError      = "error"
)

// Response 是一次非流式响应的统一表示。
type Response struct {
	Messages     []Message
	Usage        Usage
	FinishReason string
	Model        string
}

// Finish 原因。
const (
	FinishStop      = "stop"
	FinishToolUse   = "tool_use"
	FinishMaxTokens = "max_tokens"
	FinishContent   = "content_filter"
)

// HasImage 判断请求是否包含图像输入。
func (r *Request) HasImage() bool {
	for _, m := range r.Messages {
		for _, p := range m.Parts {
			if p.Kind == PartImage {
				return true
			}
		}
	}
	return false
}

// Clone 深拷贝一次请求，调用方可以独立修改副本。
//
// 切片与指针字段逐层复制；RawProtocol 与字节载荷（图像、JSON 原文）视为
// 不可变数据，只复制引用。后台任务（如影子流量）必须使用副本，避免与
// 主请求生命周期互相影响（§8）。
func (r *Request) Clone() *Request {
	if r == nil {
		return nil
	}
	out := *r
	if r.Pin != nil {
		pin := *r.Pin
		out.Pin = &pin
	}
	out.System = cloneParts(r.System)
	out.Messages = make([]Message, len(r.Messages))
	for i, m := range r.Messages {
		out.Messages[i] = Message{Role: m.Role, Name: m.Name, Parts: cloneParts(m.Parts)}
	}
	out.Tools = make([]Tool, len(r.Tools))
	for i, t := range r.Tools {
		out.Tools[i] = t
		if t.CacheControl != nil {
			cc := *t.CacheControl
			out.Tools[i].CacheControl = &cc
		}
	}
	if r.Params.Temperature != nil {
		v := *r.Params.Temperature
		out.Params.Temperature = &v
	}
	if r.Params.TopP != nil {
		v := *r.Params.TopP
		out.Params.TopP = &v
	}
	out.Params.StopSequences = append([]string(nil), r.Params.StopSequences...)
	out.Absorbed = append([]string(nil), r.Absorbed...)
	return &out
}

func cloneParts(parts []Part) []Part {
	if parts == nil {
		return nil
	}
	out := make([]Part, len(parts))
	for i, p := range parts {
		out[i] = p
		if p.CacheControl != nil {
			cc := *p.CacheControl
			out[i].CacheControl = &cc
		}
	}
	return out
}

// TurnCount 返回用户轮数，用于复杂度特征。
func (r *Request) TurnCount() int {
	n := 0
	for _, m := range r.Messages {
		if m.Role == RoleUser {
			n++
		}
	}
	return n
}
