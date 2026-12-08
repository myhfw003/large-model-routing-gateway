package server

import (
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
