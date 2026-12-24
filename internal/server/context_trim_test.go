package server

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/myhfw003/large-model-routing-gateway/internal/config"
	"github.com/myhfw003/large-model-routing-gateway/internal/protocol/ir"
	"github.com/myhfw003/large-model-routing-gateway/internal/token"
)

func TestTrimForContextDropsOldestTurns(t *testing.T) {
	cfg := &config.Config{Models: []config.ModelConfig{{
		ID: "m1", Provider: "p", Tier: config.TierStrong, ContextLimit: 1000,
	}}}
	req := &ir.Request{
		Protocol: "chat",
		System:   []ir.Part{{Kind: ir.PartText, Text: "系统提示"}},
		Params:   ir.GenParams{MaxOutputTokens: 100},
	}
	for i := 0; i < 10; i++ {
		req.Messages = append(req.Messages, ir.Message{
			Role:  ir.RoleUser,
			Parts: []ir.Part{{Kind: ir.PartText, Text: strings.Repeat("问", 200)}},
		})
	}
	before := token.EstimateRequest(req)

	srv := &Server{}
	dropped := srv.trimForContext(req, cfg)
	if dropped == 0 {
		t.Fatal("应裁剪部分历史")
	}
	if got := token.EstimateRequest(req); got > 900 {
		t.Errorf("裁剪后估算 %d，应低于预算 900（裁剪前 %d）", got, before)
	}
	if len(req.System) != 1 {
		t.Error("system 不得被裁剪")
	}
	if !strings.HasPrefix(req.Messages[len(req.Messages)-1].Parts[0].Text, "问") {
		t.Error("最后一条消息应保留")
	}
	found := false
	for _, a := range req.Absorbed {
		if strings.HasPrefix(a, "context_trimmed:") {
			found = true
		}
	}
	if !found {
		t.Errorf("Absorbed 应记录裁剪动作: %v", req.Absorbed)
	}
}

func TestTrimForContextDropsOrphanToolMessages(t *testing.T) {
	cfg := &config.Config{Models: []config.ModelConfig{{
		ID: "m1", Provider: "p", Tier: config.TierStrong, ContextLimit: 500,
	}}}
	req := &ir.Request{
		Protocol: "chat",
		Params:   ir.GenParams{MaxOutputTokens: 50},
		Messages: []ir.Message{
			{Role: ir.RoleUser, Parts: []ir.Part{{Kind: ir.PartText, Text: strings.Repeat("旧", 300)}}},
			{Role: ir.RoleAssistant, Parts: []ir.Part{{Kind: ir.PartToolUse, ToolCallID: "t1", ToolName: "read"}}},
			{Role: ir.RoleTool, Parts: []ir.Part{{Kind: ir.PartToolResult, ToolCallID: "t1", Output: []byte(`"x"`)}}},
			{Role: ir.RoleUser, Parts: []ir.Part{{Kind: ir.PartText, Text: strings.Repeat("新", 100)}}},
		},
	}

	srv := &Server{}
	srv.trimForContext(req, cfg)
	if len(req.Messages) == 0 {
		t.Fatal("不应清空消息")
	}
	if req.Messages[0].Role == ir.RoleTool {
		t.Error("裁剪后不应以孤立的 tool 消息开头")
	}
	if req.Messages[len(req.Messages)-1].Role != ir.RoleUser {
		t.Error("最后一条 user 消息应保留")
	}
}

func TestTrimForContextNoopWhenFits(t *testing.T) {
	cfg := &config.Config{Models: []config.ModelConfig{{
		ID: "m1", Provider: "p", Tier: config.TierStrong, ContextLimit: 100000,
	}}}
	req := &ir.Request{
		Protocol: "chat",
		Messages: []ir.Message{{Role: ir.RoleUser, Parts: []ir.Part{{Kind: ir.PartText, Text: "hi"}}}},
	}
	if dropped := (&Server{}).trimForContext(req, cfg); dropped != 0 {
		t.Errorf("未超限不应裁剪，实际裁剪 %d", dropped)
	}
	if len(req.Absorbed) != 0 {
		t.Errorf("未裁剪不应写 Absorbed: %v", req.Absorbed)
	}
}

// Anthropic 协议把 tool_result 装在 user 消息里：裁剪点落在这类消息上时，
// 不能把孤立的工具结果（或失去上文的 assistant）留在历史开头，否则上游 400
// 「Messages with role 'tool' must be a response to a preceding message with
// 'tool_calls'」/「tool result's tool id(...) not found」。
// 2026-12-22 247 上 70 条这样的 400 就是裁剪点落在工具结果上造成的。
func TestTrimForContextNoLeadingOrphanToolResult(t *testing.T) {
	cfg := &config.Config{Models: []config.ModelConfig{{
		ID: "m1", Provider: "p", Tier: config.TierStrong, ContextLimit: 2000,
	}}}
	big := strings.Repeat("旧", 2500)
	req := &ir.Request{
		Protocol: "messages",
		Params:   ir.GenParams{MaxOutputTokens: 100},
		Messages: []ir.Message{
			{Role: ir.RoleUser, Parts: []ir.Part{{Kind: ir.PartText, Text: big}}},
			{Role: ir.RoleAssistant, Parts: []ir.Part{{Kind: ir.PartToolUse, ToolCallID: "t1", ToolName: "read", Input: json.RawMessage(`{"p":"a"}`)}}},
			{Role: ir.RoleUser, Parts: []ir.Part{{Kind: ir.PartToolResult, ToolCallID: "t1", Output: json.RawMessage(`"ok"`)}}},
			{Role: ir.RoleAssistant, Parts: []ir.Part{{Kind: ir.PartText, Text: "看到结果"}}},
			{Role: ir.RoleUser, Parts: []ir.Part{{Kind: ir.PartText, Text: strings.Repeat("新", 1500)}}},
		},
	}

	dropped := (&Server{}).trimForContext(req, cfg)
	if dropped == 0 {
		t.Fatal("应裁剪部分历史")
	}
	if len(req.Messages) == 0 {
		t.Fatal("不应清空消息")
	}
	first := req.Messages[0]
	if first.Role != ir.RoleUser {
		t.Errorf("裁剪后首条应为 user，实际 %q", first.Role)
	}
	for _, p := range first.Parts {
		if p.Kind == ir.PartToolResult {
			t.Errorf("裁剪后开头仍是孤立的工具结果: %+v", first.Parts)
		}
	}
	if got := token.EstimateRequest(req); got > 1900 {
		t.Errorf("裁剪后估算 %d，应低于预算 1900", got)
	}
}

// 混有正文的 user 消息（tool_result + text）只丢工具结果部分，正文保留。
func TestTrimForContextDropsOrphanToolResultKeepsText(t *testing.T) {
	cfg := &config.Config{Models: []config.ModelConfig{{
		ID: "m1", Provider: "p", Tier: config.TierStrong, ContextLimit: 2000,
	}}}
	req := &ir.Request{
		Protocol: "messages",
		Params:   ir.GenParams{MaxOutputTokens: 100},
		Messages: []ir.Message{
			{Role: ir.RoleUser, Parts: []ir.Part{{Kind: ir.PartText, Text: strings.Repeat("旧", 2500)}}},
			{Role: ir.RoleAssistant, Parts: []ir.Part{{Kind: ir.PartToolUse, ToolCallID: "t1", ToolName: "read", Input: json.RawMessage(`{}`)}}},
			{Role: ir.RoleUser, Parts: []ir.Part{
				{Kind: ir.PartToolResult, ToolCallID: "t1", Output: json.RawMessage(`"ok"`)},
				{Kind: ir.PartText, Text: strings.Repeat("留", 500)},
			}},
		},
	}

	(&Server{}).trimForContext(req, cfg)
	if len(req.Messages) == 0 {
		t.Fatal("不应清空消息")
	}
	first := req.Messages[0]
	if first.Role != ir.RoleUser || len(first.Parts) != 1 || first.Parts[0].Kind != ir.PartText {
		t.Errorf("应只保留正文部分，实际 %+v", first)
	}
}

// 超预算时先压缩旧的工具结果（保留头尾），不丢消息；配对仍然完整。
func TestTrimForContextCompressesToolResultsBeforeDropping(t *testing.T) {
	cfg := &config.Config{Models: []config.ModelConfig{{
		ID: "m1", Provider: "p", Tier: config.TierStrong, ContextLimit: 4000,
	}}}
	huge := `"` + strings.Repeat("a", 60000) + `"`
	req := &ir.Request{
		Protocol: "messages",
		Params:   ir.GenParams{MaxOutputTokens: 100},
		System:   []ir.Part{{Kind: ir.PartText, Text: "系统提示"}},
		Messages: []ir.Message{
			{Role: ir.RoleUser, Parts: []ir.Part{{Kind: ir.PartText, Text: "开始"}}},
			{Role: ir.RoleAssistant, Parts: []ir.Part{{Kind: ir.PartToolUse, ToolCallID: "t1", ToolName: "read", Input: json.RawMessage(`{"p":"a"}`)}}},
			{Role: ir.RoleUser, Parts: []ir.Part{{Kind: ir.PartToolResult, ToolCallID: "t1", Output: json.RawMessage(huge)}}},
			{Role: ir.RoleAssistant, Parts: []ir.Part{{Kind: ir.PartText, Text: "好"}}},
			{Role: ir.RoleUser, Parts: []ir.Part{{Kind: ir.PartText, Text: "继续"}}},
		},
	}
	before := token.EstimateRequest(req)
	if before <= 3900 {
		t.Fatalf("构造的请求应超预算，实际估算 %d", before)
	}

	(&Server{}).trimForContext(req, cfg)
	if len(req.Messages) != 5 {
		t.Errorf("只压缩不丢消息时应保留 5 条，实际 %d", len(req.Messages))
	}
	if got := token.EstimateRequest(req); got > 3900 {
		t.Errorf("压缩后估算 %d，应低于预算 3900", got)
	}
	// 配对完整：assistant tool_calls 后面紧跟同一 id 的 tool_result。
	if req.Messages[1].Parts[0].ToolCallID != "t1" || req.Messages[2].Parts[0].ToolCallID != "t1" {
		t.Errorf("工具调用配对被破坏: %+v / %+v", req.Messages[1], req.Messages[2])
	}
	out := string(req.Messages[2].Parts[0].Output)
	if !strings.Contains(out, "旧工具结果已压缩") {
		t.Errorf("工具结果应被压缩，实际长度 %d", len(out))
	}
	compressed, trimmed := false, false
	for _, a := range req.Absorbed {
		if strings.HasPrefix(a, "context_compressed:") {
			compressed = true
		}
		if strings.HasPrefix(a, "context_trimmed:") {
			trimmed = true
		}
	}
	if !compressed || trimmed {
		t.Errorf("应只记录压缩不记录丢弃: %v", req.Absorbed)
	}
}

// 软阈值：上下文还远没到上限（约 30%），只要超过 compress_ratio 就把旧工具结果
// 压短——长会话里工具结果占内容九成，不主动压每轮都要按全量扣订阅窗口。
// 最近 keep_recent_messages 条里的工具结果保持原样。
func TestTrimForContextProactiveCompression(t *testing.T) {
	cfg := &config.Config{
		Models:  []config.ModelConfig{{ID: "m1", Provider: "p", Tier: config.TierStrong, ContextLimit: 20000}},
		Context: config.ContextConfig{CompressRatio: 0.30, KeepRecentMessages: 2},
	}
	huge := `"` + strings.Repeat("a", 30000) + `"` // ~7500 token，上限 20000 的 37%
	req := &ir.Request{
		Protocol: "messages",
		Params:   ir.GenParams{MaxOutputTokens: 100},
		Messages: []ir.Message{
			{Role: ir.RoleUser, Parts: []ir.Part{{Kind: ir.PartText, Text: "开始"}}},
			{Role: ir.RoleAssistant, Parts: []ir.Part{{Kind: ir.PartToolUse, ToolCallID: "t1", ToolName: "read", Input: json.RawMessage(`{}`)}}},
			{Role: ir.RoleUser, Parts: []ir.Part{{Kind: ir.PartToolResult, ToolCallID: "t1", Output: json.RawMessage(huge)}}},
			{Role: ir.RoleAssistant, Parts: []ir.Part{{Kind: ir.PartText, Text: "好"}}},
			{Role: ir.RoleUser, Parts: []ir.Part{{Kind: ir.PartText, Text: "继续"}}},
		},
	}
	before := token.EstimateRequest(req)
	if before >= 19000 {
		t.Fatalf("构造的请求应未超上限但超过软阈值，实际估算 %d", before)
	}

	(&Server{}).trimForContext(req, cfg)
	if len(req.Messages) != 5 {
		t.Errorf("压缩阶段不应丢消息，实际 %d 条", len(req.Messages))
	}
	if got := token.EstimateRequest(req); got >= 3000 {
		t.Errorf("压缩后估算 %d，应远小于压缩前 %d", got, before)
	}
	if !strings.Contains(string(req.Messages[2].Parts[0].Output), "旧工具结果已压缩") {
		t.Error("旧工具结果应被压缩")
	}
}

// 最近 keep_recent_messages 条里的工具结果不动；只有超过硬上限时才连它们一起压。
func TestTrimForContextKeepsRecentToolResults(t *testing.T) {
	cfg := &config.Config{
		Models:  []config.ModelConfig{{ID: "m1", Provider: "p", Tier: config.TierStrong, ContextLimit: 20000}},
		Context: config.ContextConfig{CompressRatio: 0.30, KeepRecentMessages: 2},
	}
	recentHuge := `"` + strings.Repeat("b", 12000) + `"` // ~3000 token
	req := &ir.Request{
		Protocol: "messages",
		Params:   ir.GenParams{MaxOutputTokens: 100},
		Messages: []ir.Message{
			{Role: ir.RoleUser, Parts: []ir.Part{{Kind: ir.PartText, Text: "开始"}}},
			{Role: ir.RoleAssistant, Parts: []ir.Part{{Kind: ir.PartToolUse, ToolCallID: "t1", ToolName: "read", Input: json.RawMessage(`{}`)}}},
			{Role: ir.RoleUser, Parts: []ir.Part{{Kind: ir.PartToolResult, ToolCallID: "t1", Output: json.RawMessage(recentHuge)}}},
			{Role: ir.RoleAssistant, Parts: []ir.Part{{Kind: ir.PartText, Text: "好"}}},
			{Role: ir.RoleUser, Parts: []ir.Part{{Kind: ir.PartText, Text: "继续"}}},
		},
	}
	(&Server{}).trimForContext(req, cfg)
	// 工具结果在第 3 条消息，属于最近 2 条之外的旧消息，应被压缩；
	// 把 keep_recent 改成 5，则它在受保护范围内，原样保留。
	req2 := &ir.Request{
		Protocol: "messages",
		Params:   ir.GenParams{MaxOutputTokens: 100},
		Messages: []ir.Message{
			{Role: ir.RoleUser, Parts: []ir.Part{{Kind: ir.PartText, Text: "开始"}}},
			{Role: ir.RoleAssistant, Parts: []ir.Part{{Kind: ir.PartToolUse, ToolCallID: "t1", ToolName: "read", Input: json.RawMessage(`{}`)}}},
			{Role: ir.RoleUser, Parts: []ir.Part{{Kind: ir.PartToolResult, ToolCallID: "t1", Output: json.RawMessage(recentHuge)}}},
			{Role: ir.RoleAssistant, Parts: []ir.Part{{Kind: ir.PartText, Text: "好"}}},
			{Role: ir.RoleUser, Parts: []ir.Part{{Kind: ir.PartText, Text: "继续"}}},
		},
	}
	cfg2 := *cfg
	cfg2.Context.KeepRecentMessages = 5
	(&Server{}).trimForContext(req2, &cfg2)
	if strings.Contains(string(req2.Messages[2].Parts[0].Output), "旧工具结果已压缩") {
		t.Error("keep_recent_messages 内的工具结果不应被压缩")
	}
}
