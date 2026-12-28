package router

import (
	"strings"
	"testing"
	"time"

	"github.com/myhfw003/large-model-routing-gateway/internal/config"
	"github.com/myhfw003/large-model-routing-gateway/internal/protocol/ir"
)

// modelBudgetGate 包装 rejectGate，额外实现 ModelBudgetGate。
type modelBudgetGate struct {
	rejectGate
	deny  string
	allow func(m config.ModelConfig) bool
}

func (g *modelBudgetGate) ModelBudgetAllowed(m config.ModelConfig, estTokens int, now time.Time) (bool, string) {
	if g.allow != nil && !g.allow(m) {
		return false, "模型 " + m.ID + " 今日 token 预算已用完：已用 1000，上限 1000"
	}
	return true, ""
}

// 模型预算到上限的候选被硬过滤掉，请求走其他模型。
func TestModelBudgetGateFiltersModel(t *testing.T) {
	cfg := testConfig()
	cfg.Routing.Mode = config.ModeStrongOnly
	cfg.Routing.AllowPaygFallback = false
	cfg.Plans = map[string]config.PlanConfig{"p": {}}
	cfg.Models = []config.ModelConfig{
		{ID: "strong-a", Provider: "minimax", Tier: config.TierStrong, Plan: "p", Quality: 0.92,
			Capabilities: []string{"tools"}, ContextLimit: 100_000},
		{ID: "strong-b", Provider: "minimax", Tier: config.TierStrong, Plan: "p", Quality: 0.90,
			Capabilities: []string{"tools"}, ContextLimit: 100_000},
	}
	req := &ir.Request{
		Protocol: "chat", ClientModel: "auto", Model: ir.AliasAutoStrong,
		Messages: []ir.Message{{Role: ir.RoleUser, Parts: []ir.Part{{Kind: ir.PartText, Text: "写个函数"}}}},
	}
	gate := &modelBudgetGate{}
	gate.allow = func(m config.ModelConfig) bool { return m.ID != "strong-a" }

	d, err := NewEngine().Decide(req, cfg, nil, gate, time.Now(), 1000)
	if err != nil {
		t.Fatalf("决策失败: %v", err)
	}
	if d.Model != "strong-b" {
		t.Fatalf("strong-a 预算用尽后应选 strong-b，实际 %s", d.Model)
	}
	var found bool
	for _, s := range d.Scores {
		if s.Model == "strong-a" && strings.HasPrefix(s.RejectReason, "模型规则未通过") {
			found = true
		}
	}
	if !found {
		t.Errorf("selected 记录应写明模型预算拒绝原因: %+v", d.Scores)
	}
}
