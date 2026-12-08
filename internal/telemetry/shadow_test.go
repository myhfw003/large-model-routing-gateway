package telemetry

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/myhfw003/large-model-routing-gateway/internal/protocol/ir"
)

func TestShadowSampledBounds(t *testing.T) {
	if ShadowSampled("req-1", 0) {
		t.Error("ratio=0 不应抽样")
	}
	if !ShadowSampled("req-1", 1) {
		t.Error("ratio=1 应全部抽样")
	}
	if ShadowSampled("", 0.5) {
		t.Error("空 request_id 不应抽样（没有可复现的依据）")
	}
}

func TestShadowSampledDeterministicAndProportional(t *testing.T) {
	const n = 20000
	hits := 0
	for i := 0; i < n; i++ {
		id := "req-" + strings.Repeat("a", i%7) + string(rune('a'+i%26)) + itoa(i)
		first := ShadowSampled(id, 0.02)
		if first != ShadowSampled(id, 0.02) {
			t.Fatalf("同一 request_id 两次抽样结果不一致: %q", id)
		}
		if first {
			hits++
		}
	}
	ratio := float64(hits) / n
	if ratio < 0.012 || ratio > 0.028 {
		t.Errorf("抽样比例 = %.4f，期望接近 0.02", ratio)
	}
}

func itoa(i int) string {
	if i == 0 {
		return "0"
	}
	var b []byte
	for i > 0 {
		b = append([]byte{byte('0' + i%10)}, b...)
		i /= 10
	}
	return string(b)
}

func TestOutputFromResponse(t *testing.T) {
	resp := &ir.Response{
		Messages: []ir.Message{{Role: ir.RoleAssistant, Parts: []ir.Part{
			{Kind: ir.PartThinking, Text: "内部思考不参与评审"},
			{Kind: ir.PartText, Text: "先看文件"},
			{Kind: ir.PartToolUse, ToolCallID: "call_1", ToolName: "read_file", Input: json.RawMessage(`{"path":"a.go"}`)},
		}}},
		FinishReason: ir.FinishToolUse,
	}
	out := OutputFromResponse(resp)
	if out.Text != "先看文件" {
		t.Errorf("Text = %q", out.Text)
	}
	if out.FinishReason != ir.FinishToolUse {
		t.Errorf("FinishReason = %q", out.FinishReason)
	}
	if len(out.ToolCalls) != 1 || out.ToolCalls[0].Name != "read_file" || out.ToolCalls[0].Arguments != `{"path":"a.go"}` {
		t.Errorf("ToolCalls = %+v", out.ToolCalls)
	}
}

func TestOutputCollector(t *testing.T) {
	var c OutputCollector
	c.Write(ir.Event{Kind: ir.EventStart})
	c.Write(ir.Event{Kind: ir.EventTextDelta, Text: "你"})
	c.Write(ir.Event{Kind: ir.EventTextDelta, Text: "好"})
	c.Write(ir.Event{Kind: ir.EventToolDelta, ToolIndex: 1, ToolCallID: "call_b", ToolName: "b", ArgsDelta: `{"x":`})
	c.Write(ir.Event{Kind: ir.EventToolDelta, ToolIndex: 0, ToolCallID: "call_a", ToolName: "a", ArgsDelta: `{"y":1}`})
	c.Write(ir.Event{Kind: ir.EventToolDelta, ToolIndex: 1, ArgsDelta: `2}`})
	c.Write(ir.Event{Kind: ir.EventUsage, Usage: &ir.Usage{InputTokens: 3}})
	c.Write(ir.Event{Kind: ir.EventDone, FinishReason: ir.FinishToolUse})

	out := c.Output()
	if out.Text != "你好" {
		t.Errorf("Text = %q", out.Text)
	}
	if out.FinishReason != ir.FinishToolUse {
		t.Errorf("FinishReason = %q", out.FinishReason)
	}
	if len(out.ToolCalls) != 2 {
		t.Fatalf("ToolCalls 数量 = %d，期望 2", len(out.ToolCalls))
	}
	// 按首次出现的顺序输出，参数分片拼接完整。
	if out.ToolCalls[0].Name != "b" || out.ToolCalls[0].Arguments != `{"x":2}` {
		t.Errorf("第一个工具调用 = %+v", out.ToolCalls[0])
	}
	if out.ToolCalls[1].Name != "a" || out.ToolCalls[1].ID != "call_a" {
		t.Errorf("第二个工具调用 = %+v", out.ToolCalls[1])
	}
}

func TestRenderRequest(t *testing.T) {
	req := &ir.Request{
		System: []ir.Part{{Kind: ir.PartText, Text: "你是助手"}},
		Messages: []ir.Message{
			{Role: ir.RoleUser, Parts: []ir.Part{
				{Kind: ir.PartText, Text: "看看这张图"},
				{Kind: ir.PartImage, Data: []byte{1, 2, 3}},
			}},
			{Role: ir.RoleAssistant, Parts: []ir.Part{
				{Kind: ir.PartThinking, Text: "思考"},
				{Kind: ir.PartToolUse, ToolName: "read", Input: json.RawMessage(`{"p":"a"}`)},
			}},
			{Role: ir.RoleTool, Parts: []ir.Part{
				{Kind: ir.PartToolResult, ToolCallID: "call_1", Output: json.RawMessage(`"内容"`)},
			}},
		},
		Tools: []ir.Tool{{Name: "read", Description: "读文件", Parameters: json.RawMessage(`{"type":"object"}`)}},
	}

	prompt, tools, hash := RenderRequest(req, true)
	if len(prompt) != 4 {
		t.Fatalf("prompt 条数 = %d，期望 4（system + 3 条消息）", len(prompt))
	}
	if prompt[0].Role != "system" || prompt[0].Content != "你是助手" {
		t.Errorf("system = %+v", prompt[0])
	}
	if !strings.Contains(prompt[1].Content, "看看这张图") || !strings.Contains(prompt[1].Content, "[image]") {
		t.Errorf("user = %q", prompt[1].Content)
	}
	if strings.Contains(prompt[2].Content, "思考") {
		t.Errorf("thinking 不应进入评审内容: %q", prompt[2].Content)
	}
	if !strings.Contains(prompt[2].Content, "[tool_call read]") {
		t.Errorf("assistant = %q", prompt[2].Content)
	}
	if !strings.Contains(prompt[3].Content, "[tool_result call_1]") {
		t.Errorf("tool = %q", prompt[3].Content)
	}
	if len(tools) != 1 || tools[0].Name != "read" || tools[0].Parameters != `{"type":"object"}` {
		t.Errorf("tools = %+v", tools)
	}
	if len(hash) != 32 {
		t.Errorf("hash 长度 = %d，期望 32", len(hash))
	}

	// 同一请求的哈希稳定；不落内容时哈希不变。
	_, _, hash2 := RenderRequest(req, false)
	if hash2 != hash {
		t.Errorf("storeContent 不应影响哈希: %q vs %q", hash, hash2)
	}
	noPrompt, noTools, _ := RenderRequest(req, false)
	if noPrompt != nil || noTools != nil {
		t.Error("storeContent=false 时不应返回内容")
	}
}

func TestRenderRequestTruncates(t *testing.T) {
	req := &ir.Request{Messages: []ir.Message{{Role: ir.RoleUser, Parts: []ir.Part{
		{Kind: ir.PartText, Text: strings.Repeat("字", MaxPromptChars+50)},
	}}}}
	prompt, _, _ := RenderRequest(req, true)
	if len([]rune(prompt[0].Content)) > MaxPromptChars+50 {
		t.Errorf("超长内容未被截断: %d 字符", len([]rune(prompt[0].Content)))
	}
	if !strings.Contains(prompt[0].Content, "已截断") {
		t.Error("截断后应带标记")
	}

	long := strings.Repeat("字", MaxOutputChars+50)
	out := TruncateOutput(Output{Text: long, ToolCalls: []ToolCall{{Name: "t", Arguments: long}}})
	if len([]rune(out.Text)) > MaxOutputChars+50 || !strings.Contains(out.Text, "已截断") {
		t.Error("输出文本应被截断并带标记")
	}
	if !strings.Contains(out.ToolCalls[0].Arguments, "已截断") {
		t.Error("工具入参应被截断并带标记")
	}
}

func TestShadowLoggerWritesJSONL(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nested", "shadow.jsonl")
	logger, err := NewShadowLogger(path)
	if err != nil {
		t.Fatalf("NewShadowLogger: %v", err)
	}
	if logger.Path() != path {
		t.Errorf("Path = %q", logger.Path())
	}
	for i := 0; i < 2; i++ {
		if err := logger.Log(ShadowRecord{RequestID: "req-" + itoa(i), Status: ShadowOK}); err != nil {
			t.Fatalf("Log: %v", err)
		}
	}
	if err := logger.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读文件: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) != 2 {
		t.Fatalf("行数 = %d，期望 2", len(lines))
	}
	var rec ShadowRecord
	if err := json.Unmarshal([]byte(lines[1]), &rec); err != nil {
		t.Fatalf("不是 JSON: %v", err)
	}
	if rec.RequestID != "req-1" || rec.Status != ShadowOK || rec.TS.IsZero() {
		t.Errorf("记录 = %+v", rec)
	}

	// nil logger 是空操作。
	var nilLogger *ShadowLogger
	if err := nilLogger.Log(ShadowRecord{}); err != nil {
		t.Errorf("nil logger Log: %v", err)
	}
	if err := nilLogger.Close(); err != nil {
		t.Errorf("nil logger Close: %v", err)
	}
	if nilLogger.Path() != "" {
		t.Error("nil logger Path 应为空")
	}
}
