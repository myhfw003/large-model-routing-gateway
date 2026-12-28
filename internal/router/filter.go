package router

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/myhfw003/large-model-routing-gateway/internal/config"
	"github.com/myhfw003/large-model-routing-gateway/internal/cost"
	"github.com/myhfw003/large-model-routing-gateway/internal/protocol/ir"
)

// Health 是路由过滤所需的健康状态视图。
type Health interface {
	Healthy(modelID string, now time.Time) bool
	LatencyP95(modelID string) time.Duration
}

// QuotaGate 是订阅额度闸门。M4 接入 Redis 实现；nil 表示不限制。
type QuotaGate interface {
	// Allowed 判断模型当前是否放行；第二个返回值是拒绝原因（写入决策日志）。
	Allowed(m config.ModelConfig, estTokens int, now time.Time) (bool, string)
}

// PressureGate 是额度闸门可选实现的能力：返回某套餐窗口的剩余百分比。
// 额度压力降档（routing.quota_pressure）用它判断要不要把复杂任务降到 light 档。
type PressureGate interface {
	RemainingWindowPct(plan string) (float64, bool)
}

// ModelBudgetGate 是额度闸门可选实现的能力：检查按模型配置的规则
// （isolation.limits.per_model：日/周预算与暂停时段）。命中的模型被硬过滤，
// 请求改走其他候选。
type ModelBudgetGate interface {
	ModelBudgetAllowed(m config.ModelConfig, estTokens int, now time.Time) (bool, string)
}

// RenewalGate 是额度闸门可选实现的能力：返回某套餐窗口的重置时间与剩余百分比。
// 快续期优先（routing.renewal）用它给快到期的订阅模型加分。
type RenewalGate interface {
	WindowReset(plan string) (resetAt time.Time, remainingPct float64, ok bool)
}

// ModelScore 是单个候选模型的打分明细，RejectReason 非空表示被硬过滤（§5.5）。
type ModelScore struct {
	Model        string  `json:"model"`
	Provider     string  `json:"provider"`
	Tier         string  `json:"tier"`
	Utility      float64 `json:"utility"`
	Cost         float64 `json:"cost"`
	Quality      float64 `json:"quality"`
	LatencyMS    int64   `json:"latency_ms"`
	RejectReason string  `json:"reject_reason,omitempty"`
	// Payg 表示该候选因订阅额度不可用而改用按量 Key。
	Payg bool `json:"payg,omitempty"`
	// Sticky 表示该候选是本会话上一轮用过的模型，享受了粘性加成（§7）。
	Sticky bool `json:"sticky,omitempty"`
	// Priority 是模型配置里的同档偏好顺序（越大越优先）。
	Priority int `json:"priority,omitempty"`
	// RenewalBonus 是快续期优先加上的 utility 附加分。
	RenewalBonus float64 `json:"renewal_bonus,omitempty"`
}

// constraints 是硬过滤与打分的输入。
type constraints struct {
	Tier           string // strong / light / ""（不限）
	MinQuality     float64
	EstTokens      int
	ExpectedOutput int
	MaxCost        float64
	// PaygFallback 允许订阅额度耗尽的模型改用按量 Key 继续参与（§6.5）。
	PaygFallback bool
	// AllowPayg 允许自动路由选按量计费的模型（Plan 为空，如 deepseek-v4-pro）。
	// 默认关闭：订阅额度不可用时宁可返回「额度不足」，也不自动花钱。
	AllowPayg bool
	// Sticky 是本会话上一轮实际用过的模型（provider/model），空表示没有。
	Sticky string
	// StickyBonus 是粘性加成：保住上游前缀缓存，少一次整段上下文的全价重发。
	StickyBonus float64
}

// evaluate 对模型池做硬过滤与效用打分（§5.3 / §5.4）。
//
// 返回的 accepted 已按 utility 降序排列；rejected 保留落选原因，方便回放调参。
func evaluate(req *ir.Request, cfg *config.Config, c constraints, h Health, q QuotaGate,
	schedule *cost.Schedule, now time.Time) (accepted []ModelScore, rejected []ModelScore) {

	w := cfg.Routing.Weights
	for _, m := range cfg.Models {
		payg := false
		// 按量计费的模型（没有订阅套餐、且 pricing 里配了非零价格）在自动路由里
		// 默认不参与：订阅额度一不可用就自动切到 DeepSeek 这类按量端点，钱是悄悄
		// 花掉的。免费模型池（无套餐、价格为 0）不受影响。
		// 客户端点名或全局 pin 走的不是这条路径，不受影响（§6.5）。
		if cost.BillablePayg(m, cfg.Pricing) && !c.AllowPayg && !m.Included {
			rejected = append(rejected, ModelScore{
				Model: m.ID, Provider: m.Provider, Tier: m.Tier,
				RejectReason: "按量模型不参与常规选型（订阅模型可用时按量模型不进候选集）",
			})
			continue
		}
		reason := hardFilter(m, req, cfg, c, h, q, schedule, now)
		if reason != "" {
			// 订阅额度不可用但允许同模型按量：保留候选并标记 payg（§6.5）。
			if c.PaygFallback && c.AllowPayg && isQuotaReason(reason) && paygEligible(m, cfg) {
				payg = true
			} else {
				rejected = append(rejected, ModelScore{
					Model: m.ID, Provider: m.Provider, Tier: m.Tier, RejectReason: reason,
				})
				continue
			}
		}

		usage := ir.Usage{InputTokens: c.EstTokens, OutputTokens: c.ExpectedOutput}
		est, ok := cost.EffectiveCostFor(m, cfg.Pricing, schedule, now, usage, payg)
		if payg && !ok {
			rejected = append(rejected, ModelScore{
				Model: m.ID, Provider: m.Provider, Tier: m.Tier, RejectReason: "按量兜底缺少定价",
			})
			continue
		}
		if c.MaxCost > 0 && est > c.MaxCost {
			rejected = append(rejected, ModelScore{
				Model: m.ID, Provider: m.Provider, Tier: m.Tier,
				RejectReason: fmt.Sprintf("预估成本 %.4f 超过预算 %.4f", est, c.MaxCost),
			})
			continue
		}
		latency := time.Duration(0)
		if h != nil {
			latency = h.LatencyP95(m.ID)
		}

		// 按量兜底不再享受订阅加权：它真实产生费用。
		sub := 0.0
		if m.Plan != "" && !payg {
			sub = 1
		}
		utility := w.Quality*m.Quality -
			w.Cost*normalizeCost(est) +
			w.Subscription*sub -
			w.Latency*normalizeLatency(latency)

		// 快续期优先（routing.renewal）：窗口快到点的订阅套餐，剩余额度过期作废，
		// 离重置越近加分越多（最多 w.Subscription * 0.5）。只影响排序。
		renewalBonus := 0.0
		if cfg.Routing.Renewal.Enabled && m.Plan != "" && !payg {
			if rg, ok := q.(RenewalGate); ok {
				if resetAt, pct, ok := rg.WindowReset(m.Plan); ok && pct > 0 && resetAt.After(now) {
					hours := cfg.Routing.Renewal.WindowHours
					if hours <= 0 {
						hours = config.DefaultRenewalWindowHours
					}
					urgency := 1 - resetAt.Sub(now).Hours()/hours
					if urgency > 0 {
						if urgency > 1 {
							urgency = 1
						}
						renewalBonus = w.Subscription * 0.5 * urgency
						utility += renewalBonus
					}
				}
			}
		}

		// 会话粘性：上一轮用过的模型加一点分，保住上游的前缀缓存（§7）。
		// 加成只影响排序，不绕过任何硬过滤（额度、熔断、质量下限都照常生效）。
		sticky := c.Sticky != "" && c.Sticky == m.Ref()
		if sticky {
			utility += c.StickyBonus
		}

		accepted = append(accepted, ModelScore{
			Model: m.ID, Provider: m.Provider, Tier: m.Tier,
			Utility: utility, Cost: est, Quality: m.Quality,
			LatencyMS: latency.Milliseconds(), Payg: payg, Sticky: sticky,
			Priority: m.Priority, RenewalBonus: renewalBonus,
		})
	}

	sort.SliceStable(accepted, func(i, j int) bool {
		// 同档内先看显式 Priority（额度优先级），再看 utility。
		if accepted[i].Priority != accepted[j].Priority {
			return accepted[i].Priority > accepted[j].Priority
		}
		if accepted[i].Utility == accepted[j].Utility {
			return accepted[i].Cost < accepted[j].Cost
		}
		return accepted[i].Utility > accepted[j].Utility
	})
	return accepted, rejected
}

// isQuotaReason 判断硬过滤原因是否来自订阅额度闸门。
func isQuotaReason(reason string) bool {
	return strings.HasPrefix(reason, "额度闸门未通过")
}

// paygEligible 判断订阅模型能否改用按量 Key 继续服务（§6.5）。
func paygEligible(m config.ModelConfig, cfg *config.Config) bool {
	if m.Plan == "" || !m.IsEnabled() {
		return false
	}
	p, ok := cfg.Providers[m.Provider]
	if !ok || p.PaygKeyEnv == "" {
		return false
	}
	_, priced := cfg.Pricing.Models[m.ID]
	return priced
}

// hardFilter 按 §5.3 的顺序返回第一个剔除原因；空字符串表示通过。
func hardFilter(m config.ModelConfig, req *ir.Request, cfg *config.Config, c constraints,
	h Health, q QuotaGate, schedule *cost.Schedule, now time.Time) string {
	if !m.IsEnabled() {
		return "模型已停用"
	}
	if c.Tier != "" && m.Tier != c.Tier {
		return fmt.Sprintf("tier=%s 不满足约束 %s", m.Tier, c.Tier)
	}
	if m.Quality < c.MinQuality {
		return fmt.Sprintf("quality=%.2f 低于下限 %.2f", m.Quality, c.MinQuality)
	}

	if req.HasImage() && !m.HasCapability("vision") {
		return "缺少能力 vision"
	}
	if len(req.Tools) > 0 && !m.HasCapability("tools") {
		return "缺少能力 tools"
	}
	if req.Params.JSONMode && !m.HasCapability("json") {
		return "缺少能力 json"
	}

	total := c.EstTokens + c.ExpectedOutput
	if m.ContextLimit > 0 && total > m.ContextLimit {
		return fmt.Sprintf("上下文超限：需要 %d，上限 %d", total, m.ContextLimit)
	}
	if m.MaxOutput > 0 && req.Params.MaxOutputTokens > m.MaxOutput {
		return fmt.Sprintf("max_output=%d 超过模型上限 %d", req.Params.MaxOutputTokens, m.MaxOutput)
	}

	if h != nil && !h.Healthy(m.ID, now) {
		return "熔断打开"
	}
	if q != nil {
		if ok, reason := q.Allowed(m, c.EstTokens, now); !ok {
			return "额度闸门未通过：" + reason
		}
		if bg, ok := q.(ModelBudgetGate); ok {
			if allowed, reason := bg.ModelBudgetAllowed(m, c.EstTokens, now); !allowed {
				return "模型规则未通过：" + reason
			}
		}
	}

	if c.MaxCost > 0 {
		usage := ir.Usage{InputTokens: c.EstTokens, OutputTokens: c.ExpectedOutput}
		est, ok := cost.EffectiveCost(m, cfg.Pricing, schedule, now, usage)
		if !ok {
			return "缺少定价，无法校验预算"
		}
		if est > c.MaxCost {
			return fmt.Sprintf("预估成本 %.4f 超过预算 %.4f", est, c.MaxCost)
		}
	}
	return ""
}
