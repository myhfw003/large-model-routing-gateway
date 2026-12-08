package router

import (
	"strings"

	"gitee.com/myhfw003/large-model-routing-gateway/internal/config"
	"gitee.com/myhfw003/large-model-routing-gateway/internal/protocol/ir"
)

// 复杂度分档。
const (
	BucketC0 = "C0"
	BucketC1 = "C1"
	BucketC2 = "C2"
)

// 复杂度特征名，与 routing.complexity.weights 的键一致。
const (
	FeaturePromptTokens    = "prompt_tokens"
	FeatureCodeMathKW      = "code_math_kw"
	FeatureHasTools        = "has_tools"
	FeatureMultiStepKW     = "multi_step_kw"
	FeatureTurns           = "turns"
	FeatureReasoningEffort = "reasoning_effort"
	FeatureLongOutput      = "long_output"
)

var codeMathKeywords = []string{
	"算法", "证明", "重构", "调试", "复杂度", "架构", "性能优化", "推导", "数学", "代码审查",
	"algorithm", "refactor", "prove", "complexity", "debug", "architecture",
}

var multiStepKeywords = []string{
	"先", "然后", "再", "设计", "方案", "对比", "分步", "逐步", "规划",
	"step by step", "plan", "design", "compare", "analyze",
}

// Complexity 是一次复杂度评分的结果。
type Complexity struct {
	Score    float64            `json:"score"`
	Bucket   string             `json:"bucket"`
	Features map[string]float64 `json:"features"`
}

// ScoreComplexity 按可配置权重计算复杂度分（§5.2）。
//
// P0 的 strong_only 模式不依赖该结果选型，但照常计算并写入决策日志，
// 为后续打开复杂度路由积累数据。
func ScoreComplexity(req *ir.Request, cfg *config.Config, promptTokens int) Complexity {
	weights := cfg.Routing.Complexity.Weights
	text := requestText(req)

	f := map[string]float64{
		FeaturePromptTokens:    promptTokenBucket(promptTokens),
		FeatureCodeMathKW:      boolScore(containsAny(text, codeMathKeywords)),
		FeatureHasTools:        boolScore(len(req.Tools) > 0),
		FeatureMultiStepKW:     boolScore(containsAny(text, multiStepKeywords)),
		FeatureTurns:           turnScore(req.TurnCount()),
		FeatureReasoningEffort: effortScore(req.Params.ReasoningEffort),
		FeatureLongOutput:      longOutputScore(req),
	}

	var score float64
	for name, value := range f {
		score += weights[name] * value
	}
	if score < 0 {
		score = 0
	}
	if score > 1 {
		score = 1
	}

	th := cfg.Routing.Complexity.Thresholds
	bucket := BucketC2
	switch {
	case score < th.C0:
		bucket = BucketC0
	case score < th.C1:
		bucket = BucketC1
	}
	return Complexity{Score: score, Bucket: bucket, Features: f}
}

func promptTokenBucket(tokens int) float64 {
	switch {
	case tokens < 512:
		return 0
	case tokens < 4096:
		return 0.4
	case tokens < 32768:
		return 0.7
	default:
		return 1.0
	}
}

func boolScore(b bool) float64 {
	if b {
		return 1
	}
	return 0
}

func turnScore(turns int) float64 {
	if turns <= 1 {
		return 0
	}
	s := float64(turns-1) / 10
	if s > 1 {
		return 1
	}
	return s
}

func effortScore(effort string) float64 {
	switch strings.ToLower(effort) {
	case "high", "xhigh", "max":
		return 1
	case "medium":
		return 0.5
	default:
		return 0
	}
}

func longOutputScore(req *ir.Request) float64 {
	if req.Params.MaxOutputTokens >= 8192 {
		return 1
	}
	if req.Params.MaxOutputTokens >= 4096 {
		return 0.6
	}
	if containsAny(requestText(req), []string{"详细", "完整", "全面", "detailed", "comprehensive"}) {
		return 0.5
	}
	return 0
}

func requestText(req *ir.Request) string {
	var b strings.Builder
	for _, p := range req.System {
		b.WriteString(p.Text)
		b.WriteByte('\n')
	}
	for _, m := range req.Messages {
		for _, p := range m.Parts {
			b.WriteString(p.Text)
			b.WriteByte('\n')
		}
	}
	return b.String()
}

func containsAny(text string, keywords []string) bool {
	lower := strings.ToLower(text)
	for _, kw := range keywords {
		if strings.Contains(lower, strings.ToLower(kw)) {
			return true
		}
	}
	return false
}
