package chat

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"time"

	"github.com/myhfw003/large-model-routing-gateway/internal/protocol/ir"
)

type usageJSON struct {
	PromptTokens        int `json:"prompt_tokens"`
	CompletionTokens    int `json:"completion_tokens"`
	TotalTokens         int `json:"total_tokens"`
	PromptTokensDetails *struct {
		CachedTokens int `json:"cached_tokens"`
	} `json:"prompt_tokens_details,omitempty"`
}

func newUsage(u ir.Usage) usageJSON {
	out := usageJSON{
		PromptTokens:     u.InputTokens,
		CompletionTokens: u.OutputTokens,
		TotalTokens:      u.TotalTokens,
	}
	if out.TotalTokens == 0 {
		out.TotalTokens = u.InputTokens + u.OutputTokens
	}
	if u.CacheReadTokens > 0 {
		out.PromptTokensDetails = &struct {
			CachedTokens int `json:"cached_tokens"`
		}{CachedTokens: u.CacheReadTokens}
	}
	return out
}

type toolCallJSONOut struct {
	Index    int    `json:"index,omitempty"`
	ID       string `json:"id,omitempty"`
	Type     string `json:"type,omitempty"`
	Function struct {
		Name      string `json:"name,omitempty"`
		Arguments string `json:"arguments,omitempty"`
	} `json:"function"`
}

// toolCallChunkJSONOut 是流式响应里工具调用增量的形状。
//
// 与非流式的 toolCallJSONOut 分开：流式增量必须带 index，客户端靠它把
// 同一工具调用的多段 arguments 拼起来。非流式响应里工具调用是一次性给全的，
// 没有「第几个」的问题，OpenAI 的形状里也不带 index。
//
// index 不能用 omitempty：第一个工具调用的下标就是 0，omitempty 会把这个字段
// 整个丢掉，客户端按 index 归并时就拿不到这个工具调用。
type toolCallChunkJSONOut struct {
	Index    int    `json:"index"`
	ID       string `json:"id,omitempty"`
	Type     string `json:"type,omitempty"`
	Function struct {
		Name      string `json:"name,omitempty"`
		Arguments string `json:"arguments,omitempty"`
	} `json:"function"`
}

type responseJSON struct {
	ID      string       `json:"id"`
	Object  string       `json:"object"`
	Created int64        `json:"created"`
	Model   string       `json:"model"`
	Choices []choiceJSON `json:"choices"`
	Usage   usageJSON    `json:"usage"`
}

type choiceJSON struct {
	Index        int             `json:"index"`
	Message      responseMessage `json:"message"`
	FinishReason string          `json:"finish_reason"`
}

type responseMessage struct {
	Role             string            `json:"role"`
	Content          *string           `json:"content"`
	ReasoningContent string            `json:"reasoning_content,omitempty"`
	ToolCalls        []toolCallJSONOut `json:"tool_calls,omitempty"`
}

// EncodeResponse 把 IR 响应编码为 Chat Completions 非流式响应。
// model 必须是客户端原始模型名，响应中原样回写（§4.9）。
func EncodeResponse(resp *ir.Response, model string) ([]byte, error) {
	msg := responseMessage{Role: "assistant"}
	var text string
	for _, m := range resp.Messages {
		for _, p := range m.Parts {
			switch p.Kind {
			case ir.PartText:
				text += p.Text
			case ir.PartThinking:
				msg.ReasoningContent += p.Text
			case ir.PartToolUse:
				var tc toolCallJSONOut
				tc.ID = p.ToolCallID
				tc.Type = "function"
				tc.Function.Name = p.ToolName
				tc.Function.Arguments = argumentString(p.Input)
				msg.ToolCalls = append(msg.ToolCalls, tc)
			}
		}
	}
	if text != "" || len(msg.ToolCalls) == 0 {
		msg.Content = &text
	}

	out := responseJSON{
		ID:      newID("chatcmpl-"),
		Object:  "chat.completion",
		Created: time.Now().Unix(),
		Model:   model,
		Choices: []choiceJSON{{
			Index:        0,
			Message:      msg,
			FinishReason: chatFinishReason(resp.FinishReason, len(msg.ToolCalls) > 0),
		}},
		Usage: newUsage(resp.Usage.Normalize()),
	}
	return json.Marshal(out)
}

// chatFinishReason 把 IR finish 原因映射为 Chat Completions 取值。
func chatFinishReason(reason string, hasTools bool) string {
	switch reason {
	case ir.FinishToolUse:
		return "tool_calls"
	case ir.FinishMaxTokens:
		return "length"
	case ir.FinishContent:
		return "content_filter"
	case "", ir.FinishStop:
		if hasTools {
			return "tool_calls"
		}
		return "stop"
	default:
		return reason
	}
}

func argumentString(raw json.RawMessage) string {
	if len(raw) == 0 {
		return "{}"
	}
	return string(raw)
}

// --- 流式编码 ---

type streamChunkJSON struct {
	ID      string             `json:"id"`
	Object  string             `json:"object"`
	Created int64              `json:"created"`
	Model   string             `json:"model"`
	Choices []streamChoiceJSON `json:"choices"`
	Usage   *usageJSON         `json:"usage,omitempty"`
}

type streamChoiceJSON struct {
	Index        int       `json:"index"`
	Delta        deltaJSON `json:"delta"`
	FinishReason *string   `json:"finish_reason"`
}

type deltaJSON struct {
	Role             string                 `json:"role,omitempty"`
	Content          string                 `json:"content,omitempty"`
	ReasoningContent string                 `json:"reasoning_content,omitempty"`
	ToolCalls        []toolCallChunkJSONOut `json:"tool_calls,omitempty"`
}

// StreamEncoder 把 IR 流式事件写成 Chat Completions SSE。
type StreamEncoder struct {
	w        io.Writer
	flush    func()
	model    string
	id       string
	created  int64
	started  bool
	done     bool
	hasTools bool
	usage    *ir.Usage
}

// NewStreamEncoder 创建流式编码器。flush 可为 nil。
func NewStreamEncoder(w io.Writer, flush func(), model string) *StreamEncoder {
	return &StreamEncoder{w: w, flush: flush, model: model, id: newID("chatcmpl-"), created: time.Now().Unix()}
}

// Write 编码一个 IR 事件。error 事件返回其 Err，由调用方终止上游。
func (e *StreamEncoder) Write(ev ir.Event) error {
	if e.done {
		return nil
	}
	switch ev.Kind {
	case ir.EventStart:
		return e.writeStart()
	case ir.EventTextDelta:
		if err := e.writeStart(); err != nil {
			return err
		}
		return e.writeChunk(streamChunkJSON{
			Choices: []streamChoiceJSON{{Delta: deltaJSON{Content: ev.Text}}},
		})
	case ir.EventThinkDelta:
		if err := e.writeStart(); err != nil {
			return err
		}
		return e.writeChunk(streamChunkJSON{
			Choices: []streamChoiceJSON{{Delta: deltaJSON{ReasoningContent: ev.Text}}},
		})
	case ir.EventToolDelta:
		if err := e.writeStart(); err != nil {
			return err
		}
		e.hasTools = true
		var tc toolCallChunkJSONOut
		tc.Index = ev.ToolIndex
		tc.ID = ev.ToolCallID
		if ev.ToolName != "" {
			tc.Type = "function"
			tc.Function.Name = ev.ToolName
		}
		tc.Function.Arguments = ev.ArgsDelta
		return e.writeChunk(streamChunkJSON{
			Choices: []streamChoiceJSON{{Delta: deltaJSON{ToolCalls: []toolCallChunkJSONOut{tc}}}},
		})
	case ir.EventUsage:
		if ev.Usage != nil {
			u := *ev.Usage
			e.usage = &u
		}
		return nil
	case ir.EventPing:
		_, err := io.WriteString(e.w, ": ping\n\n")
		e.doFlush()
		return err
	case ir.EventError:
		if ev.Err == nil {
			ev.Err = fmt.Errorf("上游流式错误")
		}
		return ev.Err
	case ir.EventDone:
		return e.finish(ev.FinishReason)
	default:
		return nil
	}
}

// Close 在上游没有显式 done 事件时补全结束序列。
func (e *StreamEncoder) Close() error {
	if e.done {
		return nil
	}
	return e.finish(ir.FinishStop)
}

func (e *StreamEncoder) finish(reason string) error {
	if err := e.writeStart(); err != nil {
		return err
	}
	finishReason := chatFinishReason(reason, e.hasTools)
	if err := e.writeChunk(streamChunkJSON{
		Choices: []streamChoiceJSON{{FinishReason: &finishReason}},
	}); err != nil {
		return err
	}
	if e.usage != nil {
		u := newUsage(e.usage.Normalize())
		if err := e.writeChunk(streamChunkJSON{Choices: []streamChoiceJSON{}, Usage: &u}); err != nil {
			return err
		}
	}
	if _, err := io.WriteString(e.w, "data: [DONE]\n\n"); err != nil {
		return err
	}
	e.doFlush()
	e.done = true
	return nil
}

func (e *StreamEncoder) writeStart() error {
	if e.started {
		return nil
	}
	e.started = true
	return e.writeChunk(streamChunkJSON{
		Choices: []streamChoiceJSON{{Delta: deltaJSON{Role: "assistant"}}},
	})
}

func (e *StreamEncoder) writeChunk(c streamChunkJSON) error {
	c.ID, c.Object, c.Created, c.Model = e.id, "chat.completion.chunk", e.created, e.model
	data, err := json.Marshal(c)
	if err != nil {
		return err
	}
	if _, err := fmt.Fprintf(e.w, "data: %s\n\n", data); err != nil {
		return err
	}
	e.doFlush()
	return nil
}

func (e *StreamEncoder) doFlush() {
	if e.flush != nil {
		e.flush()
	}
}

func newID(prefix string) string {
	var b [12]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("%s%d", prefix, time.Now().UnixNano())
	}
	return prefix + hex.EncodeToString(b[:])
}
