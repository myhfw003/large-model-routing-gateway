package router

import (
	"regexp"
	"strings"

	"github.com/myhfw003/large-model-routing-gateway/internal/config"
	"github.com/myhfw003/large-model-routing-gateway/internal/protocol/ir"
	"github.com/myhfw003/large-model-routing-gateway/internal/token"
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

// 任务类型提示，写入决策日志，便于回放调参。
const (
	TaskSimple   = "simple"
	TaskStandard = "standard"
	TaskComplex  = "complex"
)

// 硬任务信号：出现即说明任务本身需要推理或系统性排查。
var hardTaskPatterns = compileAll(
	`算法|证明|推导|复杂度|重构|调试|架构|性能优化|并发|死锁|内存泄漏|竞态|根因|分布式|一致性|事务隔离|索引优化|安全漏洞|逆向`,
	`(?i)\b(algorithm|refactor(?:ing)?|prove|proof|complexity|debug(?:ging)?|architecture|deadlock|race condition|root cause|performance optimi[sz]ation|concurren(?:cy|t)|distributed|migration|security vulnerability|exploit)\b`,
)

// 多步 / 规划信号。
var multiStepPatterns = compileAll(
	`第[一二三四五六七八九十0-9]+步|先.{0,40}?(?:再|然后|接着)|分步|逐步|按步骤|方案|对比.{0,12}(?:方案|实现|选型)|规划|拆解|设计`,
	`(?i)\b(step[ -]by[ -]step|plan(?:ning)?|design(?:ing)?|compare|analysis|analy[sz]e|multi[ -]step|break ?down|trade[ -]?offs?)\b`,
)

// 长输出信号。只看用户显式表达，不采信 max_tokens：Agent 客户端普遍把上限设得很大。
var longOutputPatterns = compileAll(
	`详细|完整|全面|深入|逐一|逐条|逐项|长篇|篇幅|写一篇`,
	`(?i)\b(detailed|comprehensive|in[ -]depth|thorough(?:ly)?|write a (?:long|detailed)|essay|report)\b`,
)

// 明确的重任务：直接抬到 C2，避免被「简单任务」信号误压低。
var complexTaskPatterns = compileAll(
	`重构|性能(?:优化|分析|调优|瓶颈|测试)|从零(?:实现|搭建|开发)|完整(?:实现|方案|设计)|多文件|端到端|(?:系统|架构|接口|协议|表结构|数据库|模块).{0,8}设计|设计.{0,8}(?:系统|架构|接口|协议|表结构|数据库|模块)|(?:实现|编写).{0,8}算法|根因|排查|定位.{0,8}(?:原因|问题)`,
	`(?i)\b(refactor(?:ing)?|from scratch|end[ -]to[ -]end|multi[ -]file|root cause|design (?:a|an|the) (?:system|architecture|api|protocol|schema)|performance optimi[sz]ation|prove|proof)\b`,
)

// 明确的简单任务：满足「无重任务信号 + 当前轮文本不过长」时压到 C0。
var simpleTaskPatterns = compileAll(
	`^(?:你好|您好|hi|hello|hey|早上好|下午好|晚上好|谢谢|多谢|thanks|thank you)[\s!！。.,，?？~～]*$`,
	`翻译|translate`,
	`总结|摘要|概括|summari[sz]e|tl;?dr`,
	`改写|润色|rewrite|polish|rephrase`,
	`格式化|排版|format(?:t?ing)?`,
	`起名|命名|rename`,
	`commit message|提交信息|写注释|加注释`,
	`什么是|是什么意思|解释一下|explain (?:what|how)|what is`,
)

// 只有「继续」一类的简短追问，不应覆盖原任务文本。
var continuationPattern = regexp.MustCompile(`(?i)^(继续|接着|往下|go on|continue|ok|okay|好的|可以|行|嗯)[\s!！。.,，?？~～]*$`)

// simpleCapTokens 是简单任务压档的文本长度上限。
// 超长文本即使命中「翻译 / 总结」也可能包含大量上下文，交回加权评分判断。
const simpleCapTokens = 1024

// Complexity 是一次复杂度评分的结果。
type Complexity struct {
	Score    float64            `json:"score"`
	Bucket   string             `json:"bucket"`
	Task     string             `json:"task,omitempty"`
	Stale    bool               `json:"stale,omitempty"`
	Features map[string]float64 `json:"features"`
}

// ScoreComplexity 按可配置权重计算复杂度分（§5.2）。
//
// 特征只取「当前任务文本」：最近一条带正文的用户消息。
// 系统提示与整段历史不参与关键词匹配，避免 Agent 系统提示和长会话把简单请求恒定判成 C2。
// promptTokens 是整段请求的估算值，仅在找不到任务文本时兜底使用。
func ScoreComplexity(req *ir.Request, cfg *config.Config, promptTokens int) Complexity {
	weights := cfg.Routing.Complexity.Weights
	taskText := CurrentTaskText(req)
	taskTokens := token.EstimateText(taskText)
	if taskTokens == 0 {
		taskTokens = promptTokens
	}

	// 指令过期（见 instructionStale）：执行中的回合不再按旧指令的关键词定档。
	stale := InstructionStale(req, cfg.Routing.Complexity.StaleTurns())
	hardHit, multiHit, longHit := false, false, false
	if !stale {
		hardHit = hardTaskPatterns.match(taskText)
		multiHit = multiStepPatterns.match(taskText)
		longHit = longOutputPatterns.match(taskText)
	}
	f := map[string]float64{
		FeaturePromptTokens:    promptTokenBucket(taskTokens),
		FeatureCodeMathKW:      boolScore(hardHit),
		FeatureHasTools:        toolLoopScore(req),
		FeatureMultiStepKW:     boolScore(multiHit),
		FeatureTurns:           turnScore(req.TurnCount()),
		FeatureReasoningEffort: effortScore(req.Params.ReasoningEffort),
		FeatureLongOutput:      boolScore(longHit),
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

	// 显式任务类型优先于加权分：重任务抬到 C1 阈值以上（C2），
	// 简单任务压到 C0 阈值一半以下（C0）。阈值仍由配置决定。
	// 简单任务压档要求文本不长且不含重任务 / 多步信号，避免「总结性能优化方案」这类混合请求被误压。
	th := cfg.Routing.Complexity.Thresholds
	hint := TaskStandard
	if stale {
		// 执行中的回合：文本是旧指令，显式任务类型同样不作数（否则
		// 「设计方案」类指令会把抬到 C2 的结果一路带到每一轮执行回合）。
	} else {
		switch {
		case complexTaskPatterns.match(taskText):
			hint = TaskComplex
			if score < th.C1 {
				score = th.C1
			}
		case simpleTaskPatterns.match(taskText) && !hardHit && !multiHit && taskTokens <= simpleCapTokens:
			hint = TaskSimple
			if cap := th.C0 / 2; score > cap {
				score = cap
			}
		}
	}

	bucket := BucketC2
	switch {
	case score < th.C0:
		bucket = BucketC0
	case score < th.C1:
		bucket = BucketC1
	}
	// 意图分类器给了档位就按它定（它已处理指令过期），关键词打分只在日志里保留。
	if h := strings.ToLower(strings.TrimSpace(req.IntentHint)); h != "" {
		switch h {
		case "simple":
			bucket, hint = BucketC0, TaskSimple
		case "complex":
			bucket, hint = BucketC2, TaskComplex
		default:
			bucket, hint = BucketC1, TaskStandard
		}
	}
	return Complexity{Score: score, Bucket: bucket, Task: hint, Stale: stale, Features: f}
}

// InstructionStale 判断当前是不是在「执行中」：最后一条带正文的用户消息之后，
// 已经过了至少 staleTurns 条 assistant 回合。
//
// Agent 循环里一条「设计一套课程」「重构模块」之类的指令之后，会连续跑很多轮
// 例行执行回合；旧指令里的重任务/多步/长输出关键词如果一直作数，这些回合就全被
// 判成 C2 走强模型。实例：2026-12-28 247 上「出 shell 练习题」的会话因为一条
// 设计类指令，后续 10 多轮执行全部被判 C2 → M4，窗口消耗是 light 档的 7.8 倍。
func InstructionStale(req *ir.Request, staleTurns int) bool {
	if staleTurns <= 0 {
		return false
	}
	lastText := -1
	for i, m := range req.Messages {
		if m.Role != ir.RoleUser && m.Role != ir.RoleTool {
			continue
		}
		for _, p := range m.Parts {
			if p.Kind == ir.PartText && strings.TrimSpace(p.Text) != "" {
				lastText = i
				break
			}
		}
	}
	if lastText < 0 {
		return false
	}
	assistant := 0
	for _, m := range req.Messages[lastText+1:] {
		if m.Role == ir.RoleAssistant {
			assistant++
		}
	}
	return assistant >= staleTurns
}

// CurrentTaskText 返回当前任务文本：最近一条带正文的用户消息。
//
// Agent 循环里最后一条用户消息通常只有 tool_result，不含正文；
// 此时向前找最近一条带正文的用户消息，而不是把工具结果算进复杂度。
// 纯「继续」类追问也向前回溯一条，避免把原任务误判成简单任务。
func CurrentTaskText(req *ir.Request) string {
	var texts []string
	for _, m := range req.Messages {
		if m.Role != ir.RoleUser && m.Role != ir.RoleTool {
			continue
		}
		var b strings.Builder
		for _, p := range m.Parts {
			if p.Kind == ir.PartText && p.Text != "" {
				b.WriteString(p.Text)
				b.WriteByte('\n')
			}
		}
		if s := strings.TrimSpace(b.String()); s != "" {
			texts = append(texts, s)
		}
	}
	if len(texts) == 0 {
		return ""
	}
	last := texts[len(texts)-1]
	if continuationPattern.MatchString(last) && len(texts) > 1 {
		return texts[len(texts)-2]
	}
	return last
}

// toolLoopScore 判断工具特征的强度。
//
// 声明了 tools 只说明客户端具备工具能力，不代表本轮复杂度：给 0.4。
// 最近三条消息里出现 tool_use / tool_result 才说明处于工具循环：给 1。
func toolLoopScore(req *ir.Request) float64 {
	if len(req.Tools) == 0 {
		return 0
	}
	start := len(req.Messages) - 3
	if start < 0 {
		start = 0
	}
	for _, m := range req.Messages[start:] {
		for _, p := range m.Parts {
			if p.Kind == ir.PartToolUse || p.Kind == ir.PartToolResult {
				return 1
			}
		}
	}
	return 0.4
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

// turnScore 只把很长的会话当作弱信号：轮次多不等于任务难。
func turnScore(turns int) float64 {
	if turns <= 2 {
		return 0
	}
	s := float64(turns-2) / 20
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

// textPatterns 是预编译的文本匹配集合。
type textPatterns []*regexp.Regexp

func compileAll(exprs ...string) textPatterns {
	out := make(textPatterns, 0, len(exprs))
	for _, expr := range exprs {
		out = append(out, regexp.MustCompile("(?s)"+expr))
	}
	return out
}

func (p textPatterns) match(text string) bool {
	if text == "" {
		return false
	}
	for _, re := range p {
		if re.MatchString(text) {
			return true
		}
	}
	return false
}

// Rescore 用当前的权重与阈值重算一组特征的分档分数与档位。
// 供决策回放（llmgw decision replay）调参用：拿历史请求的复杂度特征看看
// 改了权重之后它们会被分到哪一档（参考 magpie 的最近请求回放）。
func Rescore(cfg *config.Config, features map[string]float64) (float64, string) {
	weights := cfg.Routing.Complexity.Weights
	score := 0.0
	for k, w := range weights {
		score += w * features[k]
	}
	th := cfg.Routing.Complexity.Thresholds
	bucket := BucketC2
	switch {
	case score < th.C0:
		bucket = BucketC0
	case score < th.C1:
		bucket = BucketC1
	}
	return score, bucket
}
