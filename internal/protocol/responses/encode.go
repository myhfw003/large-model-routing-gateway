package responses

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/myhfw003/large-model-routing-gateway/internal/protocol/ir"
)

// Encoded 是非流式 Responses 响应的编码结果。
type Encoded struct {
	Body     []byte
	ID       string
	Messages []ir.Message
}

// EncodeResponse 把 IR 响应编码为 Responses API 非流式响应。
func EncodeResponse(resp *ir.Response, req *ir.Request) (*Encoded, error) {
	custom := customToolNames(req)
	id := newID("resp_")
	output := make([]any, 0, len(resp.Messages))

	for _, m := range resp.Messages {
		for _, p := range m.Parts {
			switch p.Kind {
			case ir.PartThinking:
				if p.Text != "" {
					output = append(output, reasoningItem(p.Text))
				}
			case ir.PartText:
				if p.Text != "" {
					output = append(output, messageItem(p.Text))
				}
			case ir.PartToolUse:
				if custom[p.ToolName] {
					output = append(output, customCallItem(p))
				} else {
					output = append(output, functionCallItem(p))
				}
			}
		}
	}

	status := "completed"
	var incomplete any
	if resp.FinishReason == ir.FinishMaxTokens {
		status = "incomplete"
		incomplete = map[string]string{"reason": "max_output_tokens"}
	}

	obj := map[string]any{
		"id": id, "object": "response", "created_at": time.Now().Unix(),
		"status": status, "model": req.ClientModel, "output": output,
		"usage": usageMap(resp.Usage.Normalize()),
	}
	if incomplete != nil {
		obj["incomplete_details"] = incomplete
	}
	body, err := json.Marshal(obj)
	if err != nil {
		return nil, err
	}
	return &Encoded{Body: body, ID: id, Messages: resp.Messages}, nil
}

func usageMap(u ir.Usage) map[string]any {
	return map[string]any{
		"input_tokens":  u.InputTokens,
		"output_tokens": u.OutputTokens,
		"total_tokens":  u.TotalTokens,
		"input_tokens_details": map[string]int{
			"cached_tokens": u.CacheReadTokens,
		},
		"output_tokens_details": map[string]int{
			"reasoning_tokens": 0,
		},
	}
}

func reasoningItem(text string) map[string]any {
	return map[string]any{
		"type": "reasoning", "id": newID("rs_"), "status": "completed",
		"summary": []any{map[string]string{"type": "summary_text", "text": text}},
	}
}

func messageItem(text string) map[string]any {
	return map[string]any{
		"type": "message", "id": newID("msg_"), "role": "assistant", "status": "completed",
		"content": []any{map[string]any{
			"type": "output_text", "text": text, "annotations": []any{},
		}},
	}
}

func functionCallItem(p ir.Part) map[string]any {
	args := p.Input
	if len(args) == 0 {
		args = json.RawMessage(`{}`)
	}
	return map[string]any{
		"type": "function_call", "id": newID("fc_"), "call_id": p.ToolCallID,
		"name": p.ToolName, "arguments": string(args), "status": "completed",
	}
}

func customCallItem(p ir.Part) map[string]any {
	return map[string]any{
		"type": "custom_tool_call", "id": newID("ctc_"), "call_id": p.ToolCallID,
		"name": p.ToolName, "input": customInput(p.Input), "status": "completed",
	}
}

func customToolNames(req *ir.Request) map[string]bool {
	out := make(map[string]bool)
	if req == nil {
		return out
	}
	for _, t := range req.Tools {
		if t.Custom {
			out[t.Name] = true
		}
	}
	return out
}

// customInput 从合成的 {"input": "..."} 中取回自由文本；解析失败时原样返回。
func customInput(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var m map[string]string
	if json.Unmarshal(raw, &m) == nil && m["input"] != "" {
		return m["input"]
	}
	return string(raw)
}

// --- 流式编码 ---

type streamItem struct {
	outputIndex int
	kind        string // message | reasoning | function_call | custom_tool_call
	id          string
	callID      string
	name        string
}

type textState struct {
	item streamItem
	text strings.Builder
}

type thinkState struct {
	item streamItem
	text strings.Builder
}

type toolState struct {
	item   streamItem
	args   strings.Builder
	custom bool
}

// StreamEncoder 把 IR 流式事件写成 Responses API 事件流。
type StreamEncoder struct {
	w       io.Writer
	flush   func()
	req     *ir.Request
	custom  map[string]bool
	id      string
	created int64
	started bool
	done    bool

	nextIndex int
	items     []streamItem
	text      *textState
	think     *thinkState
	tools     map[int]*toolState
	toolOrder []*toolState
	usage     ir.Usage
}

// NewStreamEncoder 创建 Responses 流式编码器。
func NewStreamEncoder(w io.Writer, flush func(), req *ir.Request) *StreamEncoder {
	return &StreamEncoder{
		w: w, flush: flush, req: req, custom: customToolNames(req),
		id: newID("resp_"), created: time.Now().Unix(),
		tools: make(map[int]*toolState),
	}
}

// ResponseID 返回本次响应的 resp_ id。
func (e *StreamEncoder) ResponseID() string { return e.id }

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
		if err := e.ensureText(); err != nil {
			return err
		}
		e.text.text.WriteString(ev.Text)
		return e.emit("response.output_text.delta", map[string]any{
			"item_id": e.text.item.id, "output_index": e.text.item.outputIndex,
			"content_index": 0, "delta": ev.Text,
		})
	case ir.EventThinkDelta:
		if err := e.start(); err != nil {
			return err
		}
		if err := e.ensureThink(); err != nil {
			return err
		}
		e.think.text.WriteString(ev.Text)
		return e.emit("response.reasoning_summary_text.delta", map[string]any{
			"item_id": e.think.item.id, "output_index": e.think.item.outputIndex,
			"summary_index": 0, "delta": ev.Text,
		})
	case ir.EventToolDelta:
		if err := e.start(); err != nil {
			return err
		}
		st, err := e.ensureTool(ev)
		if err != nil {
			return err
		}
		if ev.ArgsDelta == "" {
			return nil
		}
		st.args.WriteString(ev.ArgsDelta)
		if st.custom {
			// custom tool 的输入是自由文本，等完整参数 JSON 到齐后一次性输出。
			return nil
		}
		return e.emit("response.function_call_arguments.delta", map[string]any{
			"item_id": st.item.id, "output_index": st.item.outputIndex, "delta": ev.ArgsDelta,
		})
	case ir.EventUsage:
		if ev.Usage != nil {
			e.usage = *ev.Usage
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

// Close 在上游没有显式 done 事件时补全完成序列。
func (e *StreamEncoder) Close() error {
	if e.done {
		return nil
	}
	return e.finish(ir.FinishStop)
}

// StoredMessages 汇总本次响应，供 Responses 会话状态保存。
func (e *StreamEncoder) StoredMessages() []ir.Message {
	if len(e.items) == 0 {
		return nil
	}
	msg := ir.Message{Role: ir.RoleAssistant}
	for _, item := range e.items {
		switch item.kind {
		case "reasoning":
			if e.think != nil {
				msg.Parts = append(msg.Parts, ir.Part{Kind: ir.PartThinking, Text: e.think.text.String()})
			}
		case "message":
			if e.text != nil {
				msg.Parts = append(msg.Parts, ir.Part{Kind: ir.PartText, Text: e.text.text.String()})
			}
		case "function_call", "custom_tool_call":
			for _, st := range e.toolOrder {
				if st.item.id != item.id {
					continue
				}
				input := json.RawMessage(st.args.String())
				if st.custom {
					input = synthesizeCustomInput(customInput(input))
				} else if len(input) == 0 || !json.Valid(input) {
					input = json.RawMessage(`{}`)
				}
				msg.Parts = append(msg.Parts, ir.Part{
					Kind: ir.PartToolUse, ToolCallID: item.callID, ToolName: item.name, Input: input,
				})
			}
		}
	}
	if len(msg.Parts) == 0 {
		return nil
	}
	return []ir.Message{msg}
}

func (e *StreamEncoder) start() error {
	if e.started {
		return nil
	}
	e.started = true
	resp := e.responseObject("in_progress", []any{}, nil)
	if err := e.emit("response.created", map[string]any{"response": resp}); err != nil {
		return err
	}
	return e.emit("response.in_progress", map[string]any{"response": e.responseObject("in_progress", []any{}, nil)})
}

func (e *StreamEncoder) ensureText() error {
	if e.text != nil {
		return nil
	}
	item := e.createItem("message")
	e.text = &textState{item: item}
	if err := e.emit("response.output_item.added", map[string]any{
		"output_index": item.outputIndex,
		"item": map[string]any{
			"id": item.id, "type": "message", "role": "assistant",
			"status": "in_progress", "content": []any{},
		},
	}); err != nil {
		return err
	}
	return e.emit("response.content_part.added", map[string]any{
		"item_id": item.id, "output_index": item.outputIndex, "content_index": 0,
		"part": map[string]any{"type": "output_text", "text": "", "annotations": []any{}},
	})
}

func (e *StreamEncoder) ensureThink() error {
	if e.think != nil {
		return nil
	}
	item := e.createItem("reasoning")
	e.think = &thinkState{item: item}
	return e.emit("response.output_item.added", map[string]any{
		"output_index": item.outputIndex,
		"item": map[string]any{
			"id": item.id, "type": "reasoning", "summary": []any{}, "status": "in_progress",
		},
	})
}

func (e *StreamEncoder) ensureTool(ev ir.Event) (*toolState, error) {
	if st, ok := e.tools[ev.ToolIndex]; ok {
		return st, nil
	}
	kind := "function_call"
	if e.custom[ev.ToolName] {
		kind = "custom_tool_call"
	}
	item := e.createItem(kind)
	item.callID = ev.ToolCallID
	item.name = ev.ToolName
	st := &toolState{item: item, custom: kind == "custom_tool_call"}
	e.tools[ev.ToolIndex] = st
	e.toolOrder = append(e.toolOrder, st)

	added := map[string]any{
		"id": item.id, "type": kind, "call_id": item.callID, "name": item.name,
		"status": "in_progress",
	}
	if st.custom {
		added["input"] = ""
	} else {
		added["arguments"] = ""
	}
	return st, e.emit("response.output_item.added", map[string]any{
		"output_index": item.outputIndex, "item": added,
	})
}

func (e *StreamEncoder) createItem(kind string) streamItem {
	prefix := "msg_"
	switch kind {
	case "reasoning":
		prefix = "rs_"
	case "function_call":
		prefix = "fc_"
	case "custom_tool_call":
		prefix = "ctc_"
	}
	item := streamItem{outputIndex: e.nextIndex, kind: kind, id: newID(prefix)}
	e.nextIndex++
	e.items = append(e.items, item)
	return item
}

func (e *StreamEncoder) finish(reason string) error {
	if err := e.start(); err != nil {
		return err
	}

	output := make([]any, 0, len(e.items))
	for _, item := range e.items {
		var completed any
		switch item.kind {
		case "message":
			if e.text == nil {
				continue
			}
			text := e.text.text.String()
			if err := e.emit("response.output_text.done", map[string]any{
				"item_id": item.id, "output_index": item.outputIndex,
				"content_index": 0, "text": text,
			}); err != nil {
				return err
			}
			part := map[string]any{"type": "output_text", "text": text, "annotations": []any{}}
			if err := e.emit("response.content_part.done", map[string]any{
				"item_id": item.id, "output_index": item.outputIndex,
				"content_index": 0, "part": part,
			}); err != nil {
				return err
			}
			completed = map[string]any{
				"id": item.id, "type": "message", "role": "assistant", "status": "completed",
				"content": []any{part},
			}
		case "reasoning":
			if e.think == nil {
				continue
			}
			text := e.think.text.String()
			if err := e.emit("response.reasoning_summary_text.done", map[string]any{
				"item_id": item.id, "output_index": item.outputIndex,
				"summary_index": 0, "text": text,
			}); err != nil {
				return err
			}
			completed = map[string]any{
				"id": item.id, "type": "reasoning", "status": "completed",
				"summary": []any{map[string]string{"type": "summary_text", "text": text}},
			}
		case "function_call", "custom_tool_call":
			st := e.toolFor(item.id)
			if st == nil {
				continue
			}
			if st.custom {
				input := customInput(json.RawMessage(st.args.String()))
				if input != "" {
					if err := e.emit("response.custom_tool_call_input.delta", map[string]any{
						"item_id": item.id, "output_index": item.outputIndex, "delta": input,
					}); err != nil {
						return err
					}
				}
				if err := e.emit("response.custom_tool_call_input.done", map[string]any{
					"item_id": item.id, "output_index": item.outputIndex, "input": input,
				}); err != nil {
					return err
				}
				completed = map[string]any{
					"id": item.id, "type": "custom_tool_call", "call_id": item.callID,
					"name": item.name, "input": input, "status": "completed",
				}
			} else {
				args := st.args.String()
				if args == "" {
					args = "{}"
				}
				if err := e.emit("response.function_call_arguments.done", map[string]any{
					"item_id": item.id, "output_index": item.outputIndex, "arguments": args,
				}); err != nil {
					return err
				}
				completed = map[string]any{
					"id": item.id, "type": "function_call", "call_id": item.callID,
					"name": item.name, "arguments": args, "status": "completed",
				}
			}
		default:
			continue
		}
		if err := e.emit("response.output_item.done", map[string]any{
			"output_index": item.outputIndex, "item": completed,
		}); err != nil {
			return err
		}
		output = append(output, completed)
	}

	resp := e.responseObject("completed", output, usageMap(e.usage.Normalize()))
	if reason == ir.FinishMaxTokens {
		resp["status"] = "incomplete"
		resp["incomplete_details"] = map[string]string{"reason": "max_output_tokens"}
	}
	if err := e.emit("response.completed", map[string]any{"response": resp}); err != nil {
		return err
	}
	e.done = true
	return nil
}

func (e *StreamEncoder) toolFor(id string) *toolState {
	for _, st := range e.toolOrder {
		if st.item.id == id {
			return st
		}
	}
	return nil
}

func (e *StreamEncoder) responseObject(status string, output []any, usage map[string]any) map[string]any {
	obj := map[string]any{
		"id": e.id, "object": "response", "created_at": e.created,
		"status": status, "model": e.req.ClientModel, "output": output,
	}
	if usage != nil {
		obj["usage"] = usage
	}
	return obj
}

func (e *StreamEncoder) emit(event string, payload map[string]any) error {
	payload["type"] = event
	data, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	if _, err := fmt.Fprintf(e.w, "event: %s\ndata: %s\n\n", event, data); err != nil {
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
