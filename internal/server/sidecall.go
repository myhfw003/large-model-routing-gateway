package server

import (
	"log"
	"time"

	"github.com/myhfw003/large-model-routing-gateway/internal/config"
	"github.com/myhfw003/large-model-routing-gateway/internal/cost"
	"github.com/myhfw003/large-model-routing-gateway/internal/protocol/ir"
	"github.com/myhfw003/large-model-routing-gateway/internal/router"
	"github.com/myhfw003/large-model-routing-gateway/internal/telemetry"
)

// recordSideCall 记录网关自身发起的旁路模型调用（目前是意图分类器）的用量与成本。
//
// 这类调用不经过路由与额度预扣，但真实消耗订阅额度：按实际 usage 记入
// (client, agent) 预算与模型预算，写决策日志（Kind 标记类型）和用量库，
// 费用按挂牌价估算。没有对应请求 ID 的预算预留，直接累加已用量。
func (s *Server) recordSideCall(client, agent string, m config.ModelConfig, usage ir.Usage, started time.Time, kind string) {
	cfg := s.cfg.Get()
	now := time.Now()
	listCost := 0.0
	priced := false
	if v, ok := cost.EffectiveCostFor(m, cfg.Pricing, s.engine.Schedule(cfg), now, usage, true); ok {
		listCost = v
		priced = true
	}
	unpriced := (usage.InputTokens+usage.OutputTokens) > 0 && !priced
	costYuan := 0.0
	if m.Plan == "" {
		// 没有订阅套餐的模型（按量）真实花钱；订阅模型记 0。
		costYuan = listCost
	}
	tokens := budgetTokens(usage)
	if s.limiter != nil && (tokens > 0 || listCost > 0) {
		s.limiter.AddBudgetUsage(limitKey(client, agent), tokens, listCost, started)
		s.limiter.AddModelBudgetUsage(m.Ref(), tokens, listCost, started)
	}
	dec := router.Decision{Model: m.ID, Provider: m.Provider, Tier: m.Tier, RequestedModel: kind}
	rec := telemetry.DecisionRecord{
		TS:             now,
		RequestID:      newRequestID(),
		Client:         client,
		Agent:          agent,
		Protocol:       "chat",
		RequestedModel: kind,
		Decision:       dec,
		Attempts:       1,
		InputTokens:    usage.InputTokens,
		OutputTokens:   usage.OutputTokens,
		CacheRead:      usage.CacheReadTokens,
		TotalTokens:    usage.TotalTokens,
		UsageEstimated: usage.Estimated,
		DurationMs:     time.Since(started).Milliseconds(),
		Cost:           costYuan,
		ListCost:       listCost,
		Unpriced:       unpriced,
		Status:         "ok",
		Kind:           kind,
	}
	if err := s.decisions.Log(rec); err != nil {
		log.Printf("写旁路调用记录失败: %v", err)
	}
	if s.usage != nil {
		s.usage.Record(rec)
	}
}
