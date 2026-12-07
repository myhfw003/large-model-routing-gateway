// Package health 维护每个模型渠道的健康状态：连续失败熔断与延迟滑动窗口（§5.3 / §12）。
//
// 实现刻意保持简单：网关需要的是「首包超时 / 连续失败」这类定制信号，
// 第三方熔断库反而碍事。状态按模型 ID 记录，由 sync.RWMutex 保护，可并发读写。
package health

import (
	"sort"
	"sync"
	"time"
)

// Status 是一个模型渠道的健康快照。
type Status struct {
	Healthy             bool          `json:"healthy"`
	ConsecutiveFailures int           `json:"consecutive_failures"`
	OpenUntil           time.Time     `json:"open_until,omitempty"`
	LatencyP95          time.Duration `json:"latency_p95"`
	Samples             int           `json:"samples"`
}

// Registry 是健康状态注册表。零值不可用，请用 New。
type Registry struct {
	mu               sync.RWMutex
	models           map[string]*state
	failureThreshold int
	cooldown         time.Duration
	window           int
}

type state struct {
	failures  int
	openUntil time.Time
	latencies []time.Duration
}

// New 创建默认参数的注册表：连续 5 次失败熔断 30 秒，延迟窗口 50 个样本。
func New() *Registry {
	return &Registry{
		models:           make(map[string]*state),
		failureThreshold: 5,
		cooldown:         30 * time.Second,
		window:           50,
	}
}

func (r *Registry) get(model string) *state {
	s, ok := r.models[model]
	if !ok {
		s = &state{}
		r.models[model] = s
	}
	return s
}

// Healthy 判断模型当前是否可用。熔断到期后自动恢复（半开由下一次调用结果决定）。
func (r *Registry) Healthy(model string, now time.Time) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	s, ok := r.models[model]
	if !ok {
		return true
	}
	return s.openUntil.IsZero() || !now.Before(s.openUntil)
}

// RecordSuccess 记录一次成功调用并顺延延迟样本。
func (r *Registry) RecordSuccess(model string, latency time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()
	s := r.get(model)
	s.failures = 0
	s.openUntil = time.Time{}
	if latency > 0 {
		s.latencies = append(s.latencies, latency)
		if len(s.latencies) > r.window {
			s.latencies = s.latencies[len(s.latencies)-r.window:]
		}
	}
}

// RecordFailure 记录一次失败；达到阈值后熔断。
func (r *Registry) RecordFailure(model string, now time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	s := r.get(model)
	s.failures++
	if s.failures >= r.failureThreshold {
		s.openUntil = now.Add(r.cooldown)
	}
}

// LatencyP95 返回延迟窗口的 P95；没有样本时返回 0。
func (r *Registry) LatencyP95(model string) time.Duration {
	r.mu.RLock()
	defer r.mu.RUnlock()
	s, ok := r.models[model]
	if !ok || len(s.latencies) == 0 {
		return 0
	}
	sorted := append([]time.Duration(nil), s.latencies...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })
	idx := (len(sorted)*95 + 99) / 100
	if idx > 0 {
		idx--
	}
	return sorted[idx]
}

// Snapshot 返回全部模型的健康快照，用于 /admin/status。
func (r *Registry) Snapshot() map[string]Status {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make(map[string]Status, len(r.models))
	for name, s := range r.models {
		latencies := append([]time.Duration(nil), s.latencies...)
		sort.Slice(latencies, func(i, j int) bool { return latencies[i] < latencies[j] })
		var p95 time.Duration
		if len(latencies) > 0 {
			idx := (len(latencies)*95 + 99) / 100
			if idx > 0 {
				idx--
			}
			p95 = latencies[idx]
		}
		out[name] = Status{
			Healthy:             s.openUntil.IsZero() || !time.Now().Before(s.openUntil),
			ConsecutiveFailures: s.failures,
			OpenUntil:           s.openUntil,
			LatencyP95:          p95,
			Samples:             len(s.latencies),
		}
	}
	return out
}
