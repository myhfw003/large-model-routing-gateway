package router

import (
	"testing"
	"time"

	"github.com/myhfw003/large-model-routing-gateway/internal/config"
	"github.com/myhfw003/large-model-routing-gateway/internal/protocol/ir"
)

// TestStickyBonusKeepsPreviousModel 验证会话粘性：上一轮用过的模型获得效用加成，
// 在差距小于加成时继续被选中。
//
// 上游的自动前缀缓存按模型存：换模型就要把整段上下文按全价重发。
// 这里用两个同档同厂商、quality 相差 0.02 的模型验证：
// 不开粘性时选 quality 高的那个，开粘性后沿用上一轮的那个。
func TestStickyBonusKeepsPreviousModel(t *testing.T) {
	cfg := testConfig()
	cfg.Routing.Sticky = config.StickyConfig{Enabled: true, Bonus: 0.02}
	// 让两个模型的差距落在加成之内：0.45 * 0.02 = 0.009 < 0.02。
	// quality 都要过 C2 的下限 0.90。
	cfg.Models = []config.ModelConfig{
		{ID: "model-a", Provider: "deepseek", Tier: config.TierStrong, Quality: 0.92,
			Capabilities: []string{"tools"}, ContextLimit: 100_000},
		{ID: "model-b", Provider: "deepseek", Tier: config.TierStrong, Quality: 0.90,
			Capabilities: []string{"tools"}, ContextLimit: 100_000},
	}
	req := &ir.Request{
		Protocol: "chat", ClientModel: "auto", Model: ir.AliasAutoStrong,
		Messages: []ir.Message{{Role: ir.RoleUser, Parts: []ir.Part{{Kind: ir.PartText, Text: "写个函数"}}}},
	}

	engine := NewEngine()
	now := time.Now()

	// 第一轮没有粘性目标：选 quality 更高的 model-a。
	d1, err := engine.Decide(req, cfg, nil, nil, now, 1000)
	if err != nil {
		t.Fatalf("第一轮决策失败: %v", err)
	}
	if d1.Model != "model-a" {
		t.Fatalf("第一轮选了 %s，期望 model-a", d1.Model)
	}

	// 第二轮把粘性目标设成 model-b：加成后 model-b 反超，继续用它。
	req.StickyModel = "deepseek/model-b"
	d2, err := engine.Decide(req, cfg, nil, nil, now, 1000)
	if err != nil {
		t.Fatalf("第二轮决策失败: %v", err)
	}
	if d2.Model != "model-b" {
		t.Fatalf("第二轮选了 %s，期望沿用 model-b", d2.Model)
	}
	var stickyScore *ModelScore
	for i := range d2.Scores {
		if d2.Scores[i].Model == "model-b" {
			stickyScore = &d2.Scores[i]
		}
	}
	if stickyScore == nil || !stickyScore.Sticky {
		t.Fatal("model-b 的打分记录应标记为粘性命中")
	}
}

// TestStickyDoesNotOverrideHardFilters 验证粘性只影响排序：
// 上一轮用过的模型这轮不可用（额度闸门拒绝）时，不能因为粘性被选中。
func TestStickyDoesNotOverrideHardFilters(t *testing.T) {
	cfg := testConfig()
	cfg.Routing.Sticky = config.StickyConfig{Enabled: true, Bonus: 0.5}
	cfg.Models = []config.ModelConfig{
		{ID: "model-a", Provider: "deepseek", Tier: config.TierStrong, Quality: 0.92,
			Capabilities: []string{"tools"}, ContextLimit: 100_000},
		{ID: "model-b", Provider: "deepseek", Tier: config.TierStrong, Quality: 0.90,
			Capabilities: []string{"tools"}, ContextLimit: 100_000},
	}
	req := &ir.Request{
		Protocol: "chat", ClientModel: "auto", Model: ir.AliasAutoStrong,
		Messages:    []ir.Message{{Role: ir.RoleUser, Parts: []ir.Part{{Kind: ir.PartText, Text: "写个函数"}}}},
		StickyModel: "deepseek/model-a",
	}
	gate := &rejectGate{model: "model-a", reason: "额度闸门未通过：剩余 0%"}

	engine := NewEngine()
	d, err := engine.Decide(req, cfg, nil, gate, time.Now(), 1000)
	if err != nil {
		t.Fatalf("决策失败: %v", err)
	}
	if d.Model == "model-a" {
		t.Fatal("被额度闸门拒绝的模型不能因为粘性被选中")
	}
}

// rejectGate 对指定模型返回拒绝原因。
type rejectGate struct {
	model  string
	reason string
}

func (g *rejectGate) Allowed(m config.ModelConfig, estTokens int, now time.Time) (bool, string) {
	if m.ID == g.model {
		return false, g.reason
	}
	return true, ""
}
