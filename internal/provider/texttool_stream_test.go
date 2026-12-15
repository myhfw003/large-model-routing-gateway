package provider

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/myhfw003/large-model-routing-gateway/internal/protocol/ir"
)

// sseChunks 把正文切成 SSE 增量：每段一条 data 行，最后 [DONE]。
func sseChunks(chunks []string, finish string) string {
	var b strings.Builder
	for _, c := range chunks {
		payload, _ := json.Marshal(map[string]any{
			"choices": []any{map[string]any{"delta": map[string]any{"content": c}}},
		})
		b.WriteString("data: ")
		b.Write(payload)
		b.WriteString("\n\n")
	}
	payload, _ := json.Marshal(map[string]any{
		"choices": []any{map[string]any{"delta": map[string]any{}, "finish_reason": finish}},
	})
	b.WriteString("data: ")
	b.Write(payload)
	b.WriteString("\n\ndata: [DONE]\n\n")
	return b.String()
}

func streamServer(t *testing.T, body string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// collect 把流式事件收成便于断言的形状。
type collected struct {
	text       strings.Builder
	toolEvents []ir.Event
	finish     string
	err        error
}

func collectStream(t *testing.T, reg *Registry, up *Upstream, req *ir.Request) collected {
	t.Helper()
	ch, err := reg.ChatStream(t.Context(), up, req)
	if err != nil {
		t.Fatalf("ChatStream: %v", err)
	}
	var c collected
	for ev := range ch {
		switch ev.Kind {
		case ir.EventTextDelta:
			c.text.WriteString(ev.Text)
		case ir.EventToolDelta:
			c.toolEvents = append(c.toolEvents, ev)
		case ir.EventDone:
			c.finish = ev.FinishReason
		case ir.EventError:
			c.err = ev.Err
		}
	}
	return c
}

func textToolRequest() *ir.Request {
	req := sampleRequest()
	req.Tools = editTools()
	req.Messages = []ir.Message{{Role: ir.RoleUser, Parts: []ir.Part{{Kind: ir.PartText, Text: "改一下"}}}}
	return req
}

// TestStreamConvertsTextToolCall 验证流式正文里的文本形态工具调用被转成结构化调用。
//
// 增量特意在标记中间切开（"mini" | "max"），模拟真实的分片到达顺序。
func TestStreamConvertsTextToolCall(t *testing.T) {
	srv := streamServer(t, sseChunks([]string{
		"我先改这个文件。]<]" + zw + "mini",
		"max[>[<invoke name=\"Edit\">]<]" + zw + "minim",
		"ax[>[<replace_all>false]<]" + zw + "minimax[>[</file_path>/a/b/Tags.cs]<]" + zw + "minimax[>[</file_path>]<]" + zw + "minimax[>[<old_string>    /// <summary>旧。</summary>\n    public bool A => B.C;\n]<]" + zw,
		"minimax[>[</old_string>]<]" + zw + "minimax[>[<new_string>    public bool A => B.D;\n]<]" + zw + "minimax[>[</new_string>]<]" + zw + "minimax[>[",
	}, "stop"))

	reg := newTestRegistry(t, srv.URL)
	up := &Upstream{Provider: "deepseek", BaseURL: srv.URL, APIKey: "sk-test", Model: "m", TextToolCall: true}
	c := collectStream(t, reg, up, textToolRequest())

	if c.err != nil {
		t.Fatalf("流式错误: %v", c.err)
	}
	if c.text.String() != "我先改这个文件。" {
		t.Errorf("正文 = %q，期望只保留标记之前的说明", c.text.String())
	}
	if c.finish != ir.FinishToolUse {
		t.Errorf("结束原因 = %q，期望 %q", c.finish, ir.FinishToolUse)
	}
	if len(c.toolEvents) != 1 {
		t.Fatalf("工具调用事件数 = %d，期望 1", len(c.toolEvents))
	}
	ev := c.toolEvents[0]
	if ev.ToolName != "Edit" || !strings.HasPrefix(ev.ToolCallID, "call_") {
		t.Errorf("工具事件 = %+v，期望 Edit 与合成的调用 ID", ev)
	}
	var args map[string]any
	if err := json.Unmarshal([]byte(ev.ArgsDelta), &args); err != nil {
		t.Fatalf("参数不是合法 JSON: %v（%s）", err, ev.ArgsDelta)
	}
	if args["file_path"] != "/a/b/Tags.cs" {
		t.Errorf("file_path = %v", args["file_path"])
	}
	if args["old_string"] != "    /// <summary>旧。</summary>\n    public bool A => B.C;\n" {
		t.Errorf("old_string = %q", args["old_string"])
	}
	if args["new_string"] != "    public bool A => B.D;\n" {
		t.Errorf("new_string = %q", args["new_string"])
	}
	if b, ok := args["replace_all"].(bool); !ok || b {
		t.Errorf("replace_all = %v，期望布尔 false", args["replace_all"])
	}
}

// TestStreamTextToolCallOff 验证开关关闭时行为不变：正文原样转发。
func TestStreamTextToolCallOff(t *testing.T) {
	sample := sampleTags()
	srv := streamServer(t, sseChunks([]string{sample}, "stop"))
	reg := newTestRegistry(t, srv.URL)
	up := &Upstream{Provider: "deepseek", BaseURL: srv.URL, APIKey: "sk-test", Model: "m"}
	c := collectStream(t, reg, up, textToolRequest())
	if c.text.String() != sample {
		t.Errorf("关闭开关时正文应原样转发")
	}
	if len(c.toolEvents) != 0 || c.finish != ir.FinishStop {
		t.Errorf("关闭开关时不应有工具调用：events=%d finish=%q", len(c.toolEvents), c.finish)
	}
}

// TestStreamNormalTextUnaffected 验证普通正文不受影响。
//
// 包括「正文里提到 <invoke name="Edit">」这种最容易误判的情况：没有特殊标记，
// 就不是文本形态工具调用，必须逐字原样转发。
func TestStreamNormalTextUnaffected(t *testing.T) {
	cases := map[string]string{
		"普通回答":          "好的，我已经改完了。",
		"提到工具名标签":       "上游有时会吐出 <invoke name=\"Edit\"> 这样的文本。",
		"只有标记没有工具名":     "]<]" + zw + "minimax[>[ 这是一段带标记的普通文本",
		"提到 minimax 单词": "minimax 这个词单独出现不算标记，<invoke name=\"Edit\"> 也不算。",
	}
	for name, text := range cases {
		t.Run(name, func(t *testing.T) {
			srv := streamServer(t, sseChunks([]string{text[:len(text)/2], text[len(text)/2:]}, "stop"))
			reg := newTestRegistry(t, srv.URL)
			up := &Upstream{Provider: "deepseek", BaseURL: srv.URL, APIKey: "sk-test", Model: "m", TextToolCall: true}
			c := collectStream(t, reg, up, textToolRequest())
			if c.text.String() != text {
				t.Errorf("正文 = %q，期望原样 %q", c.text.String(), text)
			}
			if len(c.toolEvents) != 0 || c.finish != ir.FinishStop {
				t.Errorf("不应转换：events=%d finish=%q", len(c.toolEvents), c.finish)
			}
		})
	}
}

// TestStreamStructuredToolCallWins 验证上游已给结构化工具调用时不再转换正文。
func TestStreamStructuredToolCallWins(t *testing.T) {
	body := "data: " + `{"choices":[{"delta":{"content":"` + "]<]minimax[>[<invoke name=\"Edit\">" + `"}}]}` + "\n\n" +
		"data: " + `{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"c1","type":"function","function":{"name":"Edit","arguments":"{\"file_path\":\"/a\"}"}}]}}]}` + "\n\n" +
		"data: " + `{"choices":[{"delta":{},"finish_reason":"tool_calls"}]}` + "\n\ndata: [DONE]\n\n"
	srv := streamServer(t, body)
	reg := newTestRegistry(t, srv.URL)
	up := &Upstream{Provider: "deepseek", BaseURL: srv.URL, APIKey: "sk-test", Model: "m", TextToolCall: true}
	c := collectStream(t, reg, up, textToolRequest())
	if len(c.toolEvents) != 1 || c.toolEvents[0].ToolCallID != "c1" {
		t.Fatalf("应只有上游自己的工具调用，实际 %+v", c.toolEvents)
	}
	if c.finish != ir.FinishToolUse {
		t.Errorf("结束原因 = %q", c.finish)
	}
}

// TestStreamUndeclaredToolNotConverted 验证未声明的工具不被转换。
func TestStreamUndeclaredToolNotConverted(t *testing.T) {
	text := "]<]" + zw + "minimax[>[<invoke name=\"Bash\">]<]" + zw + "minimax[>[<command>ls</command>]"
	srv := streamServer(t, sseChunks([]string{text}, "stop"))
	reg := newTestRegistry(t, srv.URL)
	up := &Upstream{Provider: "deepseek", BaseURL: srv.URL, APIKey: "sk-test", Model: "m", TextToolCall: true}
	c := collectStream(t, reg, up, textToolRequest())
	if len(c.toolEvents) != 0 || c.text.String() != text {
		t.Errorf("未声明的工具不应转换：events=%d text=%q", len(c.toolEvents), c.text.String())
	}
}

// TestChatNonStreamConvertsTextToolCall 验证非流式响应同样会转换。
func TestChatNonStreamConvertsTextToolCall(t *testing.T) {
	sample := sampleEngine()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		out, _ := json.Marshal(map[string]any{
			"choices": []any{map[string]any{
				"message":       map[string]any{"content": sample},
				"finish_reason": "stop",
			}},
			"usage": map[string]any{"prompt_tokens": 10, "completion_tokens": 5},
		})
		w.Write(out)
	}))
	defer srv.Close()

	reg := newTestRegistry(t, srv.URL)
	req := textToolRequest()
	up := &Upstream{Provider: "deepseek", BaseURL: srv.URL, APIKey: "sk-test", Model: "m", TextToolCall: true}
	resp, err := reg.Chat(t.Context(), up, req)
	if err != nil {
		t.Fatalf("Chat: %v", err)
	}
	if resp.FinishReason != ir.FinishToolUse {
		t.Errorf("结束原因 = %q，期望 %q", resp.FinishReason, ir.FinishToolUse)
	}
	var tool *ir.Part
	for i := range resp.Messages[0].Parts {
		if resp.Messages[0].Parts[i].Kind == ir.PartToolUse {
			tool = &resp.Messages[0].Parts[i]
		}
	}
	if tool == nil {
		t.Fatalf("应有一个结构化工具调用，实际 %+v", resp.Messages[0].Parts)
	}
	if tool.ToolName != "Edit" || !strings.HasPrefix(tool.ToolCallID, "call_") {
		t.Errorf("工具调用 = %+v", *tool)
	}
	var args map[string]any
	if err := json.Unmarshal(tool.Input, &args); err != nil {
		t.Fatalf("参数不是合法 JSON: %v", err)
	}
	if !strings.HasSuffix(args["file_path"].(string), "SimulationEngine.cs") {
		t.Errorf("file_path = %v", args["file_path"])
	}
}

// TestChatNonStreamTextToolCallOff 验证开关关闭时非流式响应不变。
func TestChatNonStreamTextToolCallOff(t *testing.T) {
	sample := sampleEngine()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		out, _ := json.Marshal(map[string]any{
			"choices": []any{map[string]any{
				"message":       map[string]any{"content": sample},
				"finish_reason": "stop",
			}},
		})
		w.Write(out)
	}))
	defer srv.Close()

	reg := newTestRegistry(t, srv.URL)
	up := &Upstream{Provider: "deepseek", BaseURL: srv.URL, APIKey: "sk-test", Model: "m"}
	resp, err := reg.Chat(t.Context(), up, textToolRequest())
	if err != nil {
		t.Fatalf("Chat: %v", err)
	}
	if resp.FinishReason != ir.FinishStop || len(resp.Messages[0].Parts) != 1 ||
		resp.Messages[0].Parts[0].Kind != ir.PartText || resp.Messages[0].Parts[0].Text != sample {
		t.Errorf("关闭开关时响应应原样：%+v", resp)
	}
}

// TestParseToolCallTextsVariants 覆盖解析器的几种变体。
func TestParseToolCallTextsVariants(t *testing.T) {
	m := "]<]" + zw + "minimax[>["
	t.Run("一次多个调用", func(t *testing.T) {
		text := m + `<invoke name="Edit"><file_path>/a</file_path></invoke>` + m +
			`<invoke name="Edit"><file_path>/b</file_path></invoke>`
		calls, ok := parseToolCallTexts(text, editTools())
		if !ok || len(calls) != 2 {
			t.Fatalf("调用数 = %d ok=%v，期望 2", len(calls), ok)
		}
		if calls[0].Args["file_path"] != "/a" || calls[1].Args["file_path"] != "/b" {
			t.Errorf("参数 = %v / %v", calls[0].Args, calls[1].Args)
		}
	})
	t.Run("包裹标签收尾", func(t *testing.T) {
		text := m + `<function_calls><invoke name="Edit"><file_path>/a</file_path></invoke></function_calls>`
		calls, ok := parseToolCallTexts(text, editTools())
		if !ok || len(calls) != 1 || calls[0].Args["file_path"] != "/a" {
			t.Fatalf("calls=%+v ok=%v", calls, ok)
		}
	})
	t.Run("收尾标签写错成包裹标签", func(t *testing.T) {
		text := m + `<invoke name="Edit"><file_path>/a</invoke>`
		calls, ok := parseToolCallTexts(text, editTools())
		if !ok || len(calls) != 1 || calls[0].Args["file_path"] != "/a" {
			t.Fatalf("calls=%+v ok=%v", calls, ok)
		}
	})
	t.Run("parameter 标签", func(t *testing.T) {
		text := m + `<invoke name="Edit"><parameter name="file_path">/a</parameter><parameter name="replace_all">true</parameter></invoke>`
		calls, ok := parseToolCallTexts(text, editTools())
		if !ok || len(calls) != 1 || calls[0].Args["file_path"] != "/a" || calls[0].Args["replace_all"] != true {
			t.Fatalf("calls=%+v ok=%v", calls, ok)
		}
	})
	t.Run("没有标记不转换", func(t *testing.T) {
		if _, ok := parseToolCallTexts(`<invoke name="Edit"><file_path>/a</file_path></invoke>`, editTools()); ok {
			t.Error("没有 MiniMax 标记的正文不应转换")
		}
	})
	t.Run("没有声明参数不转换", func(t *testing.T) {
		if _, ok := parseToolCallTexts(m+`<invoke name="Edit"><command>ls</command></invoke>`, editTools()); ok {
			t.Error("参数都不在声明里时不应转换")
		}
	})
	t.Run("没有工具声明不转换", func(t *testing.T) {
		if _, ok := parseToolCallTexts(m+`<invoke name="Edit"><file_path>/a</file_path></invoke>`, nil); ok {
			t.Error("请求没有工具声明时不应转换")
		}
	})
}

// TestTextToolSnifferSplit 验证嗅探器在任意切分下都能认出来，且正常文本不被压住。
func TestTextToolSnifferSplit(t *testing.T) {
	t.Run("标记被拆开", func(t *testing.T) {
		sample := sampleTags()
		for _, size := range []int{1, 2, 3, 5, 7, 11} {
			s := newTextToolSniffer(editTools(), true)
			var out strings.Builder
			// 按字节切，但不在多字节字符中间切（真实增量不会拆字符）。
			for i := 0; i < len(sample); {
				j := min(i+size, len(sample))
				for j < len(sample) && !isRuneStart(sample[j]) {
					j++
				}
				out.WriteString(s.feed(sample[i:j]))
				i = j
			}
			// 收集模式下 flush 返回的是收集到的全文（供「不转换时原样交还」用），
			// 这里验证的是「标记与工具调用没有被转发出去」，所以不调 flush。
			if !s.collect {
				out.WriteString(s.flush())
			}
			if out.String() != "" {
				t.Errorf("size=%d：标记与工具调用不应转发，实际转发了 %q", size, out.String())
			}
			calls, ok := s.parse()
			if !ok || len(calls) != 1 || calls[0].Name != "Edit" {
				t.Errorf("size=%d：calls=%+v ok=%v", size, calls, ok)
			}
		}
	})
	t.Run("正常文本不被压住", func(t *testing.T) {
		s := newTextToolSniffer(editTools(), true)
		if got := s.feed("你好，"); got != "你好，" {
			t.Errorf("普通文本应立刻转发，实际 %q", got)
		}
		if got := s.feed("我先看看 <invoke name=\"Edit\"> 这个写法"); got != "我先看看 <invoke name=\"Edit\"> 这个写法" {
			t.Errorf("没有标记的正文应原样转发，实际 %q", got)
		}
		if got := s.flush(); got != "" {
			t.Errorf("flush 应为空，实际 %q", got)
		}
		if _, ok := s.parse(); ok {
			t.Error("不应进入收集模式")
		}
	})
	t.Run("标记之后不是工具名", func(t *testing.T) {
		s := newTextToolSniffer(editTools(), true)
		text := "]<]" + zw + "minimax[>[ 后面是普通文本"
		var out strings.Builder
		for i := 0; i < len(text); i++ {
			out.WriteString(s.feed(text[i : i+1]))
		}
		out.WriteString(s.flush())
		if out.String() != text {
			t.Errorf("应原样转发，实际 %q", out.String())
		}
	})
	t.Run("关闭开关", func(t *testing.T) {
		s := newTextToolSniffer(editTools(), false)
		if got := s.feed(sampleTags()); got != sampleTags() {
			t.Error("关闭时应原样转发")
		}
	})
}

func isRuneStart(b byte) bool { return b&0xC0 != 0x80 }
