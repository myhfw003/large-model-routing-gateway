package router

import (
	"strings"
	"testing"
	"time"

	"github.com/myhfw003/large-model-routing-gateway/internal/config"
	"github.com/myhfw003/large-model-routing-gateway/internal/protocol/ir"
	"github.com/myhfw003/large-model-routing-gateway/internal/token"
)

func complexityConfig() *config.Config {
	cfg := testConfig()
	cfg.Routing.Complexity.Weights = map[string]float64{
		FeaturePromptTokens: 0.20, FeatureCodeMathKW: 0.20, FeatureHasTools: 0.15,
		FeatureMultiStepKW: 0.15, FeatureTurns: 0.10, FeatureReasoningEffort: 0.10,
		FeatureLongOutput: 0.10,
	}
	return cfg
}

// 系统提示和历史里的重任务关键词不得影响当前轮的判断。
func TestScoreComplexityIgnoresSystemPromptAndHistory(t *testing.T) {
	cfg := complexityConfig()
	req := &ir.Request{
		System: []ir.Part{{Kind: ir.PartText, Text: "请先 plan、design、analyze，再 refactor algorithm 并给出证明。"}},
		Messages: []ir.Message{
			{Role: ir.RoleUser, Parts: []ir.Part{{Kind: ir.PartText, Text: "请从零实现分布式一致性协议并做根因分析"}}},
			{Role: ir.RoleAssistant, Parts: []ir.Part{{Kind: ir.PartText, Text: "好的"}}},
			{Role: ir.RoleUser, Parts: []ir.Part{{Kind: ir.PartText, Text: "你好"}}},
		},
	}

	cx := ScoreComplexity(req, cfg, token.EstimateRequest(req))
	if cx.Task != TaskSimple || cx.Bucket != BucketC0 {
		t.Fatalf("问候语应判为 simple/C0，实际 task=%s bucket=%s score=%.2f features=%v",
			cx.Task, cx.Bucket, cx.Score, cx.Features)
	}
}

// max_tokens 很大、tools 已声明、历史很长，都不能把简单解释题抬成重任务。
func TestScoreComplexitySimpleQuestionWithNoisySignals(t *testing.T) {
	cfg := complexityConfig()
	req := simpleRequest(ir.AliasAuto)
	req.Params.MaxOutputTokens = 64000
	req.Tools = []ir.Tool{{Name: "read_file", Description: "读取文件"}}

	msgs := make([]ir.Message, 0, 41)
	for i := 0; i < 20; i++ {
		msgs = append(msgs,
			ir.Message{Role: ir.RoleUser, Parts: []ir.Part{{Kind: ir.PartText, Text: "请重构算法并证明复杂度"}}},
			ir.Message{Role: ir.RoleAssistant, Parts: []ir.Part{{Kind: ir.PartText, Text: "好的"}}},
		)
	}
	msgs = append(msgs, ir.Message{Role: ir.RoleUser,
		Parts: []ir.Part{{Kind: ir.PartText, Text: "解释一下什么是闭包"}}})
	req.Messages = msgs

	cx := ScoreComplexity(req, cfg, token.EstimateRequest(req))
	if cx.Features[FeatureLongOutput] != 0 {
		t.Errorf("max_tokens 不应再作为长输出证据，long_output=%.2f", cx.Features[FeatureLongOutput])
	}
	if cx.Task != TaskSimple || cx.Bucket != BucketC0 {
		t.Fatalf("简单解释题应判为 simple/C0，实际 task=%s bucket=%s score=%.2f", cx.Task, cx.Bucket, cx.Score)
	}
}

func TestScoreComplexityHardTask(t *testing.T) {
	cfg := complexityConfig()
	req := simpleRequest(ir.AliasAuto)
	req.Messages[0].Parts[0].Text = "请从零实现一个分布式一致性协议，并做根因分析"

	cx := ScoreComplexity(req, cfg, token.EstimateRequest(req))
	if cx.Task != TaskComplex || cx.Bucket != BucketC2 {
		t.Fatalf("重任务应判为 complex/C2，实际 task=%s bucket=%s score=%.2f", cx.Task, cx.Bucket, cx.Score)
	}
}

// 「继续」这类追问必须沿用上一条任务文本。
func TestScoreComplexityContinuationKeepsTask(t *testing.T) {
	cfg := complexityConfig()
	req := &ir.Request{
		Messages: []ir.Message{
			{Role: ir.RoleUser, Parts: []ir.Part{{Kind: ir.PartText, Text: "请从零实现一个分布式一致性协议"}}},
			{Role: ir.RoleAssistant, Parts: []ir.Part{{Kind: ir.PartText, Text: "第一版如下"}}},
			{Role: ir.RoleUser, Parts: []ir.Part{{Kind: ir.PartText, Text: "继续"}}},
		},
	}

	cx := ScoreComplexity(req, cfg, token.EstimateRequest(req))
	if cx.Task != TaskComplex || cx.Bucket != BucketC2 {
		t.Fatalf("继续原重任务应保持 complex/C2，实际 task=%s bucket=%s score=%.2f",
			cx.Task, cx.Bucket, cx.Score)
	}
}

// 同时出现简单任务词和重任务信号时，不得被简单任务规则压到 C0。
func TestScoreComplexityMixedSignalsNotCapped(t *testing.T) {
	cfg := complexityConfig()
	req := simpleRequest(ir.AliasAuto)
	req.Tools = []ir.Tool{{Name: "read_file", Description: "读取文件"}}
	req.Messages[0].Parts = []ir.Part{
		{Kind: ir.PartText, Text: strings.Repeat("上下文说明", 120) + "请总结这段算法并说明为什么慢。"},
		{Kind: ir.PartToolResult, ToolName: "read_file", Output: []byte(`"ok"`)},
	}

	cx := ScoreComplexity(req, cfg, token.EstimateRequest(req))
	if cx.Task == TaskSimple {
		t.Errorf("含硬任务信号的混合请求不应判为 simple，features=%v", cx.Features)
	}
	if cx.Bucket == BucketC0 {
		t.Errorf("含硬任务信号的混合请求不应压到 C0，实际 score=%.2f bucket=%s", cx.Score, cx.Bucket)
	}
}

func TestToolLoopScore(t *testing.T) {
	req := simpleRequest(ir.AliasAuto)
	if got := toolLoopScore(req); got != 0 {
		t.Errorf("没有 tools 时应为 0，实际 %v", got)
	}

	req.Tools = []ir.Tool{{Name: "read_file"}}
	if got := toolLoopScore(req); got != 0.4 {
		t.Errorf("只声明 tools 应为 0.4，实际 %v", got)
	}

	req.Messages[0].Parts = append(req.Messages[0].Parts,
		ir.Part{Kind: ir.PartToolResult, ToolName: "read_file", Output: []byte(`"ok"`)})
	if got := toolLoopScore(req); got != 1 {
		t.Errorf("出现工具结果应为 1，实际 %v", got)
	}
}

// C1 档应优先 light 模型，兜底链仍保留 strong 模型。
func TestEngineComplexityCostFirstUsesLight(t *testing.T) {
	cfg := complexityConfig()
	cfg.Routing.Mode = config.ModeComplexity
	req := complexityRequest()

	d := decide(t, cfg, req, nil)
	if d.Bucket != BucketC1 {
		t.Fatalf("用例应落在 C1，实际 score=%.2f bucket=%s", d.Complexity, d.Bucket)
	}
	if d.Tier != config.TierLight {
		t.Errorf("C1 应优先 light 档，实际 tier=%s model=%s（理由：%s）", d.Tier, d.Model, d.Reason)
	}
	if len(d.Fallback) == 0 || d.Fallback[0] != "minimax/MiniMax-M4" {
		t.Errorf("light 首选失败后应升档兜底，兜底链=%v", d.Fallback)
	}
	if !strings.Contains(d.Reason, "优先 light 档") {
		t.Errorf("决策理由应说明 light 优先，实际 %s", d.Reason)
	}
}

// light 档全部不可用时，C1 必须回退 strong，不能直接报错。
func TestEngineComplexityCostFirstFallsBackToStrong(t *testing.T) {
	cfg := complexityConfig()
	cfg.Routing.Mode = config.ModeComplexity
	h := staticHealth{unhealthy: map[string]bool{
		"MiniMax-M3.1-Flash": true,
		"deepseek-flash":     true,
	}}

	d := decide(t, cfg, complexityRequest(), h)
	if d.Tier != config.TierStrong {
		t.Errorf("light 全不可用时应回退 strong，实际 tier=%s model=%s", d.Tier, d.Model)
	}
	if !strings.Contains(d.Reason, "light 模型不可用，回退 strong") {
		t.Errorf("决策理由应说明回退原因，实际 %s", d.Reason)
	}
}

// complexityRequest 构造一个 C1 任务：约 600 字的方案说明 + 工具结果，无重任务/简单任务信号。
func complexityRequest() *ir.Request {
	req := simpleRequest(ir.AliasAuto)
	req.Tools = []ir.Tool{{Name: "read_file", Description: "读取文件"}}
	req.Messages[0].Parts = []ir.Part{
		// 220 次重复 = 887 个汉字，按 1 字 ≈ 0.6 token 估算约 533 token，
		// 落在 prompt_token 特征的 512~4096 区间（估算口径见 internal/token/estimate.go）。
		{Kind: ir.PartText, Text: strings.Repeat("需求说明", 220) + "请给出方案。"},
		{Kind: ir.PartToolResult, ToolName: "read_file", Output: []byte(`"ok"`)},
	}
	return req
}

// 一条设计类指令之后连续执行多个回合：执行中的回合不再按旧指令的关键词定档，
// 否则「出练习题」这类例行执行会一路被判 C2 走强模型（2026-12-28 247 的实例）。
func TestScoreComplexityStaleInstructionNotC2(t *testing.T) {
	cfg := complexityConfig()
	instruction := "请设计一套练习系统，包含调试与复杂度分析内容，并详细说明每关的规格与过关条件"
	fresh := &ir.Request{
		Model:  ir.AliasAuto,
		Params: ir.GenParams{ReasoningEffort: "high"},
		Tools:  []ir.Tool{{Name: "bash", Description: "运行命令"}},
		Messages: []ir.Message{
			{Role: ir.RoleUser, Parts: []ir.Part{{Kind: ir.PartText, Text: instruction}}},
		},
	}
	if cx := ScoreComplexity(fresh, cfg, token.EstimateRequest(fresh)); cx.Bucket != BucketC2 {
		t.Fatalf("刚下指令时应判 C2，实际 %s（score=%.2f）", cx.Bucket, cx.Score)
	}

	stale := &ir.Request{
		Model:  ir.AliasAuto,
		Params: ir.GenParams{ReasoningEffort: "high"},
		Tools:  []ir.Tool{{Name: "bash", Description: "运行命令"}},
		Messages: []ir.Message{
			{Role: ir.RoleUser, Parts: []ir.Part{{Kind: ir.PartText, Text: instruction}}},
			{Role: ir.RoleAssistant, Parts: []ir.Part{{Kind: ir.PartToolUse, ToolCallID: "t1", ToolName: "read", Input: []byte(`{}`)}}},
			{Role: ir.RoleUser, Parts: []ir.Part{{Kind: ir.PartToolResult, ToolCallID: "t1", Output: []byte(`"ok"`)}}},
			{Role: ir.RoleAssistant, Parts: []ir.Part{{Kind: ir.PartToolUse, ToolCallID: "t2", ToolName: "write", Input: []byte(`{}`)}}},
			{Role: ir.RoleUser, Parts: []ir.Part{{Kind: ir.PartToolResult, ToolCallID: "t2", Output: []byte(`"ok"`)}}},
		},
	}
	cx := ScoreComplexity(stale, cfg, token.EstimateRequest(stale))
	if !cx.Stale {
		t.Errorf("经过 2 个 assistant 回合后应判为指令过期，features=%v", cx.Features)
	}
	if cx.Bucket == BucketC2 {
		t.Fatalf("执行中的回合不应判 C2，实际 score=%.2f features=%v", cx.Score, cx.Features)
	}
	if cx.Features[FeatureCodeMathKW] != 0 || cx.Features[FeatureMultiStepKW] != 0 || cx.Features[FeatureLongOutput] != 0 {
		t.Errorf("过期指令的关键词特征应归零: %v", cx.Features)
	}
}

// 意图分类器给了档位就按它定档，关键词分数只在日志里保留。
func TestScoreComplexityHonoursIntentHint(t *testing.T) {
	cfg := complexityConfig()
	req := simpleRequest(ir.AliasAuto) // 文本本身不带复杂信号
	for hint, want := range map[string]string{"simple": BucketC0, "standard": BucketC1, "complex": BucketC2} {
		req.IntentHint = hint
		cx := ScoreComplexity(req, cfg, token.EstimateRequest(req))
		if cx.Bucket != want {
			t.Errorf("IntentHint=%s 应定档 %s，实际 %s", hint, want, cx.Bucket)
		}
	}
}

// Rescore 用当前权重/阈值重算历史特征，和评分内口径一致。
func TestRescoreMatchesScore(t *testing.T) {
	cfg := complexityConfig()
	feats := map[string]float64{
		FeaturePromptTokens: 0.4, FeatureCodeMathKW: 1, FeatureHasTools: 1,
		FeatureMultiStepKW: 1, FeatureTurns: 0.85, FeatureReasoningEffort: 1, FeatureLongOutput: 1,
	}
	score, bucket := Rescore(cfg, feats)
	if bucket != BucketC2 || score < 0.7 {
		t.Fatalf("全高特征应判 C2，实际 score=%.2f bucket=%s", score, bucket)
	}
	low, lowBucket := Rescore(cfg, map[string]float64{FeaturePromptTokens: 0, FeatureTurns: 0})
	if lowBucket != BucketC0 || low > 0.1 {
		t.Fatalf("全低特征应判 C0，实际 score=%.2f bucket=%s", low, lowBucket)
	}
}

// 额度压力降档（参考 magpie 的 pace）：套餐窗口剩余低于阈值时，强档任务也优先走
// light 档，避免强模型把窗口一次性烧光；额度充足时行为不变。
type pressureGate struct {
	pct float64
	ok  bool
}

func (g pressureGate) Allowed(config.ModelConfig, int, time.Time) (bool, string) { return true, "" }
func (g pressureGate) RemainingWindowPct(string) (float64, bool)                 { return g.pct, g.ok }

func TestEngineQuotaPressureDowngradesStrong(t *testing.T) {
	cfg := complexityConfig()
	cfg.Routing.Mode = config.ModeComplexity
	cfg.Routing.QuotaPressure = config.QuotaPressureConfig{Enabled: true, MinRemainingPct: 20}
	req := simpleRequest(ir.AliasAuto)
	req.Messages[0].Parts[0].Text = "请从零实现一个分布式一致性协议，并做根因分析"

	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	decideWith := func(g QuotaGate) *Decision {
		d, err := NewEngine().Decide(req, cfg, nil, g, now, token.EstimateRequest(req))
		if err != nil {
			t.Fatalf("Decide() 报错: %v", err)
		}
		return d
	}

	if d := decideWith(pressureGate{pct: 80, ok: true}); d.Tier != config.TierStrong {
		t.Fatalf("额度充足时 C2 应走 strong，实际 tier=%s model=%s", d.Tier, d.Model)
	}
	d := decideWith(pressureGate{pct: 10, ok: true})
	if d.Tier != config.TierLight {
		t.Errorf("窗口仅剩 10%% 时应降档到 light，实际 tier=%s model=%s", d.Tier, d.Model)
	}
	if !strings.Contains(d.Reason, "quota_pressure") {
		t.Errorf("决策理由应说明额度压力降档，实际 %s", d.Reason)
	}
	// 拿不到快照（ok=false）或闸门没实现 PressureGate 时不降档。
	if d := decideWith(pressureGate{ok: false}); d.Tier != config.TierStrong {
		t.Errorf("没有快照时不应降档，实际 tier=%s", d.Tier)
	}
	if d := decide(t, cfg, req, nil); d.Tier != config.TierStrong {
		t.Errorf("没实现 PressureGate 的闸门不应降档，实际 tier=%s", d.Tier)
	}
}

// 多个强档套餐时，只要有一个窗口余量充足就不降档（quota_pressure 取最大而非最小）。
func TestQuotaPressureSkipsWhenOneStrongPlanHasRoom(t *testing.T) {
	cfg := complexityConfig()
	cfg.Routing.Mode = config.ModeComplexity
	cfg.Routing.QuotaPressure = config.QuotaPressureConfig{Enabled: true, MinRemainingPct: 20}
	cfg.Plans["opencode_go"] = config.PlanConfig{}
	cfg.Models = append(cfg.Models, config.ModelConfig{
		ID: "opencode-pro", Provider: "deepseek", Tier: config.TierStrong, Plan: "opencode_go",
		Quality: 0.94, Capabilities: []string{"tools"}, ContextLimit: 100_000,
	})
	vendorGate := multiPlanGate{minimax: 5, opencode: 90}
	req := simpleRequest(ir.AliasAuto)
	req.Messages[0].Parts[0].Text = "请从零实现一个分布式一致性协议，并做根因分析"
	now := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	d, err := NewEngine().Decide(req, cfg, nil, vendorGate, now, token.EstimateRequest(req))
	if err != nil {
		t.Fatalf("Decide: %v", err)
	}
	if d.Tier != config.TierStrong {
		t.Fatalf("一个强档套餐有余量时不应降档，实际 tier=%s（%s）", d.Tier, d.Reason)
	}
	if d.Model != "opencode-pro" {
		t.Errorf("应选优先的强档订阅模型 opencode-pro，实际 %s", d.Model)
	}
}

type multiPlanGate struct{ minimax, opencode float64 }

func (g multiPlanGate) Allowed(config.ModelConfig, int, time.Time) (bool, string) { return true, "" }
func (g multiPlanGate) RemainingWindowPct(plan string) (float64, bool) {
	switch plan {
	case "minimax_tokenplan_max":
		return g.minimax, true
	case "opencode_go":
		return g.opencode, true
	}
	return 0, false
}
