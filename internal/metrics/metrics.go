// Package metrics 暴露 Prometheus 指标（§8）。
package metrics

import (
	"net/http"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	dto "github.com/prometheus/client_model/go"

	"github.com/myhfw003/large-model-routing-gateway/internal/protocol/ir"
)

// Metrics 持有网关的全部指标，使用独立 Registry 便于测试。
type Metrics struct {
	reg         *prometheus.Registry
	requests    *prometheus.CounterVec
	duration    *prometheus.HistogramVec
	ttft        *prometheus.HistogramVec
	tokens      *prometheus.CounterVec
	cost        *prometheus.CounterVec
	cacheHits   *prometheus.CounterVec
	quota       *prometheus.GaugeVec
	breaker     *prometheus.GaugeVec
	halfOpen    *prometheus.GaugeVec
	shadowRuns  *prometheus.CounterVec
	shadowSkips *prometheus.CounterVec
	shadowCost  *prometheus.CounterVec
	deferred    *prometheus.CounterVec
	prefixBreak *prometheus.CounterVec
	// bypass 统计「客户端点名模型、绕过自动路由」的请求（§17.4）。
	//
	// 这是订阅额度闲置的根因：客户端发的是具体模型名而不是 auto，
	// 网关只能按固定模型处理，永远不会考虑额度更充足的订阅模型。
	bypass *prometheus.CounterVec
}

// New 创建并注册指标。
func New() *Metrics {
	m := &Metrics{
		reg: prometheus.NewRegistry(),
		requests: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "llmgw_requests_total", Help: "请求数（按协议/Agent/模型/状态）",
		}, []string{"protocol", "client", "agent", "model", "tier", "status"}),
		duration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name: "llmgw_request_duration_seconds", Help: "请求总耗时",
			Buckets: prometheus.DefBuckets,
		}, []string{"protocol", "client", "agent"}),
		ttft: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name: "llmgw_ttft_seconds", Help: "流式首包耗时",
			Buckets: []float64{0.05, 0.1, 0.25, 0.5, 1, 2, 5, 10, 30},
		}, []string{"model"}),
		tokens: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "llmgw_tokens_total", Help: "token 用量",
		}, []string{"client", "model", "type"}),
		cost: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "llmgw_cost_yuan_total", Help: "成本（元）",
		}, []string{"client", "model", "provider"}),
		cacheHits: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "llmgw_cache_hits_total", Help: "L1 缓存命中数",
		}, []string{"client", "protocol"}),
		quota: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "llmgw_quota_remaining_percent", Help: "订阅窗口剩余百分比",
		}, []string{"plan"}),
		breaker: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "llmgw_circuit_open", Help: "熔断状态（1=不可选：打开，或半开且探测在途）",
		}, []string{"model"}),
		halfOpen: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "llmgw_circuit_half_open", Help: "熔断器处于半开（冷却已到期）",
		}, []string{"model"}),
		shadowRuns: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "llmgw_shadow_requests_total", Help: "影子流量对比数（按状态/主模型/影子模型）",
		}, []string{"status", "primary_model", "shadow_model"}),
		shadowSkips: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "llmgw_shadow_skipped_total", Help: "影子流量未抽样数（按原因）",
		}, []string{"reason"}),
		shadowCost: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "llmgw_shadow_cost_yuan_total", Help: "影子调用额外成本（元）",
		}, []string{"client", "model", "provider"}),
		deferred: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "llmgw_deferred_tasks_total", Help: "分时段调度任务数（按状态）",
		}, []string{"status"}),
		prefixBreak: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "llmgw_prefix_breaks_total", Help: "稳定前缀校验发现的前缀变化数（按原因）",
		}, []string{"client", "agent", "reason"}),
		bypass: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "llmgw_auto_route_bypassed_total",
			Help: "客户端点名模型、绕过自动路由的请求数（按 client/agent/模型）",
		}, []string{"client", "agent", "model"}),
	}
	m.reg.MustRegister(m.requests, m.duration, m.ttft, m.tokens, m.cost, m.cacheHits, m.quota, m.breaker, m.halfOpen,
		m.shadowRuns, m.shadowSkips, m.shadowCost, m.deferred, m.prefixBreak, m.bypass)
	return m
}

// collectors 返回全部注册的采集器。新增指标时必须加到这里，
// 看板一致性测试靠它枚举指标名与标签（不依赖指标是否已被观测过）。
func (m *Metrics) collectors() []prometheus.Collector {
	return []prometheus.Collector{
		m.requests, m.duration, m.ttft, m.tokens, m.cost, m.cacheHits, m.quota, m.breaker, m.halfOpen,
		m.shadowRuns, m.shadowSkips, m.shadowCost, m.deferred, m.prefixBreak, m.bypass,
	}
}

// Handler 返回 /metrics handler。
func (m *Metrics) Handler() http.Handler {
	return promhttp.HandlerFor(m.reg, promhttp.HandlerOpts{})
}

// ObserveRequest 记录一次请求结果。client 是虚拟 Key 名称，用于按 Agent 与租户归因（§8）。
func (m *Metrics) ObserveRequest(protocol, client, agent, model, tier, status string, dur, ttftDur time.Duration) {
	if m == nil {
		return
	}
	m.requests.WithLabelValues(protocol, client, agent, model, tier, status).Inc()
	m.duration.WithLabelValues(protocol, client, agent).Observe(dur.Seconds())
	if ttftDur > 0 {
		m.ttft.WithLabelValues(model).Observe(ttftDur.Seconds())
	}
}

// ObserveUsage 记录 token 用量。
func (m *Metrics) ObserveUsage(client, model string, u ir.Usage) {
	if m == nil {
		return
	}
	m.tokens.WithLabelValues(client, model, "input").Add(float64(u.InputTokens))
	m.tokens.WithLabelValues(client, model, "output").Add(float64(u.OutputTokens))
	m.tokens.WithLabelValues(client, model, "cache_read").Add(float64(u.CacheReadTokens))
}

// ObserveCost 记录成本。
func (m *Metrics) ObserveCost(client, model, provider string, yuan float64) {
	if m == nil || yuan <= 0 {
		return
	}
	m.cost.WithLabelValues(client, model, provider).Add(yuan)
}

// CacheHit 记录缓存命中。
func (m *Metrics) CacheHit(client, protocol string) {
	if m == nil {
		return
	}
	m.cacheHits.WithLabelValues(client, protocol).Inc()
}

// SetQuota 设置额度 gauge。
func (m *Metrics) SetQuota(plan string, pct float64) {
	if m == nil {
		return
	}
	m.quota.WithLabelValues(plan).Set(pct)
}

// SetBreaker 设置熔断 gauge：open 表示当前不可选，halfOpen 表示冷却已到期、正在探测恢复。
func (m *Metrics) SetBreaker(model string, open, halfOpen bool) {
	if m == nil {
		return
	}
	m.breaker.WithLabelValues(model).Set(boolValue(open))
	m.halfOpen.WithLabelValues(model).Set(boolValue(halfOpen))
}

func boolValue(v bool) float64 {
	if v {
		return 1
	}
	return 0
}

// ShadowSkipped 记录一次未抽样。
func (m *Metrics) ShadowSkipped(reason string) {
	if m == nil {
		return
	}
	m.shadowSkips.WithLabelValues(reason).Inc()
}

// PrefixBreak 记录一次前缀变化（system / tools / history / trimmed）。
func (m *Metrics) PrefixBreak(client, agent, reason string) {
	if m == nil {
		return
	}
	m.prefixBreak.WithLabelValues(client, agent, reason).Inc()
}

// DeferredTask 记录一次延迟任务状态变化（queued / executed / error / rejected）。
func (m *Metrics) DeferredTask(status string) {
	if m == nil {
		return
	}
	m.deferred.WithLabelValues(status).Inc()
}

// ObserveShadow 记录一次影子对比的结果与额外成本。
func (m *Metrics) ObserveShadow(client, status, primaryModel, shadowModel string, yuan float64, provider string) {
	if m == nil {
		return
	}
	m.shadowRuns.WithLabelValues(status, primaryModel, shadowModel).Inc()
	if yuan > 0 {
		m.shadowCost.WithLabelValues(client, shadowModel, provider).Add(yuan)
	}
}

// AutoRouteBypassed 记录一次「客户端点名模型、绕过自动路由」。
//
// pinSource 为 request 时说明是客户端在请求体里点名了具体模型，
// 这类请求不会经过复杂度评分与订阅加权，因此订阅额度不会被优先使用（§17.4）。
func (m *Metrics) AutoRouteBypassed(client, agent, model string) {
	if m == nil {
		return
	}
	m.bypass.WithLabelValues(client, agent, model).Inc()
}

// AutoRouteBypassedTotal 返回绕过自动路由的请求总数与按模型的明细。
//
// 供 `llmgw status` 展示「有多少请求因为客户端点名模型而绕过了自动路由」，
// 让订阅额度闲置这件事无需翻决策日志就能发现。
func (m *Metrics) AutoRouteBypassedTotal() (float64, map[string]float64) {
	if m == nil {
		return 0, nil
	}
	ch := make(chan prometheus.Metric, 64)
	go func() {
		m.bypass.Collect(ch)
		close(ch)
	}()

	var total float64
	byModel := map[string]float64{}
	for metric := range ch {
		dto := &dto.Metric{}
		if err := metric.Write(dto); err != nil {
			continue
		}
		v := dto.GetCounter().GetValue()
		total += v
		model := ""
		for _, label := range dto.GetLabel() {
			if label.GetName() == "model" {
				model = label.GetValue()
			}
		}
		byModel[model] += v
	}
	return total, byModel
}
