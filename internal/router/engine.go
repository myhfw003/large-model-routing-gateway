package router

import (
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/myhfw003/large-model-routing-gateway/internal/config"
	"github.com/myhfw003/large-model-routing-gateway/internal/cost"
	"github.com/myhfw003/large-model-routing-gateway/internal/protocol/ir"
)

// Decision 是一次路由决策的可解释结果（§5.5）。
type Decision struct {
	Model           string             `json:"model"`
	Provider        string             `json:"provider"`
	Tier            string             `json:"tier"`
	Mode            string             `json:"mode"`
	PinSource       string             `json:"pin_source,omitempty"`
	PinConflict     bool               `json:"pin_conflict,omitempty"`
	RequestedModel  string             `json:"requested_model"`
	Complexity      float64            `json:"complexity"`
	Bucket          string             `json:"bucket,omitempty"`
	TaskHint        string             `json:"task_hint,omitempty"`
	Features        map[string]float64 `json:"complexity_features,omitempty"`
	Reason          string             `json:"reason"`
	Scores          []ModelScore       `json:"scores,omitempty"`
	Fallback        []string           `json:"fallback,omitempty"`
	EstimatedCost   float64            `json:"estimated_cost"`
	EstimatedTokens int                `json:"estimated_tokens"`
	// ShadowModel 非空表示本次请求被影子流量抽样，值是影子基线模型（§8）。
	ShadowModel string `json:"shadow_model,omitempty"`
	// 稳定前缀校验结论（§7）：first | stable | changed；PrefixBreak 是变化原因。
	PrefixState string `json:"prefix_state,omitempty"`
	PrefixBreak string `json:"prefix_break,omitempty"`
	// Payg 表示订阅额度不可用，本次改用同模型的按量 Key（§6.5）。
	Payg bool `json:"payg,omitempty"`
	// StickyModel 是本会话上一轮实际调用的模型（provider/model），空表示没有。
	StickyModel string `json:"sticky_model,omitempty"`
	// Sticky 表示本轮沿用了会话上一轮的模型（粘性加成生效）。
	Sticky bool `json:"sticky,omitempty"`
	// Switched 表示本轮实际调用的模型与上一轮不同（换模型要重发整段上下文）。
	Switched bool `json:"switched,omitempty"`
	// SwitchedFrom 是上一轮实际调用的模型，换模型时记录。
	SwitchedFrom string `json:"switched_from,omitempty"`
}

// Engine 是无状态路由引擎的实现；唯一缓存是解析后的峰谷时段表。
// 并发安全：Decide 不修改共享可变状态（§4.14）。
type Engine struct {
	mu           sync.Mutex
	scheduleExpr string
	schedule     *cost.Schedule
}

// NewEngine 创建路由引擎。
func NewEngine() *Engine { return &Engine{} }

// scheduleFor 解析并缓存峰谷时段表。表达式非法时退化为全天空闲价。
func (e *Engine) scheduleFor(expr string) *cost.Schedule {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.scheduleExpr == expr && e.schedule != nil {
		return e.schedule
	}
	s, err := cost.ParseSchedule(expr)
	if err != nil {
		s = nil
	}
	e.scheduleExpr = expr
	e.schedule = s
	return s
}

// Schedule 返回当前配置对应的峰谷时段表，供结算层复用。
func (e *Engine) Schedule(cfg *config.Config) *cost.Schedule {
	return e.scheduleFor(cfg.Pricing.PeakHours)
}

// Decide 执行五步流水线中的「复杂度分档 → 硬过滤 → 效用打分 → 决策输出」。
//
// req.Model 必须是 Resolve 解析后的档位；req.Pin 非 nil 时走固定模型直连。
// est 是调用方在裁剪历史后统一估算的输入 token 数，与 TPM 预扣、额度预扣、
// 用量估算、影子流量共用同一份，避免各环节重复估算出不同结果。
// strongPlanRemaining 返回强档订阅套餐 5 小时窗口里最充裕的剩余百分比（取最大）：
// 只要还有一个强档套餐有额度，就不该把复杂任务降档到 light。全部低于阈值才降档。
// 额度闸门没实现 PressureGate 或没有快照时返回 ok=false，不降档。
func strongPlanRemaining(cfg *config.Config, q QuotaGate) (float64, bool) {
	pg, ok := q.(PressureGate)
	if !ok {
		return 0, false
	}
	seen := map[string]bool{}
	best, found := 0.0, false
	for _, m := range cfg.Models {
		if m.Tier != config.TierStrong || m.Plan == "" || !m.IsEnabled() || seen[m.Plan] {
			continue
		}
		seen[m.Plan] = true
		pct, ok := pg.RemainingWindowPct(m.Plan)
		if !ok {
			continue
		}
		if !found || pct > best {
			best, found = pct, true
		}
	}
	return best, found
}

func (e *Engine) Decide(req *ir.Request, cfg *config.Config, h Health, q QuotaGate, now time.Time, est int) (*Decision, error) {
	exp := expectedOutput(req)
	schedule := e.scheduleFor(cfg.Pricing.PeakHours)

	if req.Pin != nil {
		return e.decidePinned(req, cfg, h, q, schedule, now, est, exp)
	}
	return e.decideAuto(req, cfg, h, q, schedule, now, est, exp)
}

func (e *Engine) decidePinned(req *ir.Request, cfg *config.Config, h Health, q QuotaGate,
	schedule *cost.Schedule, now time.Time, est, exp int) (*Decision, error) {

	pin := req.Pin
	m, ok := cfg.ModelByRef(pin.Provider, pin.Model)
	if !ok {
		return nil, newError(CodeModelNotFound, "固定模型 %s/%s 不在模型池里", pin.Provider, pin.Model)
	}
	if !m.IsEnabled() {
		return nil, newError(CodeModelUnavailable, "固定模型 %s 已停用", m.Ref())
	}

	c := constraints{Tier: m.Tier, EstTokens: est, ExpectedOutput: exp}
	if reason := hardFilter(m, req, cfg, c, h, q, schedule, now); reason != "" {
		switched := false
		if reason == "熔断打开" && cfg.Routing.Pin.OnUnhealthy == "fallback" {
			switched = true
		}
		if strings.HasPrefix(reason, "额度闸门") && cfg.Routing.Pin.OnQuotaExhausted == "fallback" {
			switched = true
		}
		if !switched {
			return nil, pinError(reason)
		}

		// 同档位兜底链，仍走 §5.3 硬过滤。
		// 与自动路由同样两遍：订阅模型都接不了时才考虑按量模型。
		fallbackConstraints := constraints{
			Tier: m.Tier, MinQuality: 0, EstTokens: est,
			ExpectedOutput: exp, MaxCost: req.Hints.MaxCost,
			AllowPayg: cfg.Routing.AllowPaygFallback,
		}
		accepted, _ := evaluate(req, cfg, fallbackConstraints, h, q, schedule, now)
		if len(accepted) == 0 && paygAllowed(cfg, req) {
			fallbackConstraints.AllowPayg = true
			accepted, _ = evaluate(req, cfg, fallbackConstraints, h, q, schedule, now)
		}
		if len(accepted) == 0 {
			return nil, pinError(reason + "；同档位没有可用兜底模型")
		}
		chosen := accepted[0]
		return &Decision{
			Model: chosen.Model, Provider: chosen.Provider, Tier: chosen.Tier,
			Mode: "pinned", PinSource: pin.Source, RequestedModel: req.ClientModel,
			Reason: fmt.Sprintf("固定模型 %s 不可用（%s），按 fallback 策略切到同档位 %s",
				m.Ref(), reason, chosen.Model),
			Fallback:        fallbackRefs(cfg, accepted, chosen.Model),
			EstimatedCost:   chosen.Cost,
			EstimatedTokens: est,
		}, nil
	}

	usage := ir.Usage{InputTokens: est, OutputTokens: exp}
	estCost, _ := cost.EffectiveCost(m, cfg.Pricing, schedule, now, usage)
	return &Decision{
		Model: m.ID, Provider: m.Provider, Tier: m.Tier,
		Mode: "pinned", PinSource: pin.Source, RequestedModel: req.ClientModel,
		Reason:          fmt.Sprintf("请求固定到 %s（来源 %s），跳过复杂度评分与效用打分", m.Ref(), pin.Source),
		EstimatedCost:   estCost,
		EstimatedTokens: est,
	}, nil
}

func (e *Engine) decideAuto(req *ir.Request, cfg *config.Config, h Health, q QuotaGate,
	schedule *cost.Schedule, now time.Time, est, exp int) (*Decision, error) {

	cx := ScoreComplexity(req, cfg, est)
	c := constraints{
		EstTokens: est, ExpectedOutput: exp, MaxCost: req.Hints.MaxCost,
		PaygFallback: cfg.Routing.OnSubscriptionExhausted == config.SubscriptionExhaustedPayg,
		AllowPayg:    cfg.Routing.AllowPaygFallback,
	}
	// 会话粘性：上一轮用过的模型加一点分，保住上游的前缀缓存（§7）。
	// 只影响排序，档位与硬过滤照常生效。
	if cfg.Routing.Sticky.Enabled && req.StickyModel != "" {
		c.Sticky = req.StickyModel
		c.StickyBonus = cfg.Routing.Sticky.Bonus
	}

	mode := cfg.Routing.Mode
	// costFirst 表示当前档位允许 light 模型：先取全部候选，再按 tier 分区，
	// light 有可用模型就用 light，light 全部不可用才回退 strong（§5.3）。
	costFirst := false
	switch req.Model {
	case ir.AliasAutoCheap:
		// auto:cheap 是客户端对后台小任务的显式选择，不受 routing.mode 影响（§5.4）。
		c.Tier = config.TierLight
		c.MinQuality = cfg.Routing.MinQuality.C1
	case ir.AliasAutoStrong:
		c.Tier = config.TierStrong
		c.MinQuality = cfg.Routing.MinQuality.C2
	default:
		if mode == config.ModeComplexity {
			switch cx.Bucket {
			case BucketC0:
				c.MinQuality = cfg.Routing.MinQuality.C0
				costFirst = true
			case BucketC1:
				c.MinQuality = cfg.Routing.MinQuality.C1
				costFirst = true
			default:
				c.Tier = config.TierStrong
				c.MinQuality = cfg.Routing.MinQuality.C2
			}
		} else {
			c.Tier = config.TierStrong
			c.MinQuality = cfg.Routing.MinQuality.C2
		}
	}
	if strings.EqualFold(req.Hints.Quality, "high") {
		c.Tier = config.TierStrong
		costFirst = false
		if c.MinQuality < cfg.Routing.MinQuality.C2 {
			c.MinQuality = cfg.Routing.MinQuality.C2
		}
	}

	// 额度压力降档（§5.3，参考 magpie 的 pace）：套餐窗口剩余低于阈值时，
	// 强档任务也优先走 light 档，避免强模型把窗口一次性烧光。
	// 只有显式要求高质量（Hints.Quality=high）时不降。
	pressureNote := ""
	if qp := cfg.Routing.QuotaPressure; qp.Enabled && c.Tier == config.TierStrong &&
		!strings.EqualFold(req.Hints.Quality, "high") {
		threshold := qp.MinRemainingPct
		if threshold <= 0 {
			threshold = config.DefaultQuotaPressurePct
		}
		if pct, ok := strongPlanRemaining(cfg, q); ok && pct < threshold {
			c.Tier = ""
			costFirst = true
			if c.MinQuality > cfg.Routing.MinQuality.C1 {
				c.MinQuality = cfg.Routing.MinQuality.C1
			}
			pressureNote = fmt.Sprintf("；套餐窗口仅剩 %.0f%%（低于 %.0f%%），降档到 light 优先（quota_pressure）", pct, threshold)
		}
	}

	accepted, rejected := evaluate(req, cfg, c, h, q, schedule, now)
	// 两遍评估：先只看订阅模型与免费模型，一个都接不了（额度用尽、能力不够、
	// 质量不达标）时，允许按量兜底才把按量模型放进来再算一遍。
	//
	// 这样「允许按量」不会在额度充足时花钱：订阅模型能接的请求，按量模型
	// 根本不进候选集（§6.5）。
	if len(accepted) == 0 && paygAllowed(cfg, req) {
		cPayg := c
		cPayg.AllowPayg = true
		acceptedPayg, rejectedPayg := evaluate(req, cfg, cPayg, h, q, schedule, now)
		if len(acceptedPayg) > 0 {
			accepted = acceptedPayg
			rejected = append(rejected, rejectedPayg...)
		}
	}
	if len(accepted) == 0 {
		reason := fmt.Sprintf("没有满足约束的候选模型：%s", summarizeRejects(rejected))
		code := CodeNoCandidate
		// 候选全被额度闸门挡掉时，报「额度不足」而不是「没有候选」：
		// 前者是额度问题（客户端该退避），后者是配置问题（退避没用）。
		if hasQuotaReject(rejected) {
			code = CodeQuotaExhausted
			reason = fmt.Sprintf("订阅额度不足，且未开启按量兜底（routing.allow_payg_fallback=false）：%s",
				summarizeRejects(rejected))
		}
		return &Decision{
			Mode: mode, RequestedModel: req.ClientModel,
			Complexity: cx.Score, Bucket: cx.Bucket, TaskHint: cx.Task, Features: cx.Features,
			Reason:          reason,
			Scores:          append(accepted, rejected...),
			EstimatedTokens: est,
		}, newError(code, "%s", reason)
	}

	// allAccepted 保留完整候选用于决策日志；accepted 收窄为最终可选的档位。
	allAccepted := accepted
	fallbackPool := accepted
	tierNote := pressureNote
	usedLightTier := false
	if costFirst {
		light, strong := splitByTier(accepted)
		switch {
		case len(light) > 0:
			accepted = light
			usedLightTier = true
			// 兜底链：其余 light 在前，strong 在后。首选失败时仍可升档保质量。
			fallbackPool = append(append([]ModelScore{}, light[1:]...), strong...)
		case len(strong) > 0:
			accepted = strong
			fallbackPool = strong
			tierNote = fmt.Sprintf("；%s 档 light 模型不可用，回退 strong", cx.Bucket)
		}
	}

	chosen := accepted[0]
	m, _ := cfg.ModelByRef(chosen.Provider, chosen.Model)

	reason := fmt.Sprintf("%s（%s）utility=%.3f，质量 %.2f，预估成本 %.4f 元",
		chosen.Model, chosen.Tier, chosen.Utility, chosen.Quality, chosen.Cost)
	if chosen.Priority != 0 {
		reason += fmt.Sprintf("，优先级 %d", chosen.Priority)
	}
	if chosen.RenewalBonus > 0 {
		reason += fmt.Sprintf("，快续期套餐加分 +%.3f", chosen.RenewalBonus)
	}
	if chosen.Payg {
		reason += fmt.Sprintf("；订阅额度不可用，改用同模型按量 Key，预估成本 %.6f 元", chosen.Cost)
	} else if m.Plan != "" {
		reason += "，订阅额度内边际成本 0"
	}
	if mode == config.ModeComplexity {
		reason += fmt.Sprintf("；任务=%s，复杂度 %.2f → %s", cx.Task, cx.Score, cx.Bucket)
		if usedLightTier {
			reason += "，优先 light 档"
		}
		reason += tierNote
	} else {
		reason += fmt.Sprintf("；任务=%s，复杂度 %.2f → %s（仅记录，strong_only 不参与选型）",
			cx.Task, cx.Score, cx.Bucket)
	}

	scores := append(append([]ModelScore{}, allAccepted...), rejected...)
	return &Decision{
		Model: chosen.Model, Provider: chosen.Provider, Tier: chosen.Tier,
		Mode: mode, RequestedModel: req.ClientModel,
		Complexity: cx.Score, Bucket: cx.Bucket, TaskHint: cx.Task, Features: cx.Features,
		Reason:          reason,
		Scores:          scores,
		Fallback:        fallbackRefs(cfg, fallbackPool, chosen.Model),
		EstimatedCost:   chosen.Cost,
		EstimatedTokens: est,
		Payg:            chosen.Payg,
	}, nil
}

// splitByTier 把候选按 strong / light 分区，保持 evaluate 的 utility 降序。
func splitByTier(scores []ModelScore) (light, strong []ModelScore) {
	for _, s := range scores {
		switch s.Tier {
		case config.TierLight:
			light = append(light, s)
		case config.TierStrong:
			strong = append(strong, s)
		}
	}
	return light, strong
}

// fallbackRefs 生成兜底链：配置顺序优先，再补上其余通过硬过滤的候选。
// 每个条目都是 provider/model，避免跨厂商重名歧义。
func fallbackRefs(cfg *config.Config, accepted []ModelScore, chosen string) []string {
	remaining := make(map[string]ModelScore, len(accepted))
	for _, s := range accepted {
		if s.Model == chosen {
			continue
		}
		remaining[s.Model] = s
	}

	var out []string
	seen := map[string]bool{chosen: true}
	add := func(id string) {
		if seen[id] {
			return
		}
		s, ok := remaining[id]
		if !ok {
			return
		}
		seen[id] = true
		out = append(out, s.Provider+"/"+s.Model)
	}
	for _, id := range cfg.Routing.Fallback {
		add(id)
	}
	rest := make([]ModelScore, 0, len(remaining))
	for _, s := range remaining {
		if !seen[s.Model] {
			rest = append(rest, s)
		}
	}
	sort.SliceStable(rest, func(i, j int) bool { return rest[i].Utility > rest[j].Utility })
	for _, s := range rest {
		add(s.Model)
	}
	return out
}

func pinError(reason string) *Error {
	switch {
	case reason == "熔断打开":
		return newError(CodeModelUnavailable, "%s", reason)
	case strings.HasPrefix(reason, "额度闸门"):
		return newError(CodeQuotaExhausted, "%s", reason)
	default:
		return newError(CodeCapabilityMismatch, "%s", reason)
	}
}

// hasQuotaReject 判断剔除原因里有没有额度闸门。
func hasQuotaReject(rejected []ModelScore) bool {
	for _, r := range rejected {
		if strings.HasPrefix(r.RejectReason, "额度闸门未通过") {
			return true
		}
	}
	return false
}

// paygAllowed 判断本次请求是否允许在订阅模型接不了时改用按量模型。
//
// 配置里的永久开关与请求级的临时开关（llmgw payg on）任一为真即可。
func paygAllowed(cfg *config.Config, req *ir.Request) bool {
	return cfg.Routing.AllowPaygFallback || req.AllowPaygFallback
}

func summarizeRejects(rejected []ModelScore) string {
	if len(rejected) == 0 {
		return "模型池为空"
	}
	parts := make([]string, 0, len(rejected))
	for _, r := range rejected {
		if len(parts) == 5 {
			parts = append(parts, "…")
			break
		}
		parts = append(parts, fmt.Sprintf("%s: %s", r.Model, r.RejectReason))
	}
	return strings.Join(parts, "；")
}

func expectedOutput(req *ir.Request) int {
	if n := req.Params.MaxOutputTokens; n > 0 {
		if n < 512 {
			return n
		}
	}
	return 512
}

func normalizeCost(yuan float64) float64 {
	if yuan <= 0 {
		return 0
	}
	return yuan / (yuan + 0.05)
}

func normalizeLatency(d time.Duration) float64 {
	if d <= 0 {
		return 0
	}
	v := d.Seconds() / 30
	if v > 1 {
		return 1
	}
	return v
}
