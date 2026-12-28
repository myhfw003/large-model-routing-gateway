// Package cost 负责定价计算：峰谷时段判定、缓存命中价、订阅模型的零边际成本（§7.1）。
package cost

import (
	"time"

	"github.com/myhfw003/large-model-routing-gateway/internal/config"
	"github.com/myhfw003/large-model-routing-gateway/internal/protocol/ir"
	"github.com/myhfw003/large-model-routing-gateway/internal/schedule"
)

// Schedule 是时段定义（见 internal/schedule）。
type Schedule = schedule.Schedule

// ParseSchedule 解析高峰时段表达式。空字符串表示没有高峰时段（全天 off 价）。
func ParseSchedule(expr string) (*Schedule, error) { return schedule.Parse(expr) }

// PriceFor 按峰谷选择价格档。
func PriceFor(p config.ModelPricing, peak bool) config.Price {
	if peak {
		return p.Peak
	}
	return p.Off
}

// BillablePayg 判断模型是不是「按量计费」模型：没有订阅套餐，且 pricing 里配了非零价格。
//
// 没有套餐不等于花钱：免费模型池（如硅基流动的免费模型）同样没有套餐，
// 只是价格为 0。真正会花钱的是「没有套餐 + 有价格」的那些（DeepSeek API 等）。
// 自动路由按这个口径判断要不要避开它们（routing.allow_payg_fallback）。
func BillablePayg(m config.ModelConfig, pricing config.PricingConfig) bool {
	if m.Plan != "" {
		return false
	}
	p, ok := pricing.Models[m.ID]
	if !ok {
		return false
	}
	return p.Peak.In != 0 || p.Peak.Out != 0 || p.Peak.CacheHit != 0 ||
		p.Off.In != 0 || p.Off.Out != 0 || p.Off.CacheHit != 0
}

// EffectiveCost 计算一次请求的实际成本（元）。
//
// 订阅额度内的模型边际成本记为 0，只扣配额窗口（§5.4）。
// 按量模型按输入未命中 / 缓存命中 / 输出三段计价，价格单位是元/百万 token。
// 返回 ok=false 表示模型缺少定价配置。
func EffectiveCost(m config.ModelConfig, pricing config.PricingConfig, schedule *Schedule, now time.Time, u ir.Usage) (float64, bool) {
	return EffectiveCostFor(m, pricing, schedule, now, u, false)
}

// EffectiveCostFor 按是否走按量 Key 计算成本。
//
// 订阅模型额度耗尽后改用按量 Key（§6.5）时 payg=true，此时按 pricing 下的
// 按量价格计费，而不是记 0。按量模型忽略 payg。
func EffectiveCostFor(m config.ModelConfig, pricing config.PricingConfig, schedule *Schedule, now time.Time, u ir.Usage, payg bool) (float64, bool) {
	if m.Plan != "" && !payg {
		return 0, true
	}
	p, ok := pricing.Models[m.ID]
	if !ok {
		return 0, false
	}
	price := PriceFor(p, schedule.IsPeak(now, pricing.Holidays))

	miss := u.InputTokens - u.CacheReadTokens
	if miss < 0 {
		miss = 0
	}
	in := float64(miss) * price.In / 1e6
	hit := float64(u.CacheReadTokens) * price.CacheHit / 1e6
	out := float64(u.OutputTokens) * price.Out / 1e6
	return in + hit + out, true
}
