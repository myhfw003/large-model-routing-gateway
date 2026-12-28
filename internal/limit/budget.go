package limit

import "time"

// 预算上限按「日（本地零点重置）+ 周（本地周一零点重置）」两个窗口同时判断，
// 支持 token 与按挂牌价估算的费用（元）两个维度，0 表示该维度不限。
//
// 语义参考 magpie 的 budget 包，但按本项目单进程部署简化：
//   - 请求进门时按估算量做在途预留（hold），结束时用上游返回的真实 usage 结算，
//     自然释放多预留的部分；并发请求不会因为都只看到「已用」而一起冲过上限。
//   - 一笔用量记在请求发起（预留）时所在的窗口，跨零点结算不会把昨天的量算进今天。
//   - 被拒绝的请求不占用预算；失败且没有任何 usage 记录的请求按 0 结算。
//   - 重启后由服务启动时从用量库回填（AddBudgetUsage / AddModelBudgetUsage）。
//   - 模型预算（per_model）只在路由阶段按「已用 + 本次估算」检查，不预留在途：
//     路由会在多个模型间兜底，实际调用的模型以结算时为准。

// BudgetLimits 是一组预算上限。0 表示不限。
type BudgetLimits struct {
	DailyTokens  int64
	WeeklyTokens int64
	DailyCost    float64
	WeeklyCost   float64
}

// Any 判断是否有任何一项生效。
func (b BudgetLimits) Any() bool {
	return b.DailyTokens > 0 || b.WeeklyTokens > 0 || b.DailyCost > 0 || b.WeeklyCost > 0
}

// BudgetState 是某个预算范围当前窗口的已用量（含在途预留）。
type BudgetState struct {
	DailyTokens  int64   `json:"daily_tokens"`
	WeeklyTokens int64   `json:"weekly_tokens"`
	DailyCost    float64 `json:"daily_cost"`
	WeeklyCost   float64 `json:"weekly_cost"`
}

// BudgetResult 是一次预算检查的结果。
type BudgetResult struct {
	Allowed bool
	// Period 是触发拒绝的窗口：day / week；Kind 是维度：tokens / cost。
	Period string
	Kind   string
	// State 是检查时该范围的已用量（含在途预留，不含本次估算）。
	State BudgetState
}

// budgetEntry 是一笔已结算（或回填）的用量。
type budgetEntry struct {
	at     time.Time
	tokens int64
	cost   float64
}

// budgetHold 是在途预留：请求进门时占用，结算时按真实用量替换。
type budgetHold struct {
	scope  string
	at     time.Time
	tokens int64
	cost   float64
}

const (
	agentScopePrefix = "a\x00"
	modelScopePrefix = "m\x00"
)

func agentScope(key string) string { return agentScopePrefix + key }
func modelScope(ref string) string { return modelScopePrefix + ref }

// ReserveBudget 检查并预留一笔预算。
//
// id 是本次请求的唯一标识（请求 ID），用于之后 SettleBudget 结算；
// key 是预算范围（生产上用 client+agent）。被拒绝时不产生预留。
func (l *Limiter) ReserveBudget(id, key string, lim BudgetLimits, estTokens int64, estCost float64, now time.Time) BudgetResult {
	if estTokens < 0 {
		estTokens = 0
	}
	if estCost < 0 {
		estCost = 0
	}
	l.mu.Lock()
	defer l.mu.Unlock()

	scope := agentScope(key)
	st := l.budgetStateLocked(scope, now)
	if res := checkBudget(lim, st, estTokens, estCost); !res.Allowed {
		return res
	}
	if l.holds == nil {
		l.holds = make(map[string]budgetHold)
	}
	if _, exists := l.holds[id]; !exists {
		l.holds[id] = budgetHold{scope: scope, at: now, tokens: estTokens, cost: estCost}
	}
	return BudgetResult{Allowed: true, State: st}
}

// SettleBudget 用真实用量结算一次预留；没有对应预留时是空操作。
//
// tokens / cost <= 0 时只释放预留、不记入用量；window 记在预留发起时刻。
func (l *Limiter) SettleBudget(id string, tokens int64, cost float64) {
	l.mu.Lock()
	defer l.mu.Unlock()
	h, ok := l.holds[id]
	if !ok {
		return
	}
	delete(l.holds, id)
	if tokens <= 0 && cost <= 0 {
		return
	}
	l.addLocked(h.scope, h.at, tokens, cost)
}

// AddBudgetUsage 直接记入某个范围的一笔已用（重启回填用）；at 是发生时间。
func (l *Limiter) AddBudgetUsage(key string, tokens int64, cost float64, at time.Time) {
	if tokens <= 0 && cost <= 0 {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.addLocked(agentScope(key), at, tokens, cost)
}

// AddModelBudgetUsage 记入某个模型（provider/model）的一笔已用。
func (l *Limiter) AddModelBudgetUsage(ref string, tokens int64, cost float64, at time.Time) {
	if tokens <= 0 && cost <= 0 {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.addLocked(modelScope(ref), at, tokens, cost)
}

// BudgetUsed 返回该 (client, agent) 当前日/周已用量（含在途预留）。
func (l *Limiter) BudgetUsed(key string, now time.Time) BudgetState {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.budgetStateLocked(agentScope(key), now)
}

// ModelBudgetUsed 返回某个模型当前日/周已用量（含在途预留）。
func (l *Limiter) ModelBudgetUsed(ref string, now time.Time) BudgetState {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.budgetStateLocked(modelScope(ref), now)
}

// CheckModelBudget 检查模型预算是否还够本次估算（不预留，不改变状态）。
func (l *Limiter) CheckModelBudget(ref string, lim BudgetLimits, estTokens int64, now time.Time) BudgetResult {
	if estTokens < 0 {
		estTokens = 0
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	st := l.budgetStateLocked(modelScope(ref), now)
	return checkBudget(lim, st, estTokens, 0)
}

func checkBudget(lim BudgetLimits, st BudgetState, estTokens int64, estCost float64) BudgetResult {
	if lim.DailyTokens > 0 && st.DailyTokens+estTokens > lim.DailyTokens {
		return BudgetResult{Period: "day", Kind: "tokens", State: st}
	}
	if lim.DailyCost > 0 && st.DailyCost+estCost > lim.DailyCost {
		return BudgetResult{Period: "day", Kind: "cost", State: st}
	}
	if lim.WeeklyTokens > 0 && st.WeeklyTokens+estTokens > lim.WeeklyTokens {
		return BudgetResult{Period: "week", Kind: "tokens", State: st}
	}
	if lim.WeeklyCost > 0 && st.WeeklyCost+estCost > lim.WeeklyCost {
		return BudgetResult{Period: "week", Kind: "cost", State: st}
	}
	return BudgetResult{Allowed: true, State: st}
}

func (l *Limiter) addLocked(scope string, at time.Time, tokens int64, cost float64) {
	dayKey, weekKey := scope+"\x00day", scope+"\x00week"
	l.budgets[dayKey] = append(l.budgets[dayKey], budgetEntry{at: at, tokens: tokens, cost: cost})
	l.budgets[weekKey] = append(l.budgets[weekKey], budgetEntry{at: at, tokens: tokens, cost: cost})
}

// budgetStateLocked 汇总某范围的日/周已用量：已结算条目 + 在途预留。
func (l *Limiter) budgetStateLocked(scope string, now time.Time) BudgetState {
	var st BudgetState
	dayStart, weekStart := DayStart(now), WeekStart(now)
	dayKey, weekKey := scope+"\x00day", scope+"\x00week"
	dayLog := pruneBudget(l.budgets[dayKey], dayStart)
	weekLog := pruneBudget(l.budgets[weekKey], weekStart)
	l.budgets[dayKey] = dayLog
	l.budgets[weekKey] = weekLog
	for _, e := range dayLog {
		st.DailyTokens += e.tokens
		st.DailyCost += e.cost
	}
	for _, e := range weekLog {
		st.WeeklyTokens += e.tokens
		st.WeeklyCost += e.cost
	}
	for _, h := range l.holds {
		if h.scope != scope {
			continue
		}
		if !h.at.Before(dayStart) {
			st.DailyTokens += h.tokens
			st.DailyCost += h.cost
		}
		if !h.at.Before(weekStart) {
			st.WeeklyTokens += h.tokens
			st.WeeklyCost += h.cost
		}
	}
	return st
}

// DayStart 返回本地零点。
func DayStart(now time.Time) time.Time {
	y, m, d := now.Date()
	return time.Date(y, m, d, 0, 0, 0, 0, now.Location())
}

// WeekStart 返回本地周一零点。
func WeekStart(now time.Time) time.Time {
	day := DayStart(now)
	offset := (int(day.Weekday()) + 6) % 7 // 周一=0
	return day.AddDate(0, 0, -offset)
}

func pruneBudget(log []budgetEntry, start time.Time) []budgetEntry {
	i := 0
	for i < len(log) && log[i].at.Before(start) {
		i++
	}
	if i == 0 {
		return log
	}
	return log[i:]
}

// SeedBudget 回填某个 (client, agent) 的日/周已用量（重启恢复用）。
// at 是回填发生时间（通常为当前时间），仅用于窗口裁剪。
func (l *Limiter) SeedBudget(key string, day, week BudgetState, at time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.seedLocked(agentScope(key), day, week, at)
}

// SeedModelBudget 回填某个模型的日/周已用量（重启恢复用）。
func (l *Limiter) SeedModelBudget(ref string, day, week BudgetState, at time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.seedLocked(modelScope(ref), day, week, at)
}

func (l *Limiter) seedLocked(scope string, day, week BudgetState, at time.Time) {
	if day.DailyTokens > 0 || day.DailyCost > 0 {
		k := scope + "\x00day"
		l.budgets[k] = append(l.budgets[k], budgetEntry{at: at, tokens: day.DailyTokens, cost: day.DailyCost})
	}
	if week.WeeklyTokens > 0 || week.WeeklyCost > 0 {
		k := scope + "\x00week"
		l.budgets[k] = append(l.budgets[k], budgetEntry{at: at, tokens: week.WeeklyTokens, cost: week.WeeklyCost})
	}
}

// ModelTokensSince 返回某模型自 since 起已结算的 token 数（按模型预算日志，
// 只统计当天的条目）。用于暂停时段内「本时段已用多少」判断。
func (l *Limiter) ModelTokensSince(ref string, since, now time.Time) int64 {
	l.mu.Lock()
	defer l.mu.Unlock()
	var sum int64
	for _, e := range pruneBudget(l.budgets[modelScope(ref)+"\x00day"], DayStart(now)) {
		if !e.at.Before(since) {
			sum += e.tokens
		}
	}
	return sum
}
