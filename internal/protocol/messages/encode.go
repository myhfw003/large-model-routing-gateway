package messages

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"time"

	"github.com/myhfw003/large-model-routing-gateway/internal/protocol/ir"
)

type usageOut struct {
	InputTokens              int `json:"input_tokens"`
	OutputTokens             int `json:"output_tokens"`
	CacheReadInputTokens     int `json:"cache_read_input_tokens,omitempty"`
	CacheCreationInputTokens int `json:"cache_creation_input_tokens,omitempty"`
}

func usageFromIR(u ir.Usage) usageOut {
	input := u.InputTokens - u.CacheReadTokens
	if input < 0 {
		input = 0
	}
	return usageOut{
		InputTokens:              input,
		OutputTokens:             u.OutputTokens,
		CacheReadInputTokens:     u.CacheReadTokens,
		CacheCreationInputTokens: u.CacheWriteTokens,
	}
}

type blockOut struct {
	Type      string          `json:"type"`
	Text      string          `json:"text,omitempty"`
	Thinking  string          `json:"thinking,omitempty"`
	Signature string          `json:"signature,omitempty"`
	ID        string          `json:"id,omitempty"`
	Name      string          `json:"name,omitempty"`
	Input     json.RawMessage `json:"input,omitempty"`
}

type responseOut struct {
	ID           string     `json:"id"`
	Type         string     `json:"type"`
	Role         string     `json:"role"`
	Model        string     `json:"model"`
	Content      []blockOut `json:"content"`
	StopReason   *string    `json:"stop_reason"`
	StopSequence *string    `json:"stop_sequence"`
	Usage        usageOut   `json:"usage"`
}

// EncodeResponse 把 IR 响应编码为 Anthropic Messages 非流式响应。
func EncodeResponse(resp *ir.Response, model string) ([]byte, error) {
	content := make([]blockOut, 0, 4)
	for _, m := range resp.Messages {
		for _, p := range m.Parts {
			switch p.Kind {
			case ir.PartText:
				content = append(content, blockOut{Type: "text", Text: p.Text})
			case ir.PartThinking:
				content = append(content, blockOut{Type: "thinking", Thinking: p.Text, Signature: p.Signature})
			case ir.PartToolUse:
				input := p.Input
				if len(input) == 0 {
					input = json.RawMessage(`{}`)
				}
				content = append(content, blockOut{
					Type: "tool_use", ID: p.ToolCallID, Name: p.ToolName, Input: input,
				})
			}
		}
	}
	stop := stopReason(resp.FinishReason)
	return json.Marshal(responseOut{
		ID:           newID(),
		Type:         "message",
		Role:         "assistant",
		Model:        model,
		Content:      content,
		StopReason:   &stop,
		StopSequence: nil,
		Usage:        usageFromIR(resp.Usage.Normalize()),
	})
}

// --- 流式编码 ---

type openBlock struct {
	index  int
	kind   string
	closed bool
}

// StreamEncoder 把 IR 流式事件写成 Anthropic Messages SSE 事件序列。
//
// 必须覆盖 message_start → content_block_* → message_delta → message_stop 的完整序列；
// 上游 ping 原样转成 event: ping（§4.5 / §4.11）。
type StreamEncoder struct {
	w           io.Writer
	flush       func()
	model       string
	inputTokens int
	id          string
	started     bool
	done        bool

	nextIndex  int
	blocks     []*openBlock
	textBlock  *openBlock
	thinkBlock *openBlock
	toolBlocks map[int]*openBlock
	usage      ir.Usage
}

// NewStreamEncoder 创建流式编码器。inputTokens 用于 message_start 的初始 usage 展示。
func NewStreamEncoder(w io.Writer, flush func(), model string, inputTokens int) *StreamEncoder {
	return &StreamEncoder{
		w: w, flush: flush, model: model, inputTokens: inputTokens,
		id: newID(), toolBlocks: make(map[int]*openBlock),
	}
}

// Write 编码一个 IR 事件。
func (e *StreamEncoder) Write(ev ir.Event) error {
	if e.done {
		return nil
	}
	switch ev.Kind {
	case ir.EventStart:
		return e.start()
	case ir.EventTextDelta:
		if err := e.start(); err != nil {
			return err
		}
		blk, err := e.ensureBlock(&e.textBlock, "text")
		if err != nil {
			return err
		}
		return e.event("content_block_delta", map[string]any{
			"type": "content_block_delta", "index": blk.index,
			"delta": map[string]string{"type": "text_delta", "text": ev.Text},
		})
	case ir.EventThinkDelta:
		if err := e.start(); err != nil {
			return err
		}
		blk, err := e.ensureBlock(&e.thinkBlock, "thinking")
		if err != nil {
			return err
		}
		return e.event("content_block_delta", map[string]any{
			"type": "content_block_delta", "index": blk.index,
			"delta": map[string]string{"type": "thinking_delta", "thinking": ev.Text},
		})
	case ir.EventToolDelta:
		if err := e.start(); err != nil {
			return err
		}
		blk, ok := e.toolBlocks[ev.ToolIndex]
		if !ok {
			blk = e.newBlock("tool_use")
			e.toolBlocks[ev.ToolIndex] = blk
			start := map[string]any{
				"type": "content_block_start", "index": blk.index,
				"content_block": map[string]any{
					"type": "tool_use", "id": ev.ToolCallID, "name": ev.ToolName, "input": map[string]any{},
				},
			}
			if err := e.event("content_block_start", start); err != nil {
				return err
			}
		}
		if ev.ArgsDelta == "" {
			return nil
		}
		return e.event("content_block_delta", map[string]any{
			"type": "content_block_delta", "index": blk.index,
			"delta": map[string]string{"type": "input_json_delta", "partial_json": ev.ArgsDelta},
		})
	case ir.EventUsage:
		if ev.Usage != nil {
			e.usage = *ev.Usage
		}
		return nil
	case ir.EventPing:
		return e.event("ping", map[string]string{"type": "ping"})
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

func (e *StreamEncoder) start() error {
	if e.started {
		return nil
	}
	e.started = true
	return e.event("message_start", map[string]any{
		"type": "message_start",
		"message": map[string]any{
			"id": e.id, "type": "message", "role": "assistant", "model": e.model,
			"content": []any{}, "stop_reason": nil, "stop_sequence": nil,
			"usage": map[string]int{"input_tokens": e.inputTokens, "output_tokens": 0},
		},
	})
}

func (e *StreamEncoder) ensureBlock(slot **openBlock, kind string) (*openBlock, error) {
	if *slot != nil {
		return *slot, nil
	}
	blk := e.newBlock(kind)
	*slot = blk
	content := map[string]any{"type": kind}
	switch kind {
	case "text":
		content["text"] = ""
	case "thinking":
		content["thinking"] = ""
	}
	return blk, e.event("content_block_start", map[string]any{
		"type": "content_block_start", "index": blk.index, "content_block": content,
	})
}

func (e *StreamEncoder) newBlock(kind string) *openBlock {
	blk := &openBlock{index: e.nextIndex, kind: kind}
	e.nextIndex++
	e.blocks = append(e.blocks, blk)
	return blk
}

func (e *StreamEncoder) finish(reason string) error {
	if err := e.start(); err != nil {
		return err
	}
	for _, blk := range e.blocks {
		if blk.closed {
			continue
		}
		blk.closed = true
		if err := e.event("content_block_stop", map[string]any{
			"type": "content_block_stop", "index": blk.index,
		}); err != nil {
			return err
		}
	}

	u := usageFromIR(e.usage.Normalize())
	stop := stopReason(reason)
	if err := e.event("message_delta", map[string]any{
		"type":  "message_delta",
		"delta": map[string]any{"stop_reason": stop, "stop_sequence": nil},
		"usage": map[string]int{
			"input_tokens":            u.InputTokens,
			"output_tokens":           u.OutputTokens,
			"cache_read_input_tokens": u.CacheReadInputTokens,
		},
	}); err != nil {
		return err
	}
	if err := e.event("message_stop", map[string]string{"type": "message_stop"}); err != nil {
		return err
	}
	e.done = true
	return nil
}

func (e *StreamEncoder) event(name string, payload any) error {
	data, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	if _, err := fmt.Fprintf(e.w, "event: %s\ndata: %s\n\n", name, data); err != nil {
		return err
	}
	if e.flush != nil {
		e.flush()
	}
	return nil
}

func stopReason(reason string) string {
	switch reason {
	case ir.FinishToolUse:
		return "tool_use"
	case ir.FinishMaxTokens:
		return "max_tokens"
	case ir.FinishContent:
		return "refusal"
	default:
		return "end_turn"
	}
}

func newID() string {
	var b [12]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("msg_%d", time.Now().UnixNano())
	}
	return "msg_" + hex.EncodeToString(b[:])
}
