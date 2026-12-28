// Package limit 实现按 (clientID, agent) 的 RPM / TPM 滑动窗口与并发限制（§4.14）。
package limit

import (
	"context"
	"sync"
	"time"
)

// Limiter 是进程内限流器。单进程部署下用互斥锁即可保证正确性；
// 阈值 <=0 表示不限制。
type Limiter struct {
	mu       sync.Mutex
	global   int
	active   map[string]int
	reqLog   map[string][]time.Time
	tokenLog map[string][]tokenEntry
	budgets  map[string][]budgetEntry
}

type budgetEntry struct {
	at     time.Time
	tokens int64
}

type tokenEntry struct {
	at     time.Time
	tokens int
}

// New 创建限流器。
func New() *Limiter {
	return &Limiter{
		active:   make(map[string]int),
		reqLog:   make(map[string][]time.Time),
		tokenLog: make(map[string][]tokenEntry),
		budgets:  make(map[string][]budgetEntry),
	}
}

// Acquire 申请并发槽位；返回的 release 必须且只能调用一次。
func (l *Limiter) Acquire(key string, perAgent, globalLimit int) (release func(), ok bool) {
	l.mu.Lock()
	defer l.mu.Unlock()

	if globalLimit > 0 && l.global >= globalLimit {
		return func() {}, false
	}
	if perAgent > 0 && l.active[key] >= perAgent {
		return func() {}, false
	}
	l.global++
	l.active[key]++

	released := false
	return func() {
		l.mu.Lock()
		defer l.mu.Unlock()
		if released {
			return
		}
		released = true
		if l.global > 0 {
			l.global--
		}
		if l.active[key] > 0 {
			l.active[key]--
		}
		if l.active[key] == 0 {
			delete(l.active, key)
		}
	}, true
}

// AllowRequests 判断 RPM 是否允许。窗口为最近 1 分钟。
func (l *Limiter) AllowRequests(key string, rpm int, now time.Time) bool {
	if rpm <= 0 {
		return true
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	cutoff := now.Add(-time.Minute)
	log := pruneTimes(l.reqLog[key], cutoff)
	if len(log) >= rpm {
		l.reqLog[key] = log
		return false
	}
	l.reqLog[key] = append(log, now)
	return true
}

// AllowTokens 判断 TPM 是否允许（按估算输入 token 预扣）。
func (l *Limiter) AllowTokens(key string, tpm int, tokens int, now time.Time) bool {
	if tpm <= 0 || tokens <= 0 {
		return true
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	cutoff := now.Add(-time.Minute)
	log := pruneTokens(l.tokenLog[key], cutoff)
	sum := 0
	for _, e := range log {
		sum += e.tokens
	}
	if sum+tokens > tpm {
		l.tokenLog[key] = log
		return false
	}
	l.tokenLog[key] = append(log, tokenEntry{at: now, tokens: tokens})
	return true
}

// TokensUsed 返回该键最近一分钟已计入的 token 量。
//
// 供拒绝时说明「这一分钟已经用了多少」，让限流原因在日志里一目了然。
func (l *Limiter) TokensUsed(key string, now time.Time) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	cutoff := now.Add(-time.Minute)
	log := pruneTokens(l.tokenLog[key], cutoff)
	l.tokenLog[key] = log
	sum := 0
	for _, e := range log {
		sum += e.tokens
	}
	return sum
}

func pruneTimes(log []time.Time, cutoff time.Time) []time.Time {
	i := 0
	for i < len(log) && log[i].Before(cutoff) {
		i++
	}
	if i == 0 {
		return log
	}
	return log[i:]
}

func pruneTokens(log []tokenEntry, cutoff time.Time) []tokenEntry {
	i := 0
	for i < len(log) && log[i].at.Before(cutoff) {
		i++
	}
	if i == 0 {
		return log
	}
	return log[i:]
}

// AcquireWait 申请并发槽位；槽位满时最多等 wait（>0）让已有请求腾出位置，
// 期间响应 ctx 取消。返回的 release 必须且只能调用一次（未拿到时也是空操作）。
//
// 参考 magpie 的并发 lane 排队：多 subagent 并发时把请求短暂排在门口，
// 而不是立刻 429 让客户端重试。
func (l *Limiter) AcquireWait(ctx context.Context, key string, perAgent, globalLimit int, wait time.Duration) (release func(), ok bool) {
	release, ok = l.Acquire(key, perAgent, globalLimit)
	if ok || wait <= 0 {
		return release, ok
	}
	deadline := time.NewTimer(wait)
	defer deadline.Stop()
	for {
		select {
		case <-ctx.Done():
			return func() {}, false
		case <-deadline.C:
			return func() {}, false
		case <-time.After(20 * time.Millisecond):
		}
		if release, ok = l.Acquire(key, perAgent, globalLimit); ok {
			return release, true
		}
	}
}

// AllowBudgets 同时检查日/周 token 预算（都通过才计入），返回拒绝的周期
// （"" 表示通过）与各自当前已用量。daily/weekly <= 0 表示不限。
func (l *Limiter) AllowBudgets(key string, daily, weekly int64, tokens int64, now time.Time) (denied string, dayUsed, weekUsed int64) {
	if tokens < 0 {
		tokens = 0
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	dayStart, weekStart := dayPeriodStart(now), weekPeriodStart(now)
	dayKey, weekKey := key+"\x00day", key+"\x00week"
	dayLog := pruneBudget(l.budgets[dayKey], dayStart)
	weekLog := pruneBudget(l.budgets[weekKey], weekStart)
	for _, e := range dayLog {
		dayUsed += e.tokens
	}
	for _, e := range weekLog {
		weekUsed += e.tokens
	}
	if daily > 0 && dayUsed+tokens > daily {
		l.budgets[dayKey] = dayLog
		l.budgets[weekKey] = weekLog
		return "day", dayUsed, weekUsed
	}
	if weekly > 0 && weekUsed+tokens > weekly {
		l.budgets[dayKey] = dayLog
		l.budgets[weekKey] = weekLog
		return "week", dayUsed, weekUsed
	}
	if tokens > 0 {
		dayLog = append(dayLog, budgetEntry{at: now, tokens: tokens})
		weekLog = append(weekLog, budgetEntry{at: now, tokens: tokens})
	}
	l.budgets[dayKey] = dayLog
	l.budgets[weekKey] = weekLog
	return "", dayUsed, weekUsed
}

// BudgetUsed 返回该键当前日/周已用 token。
func (l *Limiter) BudgetUsed(key string, now time.Time) (dayUsed, weekUsed int64) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, e := range pruneBudget(l.budgets[key+"\x00day"], dayPeriodStart(now)) {
		dayUsed += e.tokens
	}
	for _, e := range pruneBudget(l.budgets[key+"\x00week"], weekPeriodStart(now)) {
		weekUsed += e.tokens
	}
	return dayUsed, weekUsed
}

func dayPeriodStart(now time.Time) time.Time {
	y, m, d := now.Date()
	return time.Date(y, m, d, 0, 0, 0, 0, now.Location())
}

// weekPeriodStart 返回本地周一零点。
func weekPeriodStart(now time.Time) time.Time {
	day := dayPeriodStart(now)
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
