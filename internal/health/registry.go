// Package health 维护每个模型渠道的健康状态：熔断、失败率、首包超时与延迟滑动窗口（§5.3 / §5.6）。
//
// 状态机：
//
//	closed ──连续失败 / 连续首包超时 / 窗口失败率超阈值──▶ open
//	open ──cooldown 到期──▶ half-open（只放行一个探测请求）
//	half-open ──探测成功──▶ closed；──探测失败──▶ open（立即重新熔断）
//
// 实现刻意保持简单：网关需要的是「首包超时 / 连续失败」这类定制信号，
// 第三方熔断库反而碍事。状态按模型 ID 记录，由 sync.Mutex 保护，可并发读写。
package health

import (
	"sort"
	"sync"
	"time"
)

// Config 是熔断参数。零值字段回落到默认值。
type Config struct {
	FailureThreshold      int           // 连续失败达到该次数即熔断
	Cooldown              time.Duration // 熔断持续时间，到期后进入半开
	ProbeTimeout          time.Duration // 半开探测超过该时长未归还则释放名额
	TimeoutThreshold      int           // 连续首包超时达到该次数即熔断
	FailureRateWindow     int           // 失败率滑动窗口大小（请求数）
	FailureRateMinSamples int           // 窗口内样本不足该数时不按失败率判定
	FailureRateThreshold  float64       // 窗口内失败率达到该值即熔断；0 表示关闭该信号
	LatencyWindow         int           // 延迟滑动窗口样本数
}

// DefaultConfig 返回默认参数：连续 5 次失败或 3 次首包超时熔断 30 秒。
//
// 失败率信号默认关闭（FailureRateThreshold 为 0）：它会在渠道只是间歇性出错时
// 把流量切走，属于路由行为的改变，需要显式开启（如 0.5 + 至少 20 个样本）。
func DefaultConfig() Config {
	return Config{
		FailureThreshold:      5,
		Cooldown:              30 * time.Second,
		ProbeTimeout:          30 * time.Second,
		TimeoutThreshold:      3,
		FailureRateWindow:     50,
		FailureRateMinSamples: 20,
		FailureRateThreshold:  0,
		LatencyWindow:         50,
	}
}

func (c Config) withDefaults() Config {
	d := DefaultConfig()
	if c.FailureThreshold <= 0 {
		c.FailureThreshold = d.FailureThreshold
	}
	if c.Cooldown <= 0 {
		c.Cooldown = d.Cooldown
	}
	if c.ProbeTimeout <= 0 {
		c.ProbeTimeout = d.ProbeTimeout
	}
	if c.TimeoutThreshold <= 0 {
		c.TimeoutThreshold = d.TimeoutThreshold
	}
	if c.FailureRateWindow <= 0 {
		c.FailureRateWindow = d.FailureRateWindow
	}
	if c.FailureRateMinSamples <= 0 {
		c.FailureRateMinSamples = d.FailureRateMinSamples
	}
	if c.FailureRateThreshold < 0 {
		c.FailureRateThreshold = 0
	}
	if c.LatencyWindow <= 0 {
		c.LatencyWindow = d.LatencyWindow
	}
	return c
}

// Status 是一个模型渠道的健康快照。
type Status struct {
	Healthy             bool          `json:"healthy"`
	HalfOpen            bool          `json:"half_open"`
	ConsecutiveFailures int           `json:"consecutive_failures"`
	ConsecutiveTimeouts int           `json:"consecutive_timeouts"`
	FailureRate         float64       `json:"failure_rate"`
	RateSamples         int           `json:"rate_samples"`
	OpenUntil           time.Time     `json:"open_until,omitempty"`
	LatencyP95          time.Duration `json:"latency_p95"`
	Samples             int           `json:"samples"`
}

// Registry 是健康状态注册表。零值不可用，请用 New 或 NewWith。
type Registry struct {
	mu     sync.Mutex
	models map[string]*state
	cfg    Config
	// now 是读取当前时间的时钟。测试可替换，使时间相关的断言可复现。
	now func() time.Time
}

type state struct {
	failures   int
	timeouts   int
	openUntil  time.Time
	probing    bool
	probeUntil time.Time

	outcomes  []bool // 失败率滑动窗口，true 表示成功
	next      int    // 下一次写入的位置
	latencies []time.Duration
}

// New 创建默认参数的注册表。
func New() *Registry { return NewWith(DefaultConfig()) }

// NewWith 按指定参数创建注册表，零值字段使用默认值。
func NewWith(cfg Config) *Registry {
	return &Registry{models: make(map[string]*state), cfg: cfg.withDefaults(), now: time.Now}
}

// SetClock 替换读取当前时间的时钟，仅供测试使用。
// 生产代码不应调用：熔断状态的语义依赖真实时间。
func (r *Registry) SetClock(now func() time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if now == nil {
		now = time.Now
	}
	r.now = now
}

// clock 返回当前时间。调用方必须已持有锁。
func (r *Registry) clock() time.Time {
	if r.now == nil {
		return time.Now()
	}
	return r.now()
}

// SetConfig 热替换熔断参数，已有的状态保留。
func (r *Registry) SetConfig(cfg Config) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.cfg = cfg.withDefaults()
}

func (r *Registry) get(model string) *state {
	s, ok := r.models[model]
	if !ok {
		s = &state{}
		r.models[model] = s
	}
	return s
}

// Healthy 判断模型当前是否可选：closed，或 half-open 且没有探测请求在途。
// 这是路由硬过滤使用的只读视图，不占用探测名额（§5.3）。
func (r *Registry) Healthy(model string, now time.Time) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	s, ok := r.models[model]
	if !ok {
		return true
	}
	return r.selectable(s, now)
}

func (r *Registry) selectable(s *state, now time.Time) bool {
	if s.openUntil.IsZero() {
		return true
	}
	if now.Before(s.openUntil) {
		return false
	}
	return !r.probeActive(s, now)
}

// probeActive 判断半开探测是否在途；超时的探测自动释放名额，避免泄漏。
func (r *Registry) probeActive(s *state, now time.Time) bool {
	if !s.probing {
		return false
	}
	if now.Before(s.probeUntil) {
		return true
	}
	s.probing = false
	return false
}

// Admit 在真正调用上游前申请一次调用许可。
//
// closed 恒为 true；open 为 false；half-open 时只给第一个申请者探测名额，
// 其余请求应改走兜底链，避免恢复中的渠道被并发请求打垮。
// 每次返回 true 的调用都必须以 RecordSuccess / RecordFailure / RecordTimeout / Release 之一收尾。
func (r *Registry) Admit(model string, now time.Time) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	s := r.get(model)
	if s.openUntil.IsZero() {
		return true
	}
	if now.Before(s.openUntil) {
		return false
	}
	if r.probeActive(s, now) {
		return false
	}
	s.probing = true
	s.probeUntil = now.Add(r.cfg.ProbeTimeout)
	return true
}

// Release 归还半开探测名额但不记录结果：用于客户端取消、配置错误等非渠道故障。
func (r *Registry) Release(model string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if s, ok := r.models[model]; ok {
		s.probing = false
	}
}

// RecordSuccess 记录一次成功调用：关闭熔断并顺延延迟样本。
func (r *Registry) RecordSuccess(model string, latency time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()
	s := r.get(model)
	s.failures = 0
	s.timeouts = 0
	s.openUntil = time.Time{}
	s.probing = false
	s.push(true, r.cfg.FailureRateWindow)
	if latency > 0 {
		s.latencies = append(s.latencies, latency)
		if len(s.latencies) > r.cfg.LatencyWindow {
			s.latencies = s.latencies[len(s.latencies)-r.cfg.LatencyWindow:]
		}
	}
}

// RecordFailure 记录一次失败调用（非首包超时类）。
func (r *Registry) RecordFailure(model string, now time.Time) {
	r.recordBad(model, now, false)
}

// RecordTimeout 记录一次首包超时：除计入失败外，连续超时达到 TimeoutThreshold 即熔断（§5.6）。
func (r *Registry) RecordTimeout(model string, now time.Time) {
	r.recordBad(model, now, true)
}

func (r *Registry) recordBad(model string, now time.Time, timeout bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	s := r.get(model)
	halfOpen := !s.openUntil.IsZero() && !now.Before(s.openUntil)
	s.probing = false
	s.failures++
	if timeout {
		s.timeouts++
	}
	s.push(false, r.cfg.FailureRateWindow)

	if halfOpen {
		// 半开探测失败：立即重新熔断，不看阈值。
		r.trip(s, now)
		return
	}
	if s.failures >= r.cfg.FailureThreshold || s.timeouts >= r.cfg.TimeoutThreshold || r.rateTripped(s) {
		r.trip(s, now)
	}
}

// trip 打开熔断并清空失败率窗口：恢复后从干净的状态重新统计。
func (r *Registry) trip(s *state, now time.Time) {
	s.openUntil = now.Add(r.cfg.Cooldown)
	s.outcomes = s.outcomes[:0]
	s.next = 0
}

// push 把一次结果写入失败率滑动窗口：窗口未满时追加，
// 已满时覆盖最旧的样本；参数热变更导致窗口变小时只保留最近的 window 个。
func (s *state) push(ok bool, window int) {
	if len(s.outcomes) > window {
		s.outcomes = append(s.outcomes[:0], s.outcomes[len(s.outcomes)-window:]...)
		s.next = 0
	}
	if len(s.outcomes) < window {
		s.outcomes = append(s.outcomes, ok)
	} else {
		s.outcomes[s.next] = ok
	}
	s.next = (s.next + 1) % window
}

// rateTripped 判断滑动窗口内的失败率是否达到阈值。
// 只在记录失败时调用：窗口内失败率只会在失败时上升，由一次成功触发熔断反而不自然。
func (r *Registry) rateTripped(s *state) bool {
	if r.cfg.FailureRateThreshold <= 0 || len(s.outcomes) < r.cfg.FailureRateMinSamples {
		return false
	}
	return failureRate(s.outcomes) >= r.cfg.FailureRateThreshold
}

func failureRate(outcomes []bool) float64 {
	if len(outcomes) == 0 {
		return 0
	}
	bad := 0
	for _, ok := range outcomes {
		if !ok {
			bad++
		}
	}
	return float64(bad) / float64(len(outcomes))
}

// LatencyP95 返回延迟窗口的 P95；没有样本时返回 0。
func (r *Registry) LatencyP95(model string) time.Duration {
	r.mu.Lock()
	defer r.mu.Unlock()
	s, ok := r.models[model]
	if !ok || len(s.latencies) == 0 {
		return 0
	}
	return p95(s.latencies)
}

func p95(latencies []time.Duration) time.Duration {
	if len(latencies) == 0 {
		return 0
	}
	sorted := append([]time.Duration(nil), latencies...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })
	idx := (len(sorted)*95 + 99) / 100
	if idx > 0 {
		idx--
	}
	return sorted[idx]
}

// Snapshot 返回全部模型的健康快照，用于 /admin/status 与指标。
//
// 观察时刻取自注入时钟。测试用 SetClock 固定时间，
// 避免「写死的基准时间一过，断言随日历漂移」。
func (r *Registry) Snapshot() map[string]Status {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.snapshotAt(r.clock())
}

// SnapshotAt 按指定时刻返回健康快照，供需要显式观察时刻的调用方与测试使用。
func (r *Registry) SnapshotAt(now time.Time) map[string]Status {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.snapshotAt(now)
}

// snapshotAt 生成快照。调用方必须已持有锁。
func (r *Registry) snapshotAt(now time.Time) map[string]Status {
	out := make(map[string]Status, len(r.models))
	for name, s := range r.models {
		expired := !s.openUntil.IsZero() && !now.Before(s.openUntil)
		out[name] = Status{
			Healthy:             r.selectable(s, now),
			HalfOpen:            expired,
			ConsecutiveFailures: s.failures,
			ConsecutiveTimeouts: s.timeouts,
			FailureRate:         failureRate(s.outcomes),
			RateSamples:         len(s.outcomes),
			OpenUntil:           s.openUntil,
			LatencyP95:          p95(s.latencies),
			Samples:             len(s.latencies),
		}
	}
	return out
}
