package server

import (
	"fmt"
	"github.com/myhfw003/large-model-routing-gateway/internal/alert"
	"time"

	"github.com/myhfw003/large-model-routing-gateway/internal/config"
	"github.com/myhfw003/large-model-routing-gateway/internal/limit"
	"github.com/myhfw003/large-model-routing-gateway/internal/protocol/ir"
	"github.com/myhfw003/large-model-routing-gateway/internal/schedule"
)

// budgetLimits 把配置里的 per_agent 预算转成限流器的预算上限。
func budgetLimits(a config.AgentLimits) limit.BudgetLimits {
	return limit.BudgetLimits{
		DailyTokens:  a.DailyTokens,
		WeeklyTokens: a.WeeklyTokens,
		DailyCost:    a.DailyCost,
		WeeklyCost:   a.WeeklyCost,
	}
}

// budgetDeniedError 把预算拒绝结果转成 429 的错误文案。
func budgetDeniedError(res limit.BudgetResult, lim limit.BudgetLimits) error {
	return fmt.Errorf("%s", budgetDenyReason(res, lim))
}

func budgetDenyReason(res limit.BudgetResult, lim limit.BudgetLimits) string {
	st := res.State
	switch res.Period + "/" + res.Kind {
	case "day/tokens":
		return fmt.Sprintf("今日 token 预算已用完：已用 %d，上限 %d（本地零点重置）", st.DailyTokens, lim.DailyTokens)
	case "week/tokens":
		return fmt.Sprintf("本周 token 预算已用完：已用 %d，上限 %d（本地周一零点重置）", st.WeeklyTokens, lim.WeeklyTokens)
	case "day/cost":
		return fmt.Sprintf("今日费用预算已用完：已用 %.2f 元，上限 %.2f 元（按挂牌价估算，本地零点重置）", st.DailyCost, lim.DailyCost)
	case "week/cost":
		return fmt.Sprintf("本周费用预算已用完：已用 %.2f 元，上限 %.2f 元（按挂牌价估算，本地周一零点重置）", st.WeeklyCost, lim.WeeklyCost)
	}
	return "预算已用完"
}

// budgetTokens 是计入预算的 token：未命中缓存的输入 + 输出。
//
// 与 TPM 的「新增 token」口径一致：缓存命中的输入大幅折价，按全量计会让长会话
// 很快就撞预算；上游 usage 里的 InputTokens 含缓存命中部分，这里扣掉。
func budgetTokens(u ir.Usage) int64 {
	in := u.InputTokens - u.CacheReadTokens
	if in < 0 {
		in = 0
	}
	return int64(in + u.OutputTokens)
}

// settleBudgets 在请求结束时用真实 usage 结算预算预留，并记录模型预算用量。
//
// requestID 对应进门时的 ReserveBudget；usage 为零（缓存命中、失败前未到上游）
// 时只释放预留。模型用量按实际调用的模型记（兜底时 decision 已改成实际模型）。
func (s *Server) settleBudgets(requestID, provider, model string, usage ir.Usage, listCost float64, started time.Time) {
	if s.limiter == nil {
		return
	}
	tokens := budgetTokens(usage)
	s.limiter.SettleBudget(requestID, tokens, listCost)
	if (tokens > 0 || listCost > 0) && model != "" {
		s.limiter.AddModelBudgetUsage(provider+"/"+model, tokens, listCost, started)
	}
}

// modelBudgetAllowed 检查按模型配置的日/周预算（isolation.limits.per_model）。
// 路由阶段调用：到上限的模型被硬过滤掉，请求改走其他候选。
func (s *Server) modelBudgetAllowed(m config.ModelConfig, estTokens int, now time.Time) (bool, string) {
	cfg := s.cfg.Get()
	if len(cfg.Isolation.Limits.PerModel) == 0 || s.limiter == nil {
		return true, ""
	}
	ref := m.Ref()
	for _, r := range cfg.Isolation.Limits.PerModel {
		if !r.Matches(m) {
			continue
		}
		if ok, reason := s.modelPauseDenied(r, m, now); !ok {
			return false, reason
		}
		lim := limit.BudgetLimits{
			DailyTokens: r.DailyTokens, WeeklyTokens: r.WeeklyTokens,
			DailyCost: r.DailyCost, WeeklyCost: r.WeeklyCost,
		}
		res := s.limiter.CheckModelBudget(ref, lim, int64(estTokens), now)
		if !res.Allowed {
			reason := fmt.Sprintf("模型 %s（规则 %s）%s", m.ID, r.Model, budgetDenyReason(res, lim))
			s.notifyAlert(alert.Event{
				Event:    "model_budget_denied",
				Severity: "warning",
				Message:  reason,
				Model:    m.ID,
				Data:     map[string]any{"provider": m.Provider, "rule": r.Model},
			})
			return false, reason
		}
	}
	return true, ""
}

// routingGate 是路由引擎看到的额度闸门：额度管理器的能力 + 模型预算检查。
// 实现 router.QuotaGate / router.PressureGate / router.ModelBudgetGate。
type routingGate struct{ s *Server }

func (g routingGate) Allowed(m config.ModelConfig, estTokens int, now time.Time) (bool, string) {
	if g.s.quota == nil {
		return true, ""
	}
	return g.s.quota.Allowed(m, estTokens, now)
}

func (g routingGate) RemainingWindowPct(plan string) (float64, bool) {
	if g.s.quota == nil {
		return 0, false
	}
	return g.s.quota.RemainingWindowPct(plan)
}

func (g routingGate) ModelBudgetAllowed(m config.ModelConfig, estTokens int, now time.Time) (bool, string) {
	return g.s.modelBudgetAllowed(m, estTokens, now)
}

func (g routingGate) WindowReset(plan string) (time.Time, float64, bool) {
	if g.s.quota == nil {
		return time.Time{}, 0, false
	}
	return g.s.quota.WindowReset(plan)
}

// BudgetSeed 是启动回填的一条用量：某个 (client, agent) 在某个模型上的汇总。
type BudgetSeed struct {
	Client   string
	Agent    string
	Provider string
	Model    string
	Tokens   int64
	Cost     float64
}

// SeedBudgets 用用量库的历史汇总回填日/周预算，重启后已用量不归零。
//
// day / week 分别是当日零点、本周一零点以来按 (client, agent, provider, model)
// 汇总的用量；同一次回填里模型维度与 (client, agent) 维度各自累加。
func (s *Server) SeedBudgets(day, week []BudgetSeed, now time.Time) {
	if s.limiter == nil {
		return
	}
	type agentKey struct{ client, agent string }
	dayAgents := map[agentKey]limit.BudgetState{}
	weekAgents := map[agentKey]limit.BudgetState{}
	dayModels := map[string]limit.BudgetState{}
	weekModels := map[string]limit.BudgetState{}
	for _, b := range day {
		k := agentKey{b.Client, b.Agent}
		st := dayAgents[k]
		st.DailyTokens += b.Tokens
		st.DailyCost += b.Cost
		dayAgents[k] = st
		if b.Model != "" {
			ref := b.Provider + "/" + b.Model
			ms := dayModels[ref]
			ms.DailyTokens += b.Tokens
			ms.DailyCost += b.Cost
			dayModels[ref] = ms
		}
	}
	for _, b := range week {
		k := agentKey{b.Client, b.Agent}
		st := weekAgents[k]
		st.WeeklyTokens += b.Tokens
		st.WeeklyCost += b.Cost
		weekAgents[k] = st
		if b.Model != "" {
			ref := b.Provider + "/" + b.Model
			ms := weekModels[ref]
			ms.WeeklyTokens += b.Tokens
			ms.WeeklyCost += b.Cost
			weekModels[ref] = ms
		}
	}
	for k, d := range dayAgents {
		key := limitKey(k.client, k.agent)
		s.limiter.SeedBudget(key, d, weekAgents[k], now)
	}
	for k := range weekAgents {
		if _, ok := dayAgents[k]; ok {
			continue
		}
		s.limiter.SeedBudget(limitKey(k.client, k.agent), limit.BudgetState{}, weekAgents[k], now)
	}
	for ref, d := range dayModels {
		s.limiter.SeedModelBudget(ref, d, weekModels[ref], now)
	}
	for ref, w := range weekModels {
		if _, ok := dayModels[ref]; ok {
			continue
		}
		s.limiter.SeedModelBudget(ref, limit.BudgetState{}, w, now)
	}
}

// modelPauseDenied 判断模型是否处于暂停时段（参考 magpie 的 pause 规则）。
//
// pause_hours 命中的时段内：没配 pause_after_tokens 则整个时段暂停；
// 配了就只在该模型「本时段内已用 token」达到阈值后暂停，时段结束自动恢复。
// 时段按表达式自身的星期/时间判断，不把 pricing 的节假日当作暂停豁免。
func (s *Server) modelPauseDenied(r config.ModelLimitsConfig, m config.ModelConfig, now time.Time) (bool, string) {
	expr := r.PauseHours
	if expr == "" {
		return true, ""
	}
	sched, ok := s.pauseSchedule(expr)
	if !ok {
		return true, ""
	}
	start, active := sched.ActiveSpanStart(now, nil)
	if !active {
		return true, ""
	}
	if r.PauseAfterTokens <= 0 {
		return false, fmt.Sprintf("模型 %s 在暂停时段 %s 内（规则 %s）", m.ID, expr, r.Model)
	}
	used := int64(0)
	if s.limiter != nil {
		used = s.limiter.ModelTokensSince(m.Ref(), start, now)
	}
	if used >= r.PauseAfterTokens {
		return false, fmt.Sprintf("模型 %s 本时段已用 %d tokens，达到暂停阈值 %d（规则 %s，时段 %s 内暂停到时段结束）",
			m.ID, used, r.PauseAfterTokens, r.Model, expr)
	}
	return true, ""
}

// pauseSchedule 解析并缓存暂停时段表达式；解析失败视为不暂停（配置校验已拦住）。
func (s *Server) pauseSchedule(expr string) (*schedule.Schedule, bool) {
	if v, ok := s.pauseSchedules.Load(expr); ok {
		sched, _ := v.(*schedule.Schedule)
		return sched, sched != nil
	}
	sched, err := schedule.Parse(expr)
	if err != nil {
		s.pauseSchedules.Store(expr, (*schedule.Schedule)(nil))
		return nil, false
	}
	s.pauseSchedules.Store(expr, sched)
	return sched, true
}
