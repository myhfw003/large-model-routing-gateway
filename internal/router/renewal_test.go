package router

import (
	"strings"
	"testing"
	"time"

	"github.com/myhfw003/large-model-routing-gateway/internal/config"
	"github.com/myhfw003/large-model-routing-gateway/internal/protocol/ir"
)

// renewalGate 实现 QuotaGate + RenewalGate：返回各套餐窗口的重置时间。
type renewalGate struct {
	reset map[string]time.Time
	pct   map[string]float64
}

func (g *renewalGate) Allowed(config.ModelConfig, int, time.Time) (bool, string) { return true, "" }
func (g *renewalGate) WindowReset(plan string) (time.Time, float64, bool) {
	t, ok := g.reset[plan]
	if !ok {
		return time.Time{}, 0, false
	}
	return t, g.pct[plan], true
}

// 快续期优先：同一档位、同一优先级里，窗口最近要重置的订阅模型加分，
// 足以越过一点质量差；关闭时仍按原始 utility 选。
func TestRenewalBonusPrefersSoonResetPlan(t *testing.T) {
	cfg := testConfig()
	cfg.Routing.Mode = config.ModeStrongOnly
	cfg.Plans = map[string]config.PlanConfig{"plan-a": {}, "plan-b": {}}
	cfg.Models = []config.ModelConfig{
		{ID: "model-a", Provider: "minimax", Tier: config.TierStrong, Plan: "plan-a", Quality: 0.90,
			Capabilities: []string{"tools"}, ContextLimit: 100_000},
		{ID: "model-b", Provider: "minimax", Tier: config.TierStrong, Plan: "plan-b", Quality: 0.92,
			Capabilities: []string{"tools"}, ContextLimit: 100_000},
	}
	req := &ir.Request{
		Protocol: "chat", ClientModel: "auto", Model: ir.AliasAutoStrong,
		Messages: []ir.Message{{Role: ir.RoleUser, Parts: []ir.Part{{Kind: ir.PartText, Text: "写个函数"}}}},
	}
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	gate := &renewalGate{
		reset: map[string]time.Time{"plan-a": now.Add(time.Hour), "plan-b": now.Add(5 * time.Hour)},
		pct:   map[string]float64{"plan-a": 50, "plan-b": 50},
	}

	if d, err := NewEngine().Decide(req, cfg, nil, gate, now, 1000); err != nil || d.Model != "model-b" {
		t.Fatalf("关闭快续期优先时应按质量选 model-b，实际 %v（err=%v）", d.Model, err)
	}

	cfg.Routing.Renewal = config.RenewalConfig{Enabled: true, WindowHours: 6}
	d, err := NewEngine().Decide(req, cfg, nil, gate, now, 1000)
	if err != nil {
		t.Fatalf("决策失败: %v", err)
	}
	if d.Model != "model-a" {
		t.Fatalf("开启后应优先快到期的 model-a，实际 %s（%s）", d.Model, d.Reason)
	}
	if !strings.Contains(d.Reason, "快续期") {
		t.Errorf("理由里应说明快续期加分: %s", d.Reason)
	}

	// 窗口已空（pct=0）的套餐不加分，也不该被优先。
	gate.pct["plan-a"] = 0
	if d, err := NewEngine().Decide(req, cfg, nil, gate, now, 1000); err != nil || d.Model != "model-b" {
		t.Fatalf("窗口已空的套餐不应加分，实际 %v（err=%v）", d.Model, err)
	}
}
