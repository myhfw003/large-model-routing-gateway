package router

import (
	"testing"
	"time"

	"github.com/myhfw003/large-model-routing-gateway/internal/config"
	"github.com/myhfw003/large-model-routing-gateway/internal/protocol/ir"
)

// 同档内 Priority 大的模型优先；被额度闸门拒绝后自然落到下一个优先级的模型。
func TestPriorityOrdersSameTierModels(t *testing.T) {
	cfg := testConfig()
	cfg.Routing.Mode = config.ModeStrongOnly
	cfg.Routing.AllowPaygFallback = false
	cfg.Plans["opencode_go"] = config.PlanConfig{}
	cfg.Models = []config.ModelConfig{
		{ID: "minimax-light", Provider: "minimax", Tier: config.TierLight, Plan: "minimax_tokenplan_max",
			Quality: 0.80, Capabilities: []string{"tools"}, ContextLimit: 100_000},
		{ID: "opencode-light", Provider: "deepseek", Tier: config.TierLight, Plan: "opencode_go",
			Quality: 0.78, Priority: 1, Capabilities: []string{"tools"}, ContextLimit: 100_000},
	}
	req := &ir.Request{
		Protocol: "chat", ClientModel: "auto", Model: ir.AliasAutoCheap,
		Messages: []ir.Message{{Role: ir.RoleUser, Parts: []ir.Part{{Kind: ir.PartText, Text: "你好"}}}},
	}
	engine := NewEngine()
	now := time.Now()

	d, err := engine.Decide(req, cfg, nil, nil, now, 1000)
	if err != nil {
		t.Fatalf("决策失败: %v", err)
	}
	if d.Model != "opencode-light" {
		t.Fatalf("Priority 高的模型应优先，实际选了 %s（%s）", d.Model, d.Reason)
	}

	gate := &rejectGate{model: "opencode-light", reason: "额度闸门未通过：窗口剩余 0%"}
	d2, err := engine.Decide(req, cfg, nil, gate, now, 1000)
	if err != nil {
		t.Fatalf("决策失败: %v", err)
	}
	if d2.Model != "minimax-light" {
		t.Fatalf("高优先级模型额度用尽后应落到次优先级模型，实际选了 %s", d2.Model)
	}
}

// Priority 不绕过硬过滤：能力不够的模型即使 Priority 高也不会被选中。
func TestPriorityDoesNotBypassHardFilters(t *testing.T) {
	cfg := testConfig()
	cfg.Models = []config.ModelConfig{
		{ID: "text-only", Provider: "minimax", Tier: config.TierStrong, Plan: "minimax_tokenplan_max",
			Quality: 0.95, Priority: 5, Capabilities: []string{"json"}, ContextLimit: 100_000},
		{ID: "with-tools", Provider: "minimax", Tier: config.TierStrong, Plan: "minimax_tokenplan_max",
			Quality: 0.90, Capabilities: []string{"tools"}, ContextLimit: 100_000},
	}
	req := &ir.Request{
		Protocol: "chat", ClientModel: "auto", Model: ir.AliasAutoStrong,
		Tools:    []ir.Tool{{Name: "read_file"}},
		Messages: []ir.Message{{Role: ir.RoleUser, Parts: []ir.Part{{Kind: ir.PartText, Text: "写个函数"}}}},
	}
	d, err := NewEngine().Decide(req, cfg, nil, nil, time.Now(), 1000)
	if err != nil {
		t.Fatalf("决策失败: %v", err)
	}
	if d.Model != "with-tools" {
		t.Fatalf("缺少 tools 能力的模型不应因 Priority 被选中，实际选了 %s", d.Model)
	}
}

// 免费模型（无套餐、价格 0）与订阅模型同档但 Priority 相同时，订阅模型靠订阅加分优先；
// 订阅套餐额度用尽（周/月/5小时被闸门拒）后，应自动落到免费模型，而不是继续卡死或选低优先级套餐。
func TestFreeModelTakesOverWhenPlanQuotaExhausted(t *testing.T) {
	cfg := testConfig()
	cfg.Routing.Mode = config.ModeStrongOnly
	cfg.Routing.AllowPaygFallback = false
	cfg.Plans["opencode_go"] = config.PlanConfig{}
	cfg.Plans["minimax_tokenplan_max"] = config.PlanConfig{}
	cfg.Models = []config.ModelConfig{
		{ID: "minimax-light", Provider: "minimax", Tier: config.TierLight, Plan: "minimax_tokenplan_max",
			Quality: 0.80, Capabilities: []string{"tools"}, ContextLimit: 100_000},
		{ID: "opencode-light", Provider: "deepseek", Tier: config.TierLight, Plan: "opencode_go",
			Quality: 0.80, Priority: 1, Capabilities: []string{"tools"}, ContextLimit: 100_000},
		{ID: "free-light", Provider: "opencode", Tier: config.TierLight, Plan: "",
			Quality: 0.80, Priority: 1, Capabilities: []string{"tools"}, ContextLimit: 1_000_000},
	}
	req := &ir.Request{
		Protocol: "chat", ClientModel: "auto", Model: ir.AliasAutoCheap,
		Messages: []ir.Message{{Role: ir.RoleUser, Parts: []ir.Part{{Kind: ir.PartText, Text: "你好"}}}},
	}
	engine := NewEngine()
	now := time.Now()

	d, err := engine.Decide(req, cfg, nil, nil, now, 1000)
	if err != nil {
		t.Fatalf("决策失败: %v", err)
	}
	if d.Model != "opencode-light" {
		t.Fatalf("额度充足时应优先走订阅模型，实际选了 %s（%s）", d.Model, d.Reason)
	}

	gate := &rejectGate{model: "opencode-light", reason: "周限额已到（剩余 0%）"}
	d2, err := engine.Decide(req, cfg, nil, gate, now, 1000)
	if err != nil {
		t.Fatalf("决策失败: %v", err)
	}
	if d2.Model != "free-light" {
		t.Fatalf("订阅额度用尽后应自动切到免费模型，实际选了 %s（%s）", d2.Model, d2.Reason)
	}
}
