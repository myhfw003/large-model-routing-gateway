// Package limit 实现按 (clientID, agent) 的 RPM / TPM 滑动窗口与并发限制（§4.14）。
package limit

import (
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
