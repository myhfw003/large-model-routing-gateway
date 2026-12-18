package server

import (
	"context"
	"log"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/myhfw003/large-model-routing-gateway/internal/config"
	"github.com/myhfw003/large-model-routing-gateway/internal/cost"
	"github.com/myhfw003/large-model-routing-gateway/internal/protocol/ir"
	"github.com/myhfw003/large-model-routing-gateway/internal/router"
	"github.com/myhfw003/large-model-routing-gateway/internal/telemetry"
)

// 影子流量（§8）：按比例把同一请求额外发给强模型，只记录不返回。
//
// 约束：
//   - 只在主路由落到非 strong 档时抽样——strong 档与影子基线同档，对比没有信息量；
//   - 固定模型（pin）是客户端的显式选择，不抽样；
//   - 影子调用走独立的 context 与超时，不受客户端断开影响，也不写健康状态与限流计数，
//     保证可观测性永远不影响主链路；
//   - 影子调用真实消耗额度与费用，因此同样经过额度预扣与结算，并计入独立指标。

// 跳过抽样的原因。
const (
	shadowSkipDisabled   = "disabled"    // X-GW-Shadow: off
	shadowSkipPinned     = "pinned"      // 固定模型
	shadowSkipStrong     = "strong"      // 主路由已是 strong 档
	shadowSkipNotSampled = "not_sampled" // 未命中抽样
	shadowSkipNoModel    = "no_model"    // 没有可用的影子基线模型
	shadowSkipBusy       = "busy"        // 并发影子调用已达上限
)

// shadowCounters 是影子流量的运行计数。
type shadowCounters struct {
	started       atomic.Int64
	ok            atomic.Int64
	shadowErrors  atomic.Int64
	primaryErrors atomic.Int64
	skipDisabled  atomic.Int64
	skipPinned    atomic.Int64
	skipStrong    atomic.Int64
	skipSampled   atomic.Int64
	skipNoModel   atomic.Int64
	skipBusy      atomic.Int64
}

// Snapshot 返回计数快照。
func (c *shadowCounters) Snapshot() map[string]int64 {
	return map[string]int64{
		"started":             c.started.Load(),
		"ok":                  c.ok.Load(),
		"shadow_error":        c.shadowErrors.Load(),
		"primary_error":       c.primaryErrors.Load(),
		"skipped_disabled":    c.skipDisabled.Load(),
		"skipped_pinned":      c.skipPinned.Load(),
		"skipped_strong":      c.skipStrong.Load(),
		"skipped_not_sampled": c.skipSampled.Load(),
		"skipped_no_model":    c.skipNoModel.Load(),
		"skipped_busy":        c.skipBusy.Load(),
	}
}

func (c *shadowCounters) skip(reason string) {
	switch reason {
	case shadowSkipDisabled:
		c.skipDisabled.Add(1)
	case shadowSkipPinned:
		c.skipPinned.Add(1)
	case shadowSkipStrong:
		c.skipStrong.Add(1)
	case shadowSkipNotSampled:
		c.skipSampled.Add(1)
	case shadowSkipNoModel:
		c.skipNoModel.Add(1)
	case shadowSkipBusy:
		c.skipBusy.Add(1)
	}
}

// shadowJob 是一次影子对比：后台 goroutine 负责影子调用，主请求负责回填主侧结果。
type shadowJob struct {
	req       *ir.Request // 请求副本，影子调用专用
	model     config.ModelConfig
	estTokens int
	// bucket 是主链路的复杂度档位，影子模型同样按它定思考开关与强度。
	bucket string
	rec    telemetry.ShadowRecord

	once    sync.Once
	primary chan telemetry.Side
}

// setPrimary 回填主请求结果。重复调用只有第一次生效；nil job 是空操作。
func (j *shadowJob) setPrimary(side telemetry.Side) {
	if j == nil {
		return
	}
	j.once.Do(func() { j.primary <- side })
}

// abandon 在主请求没有产出结果时调用（失败、取消等）。
func (j *shadowJob) abandon() {
	j.setPrimary(telemetry.Side{OK: false})
}

// startShadow 判断本次请求是否参与影子对比；命中时启动后台 goroutine 并返回 job。
// 返回 nil 表示不抽样，主请求无需做任何事。
func (s *Server) startShadow(r *http.Request, req *ir.Request, decision *router.Decision, cfg *config.Config) *shadowJob {
	t := cfg.Telemetry
	if t.ShadowTrafficRatio <= 0 || s.shadow == nil || decision == nil {
		return nil
	}
	if req.Hints.ShadowOff {
		s.shadowStats.skip(shadowSkipDisabled)
		s.metrics.ShadowSkipped(shadowSkipDisabled)
		return nil
	}
	if decision.Mode == "pinned" {
		s.shadowStats.skip(shadowSkipPinned)
		s.metrics.ShadowSkipped(shadowSkipPinned)
		return nil
	}
	if decision.Tier == config.TierStrong {
		s.shadowStats.skip(shadowSkipStrong)
		s.metrics.ShadowSkipped(shadowSkipStrong)
		return nil
	}
	if !telemetry.ShadowSampled(req.RequestID, t.ShadowTrafficRatio) {
		s.shadowStats.skip(shadowSkipNotSampled)
		s.metrics.ShadowSkipped(shadowSkipNotSampled)
		return nil
	}
	m, ok := s.pickShadowModel(req, cfg, time.Now(), decision.EstimatedTokens)
	if !ok {
		s.shadowStats.skip(shadowSkipNoModel)
		s.metrics.ShadowSkipped(shadowSkipNoModel)
		return nil
	}
	limit := t.ShadowMaxConcurr
	if limit < 1 {
		limit = 1
	}
	if s.shadowInflight.Add(1) > int64(limit) {
		s.shadowInflight.Add(-1)
		s.shadowStats.skip(shadowSkipBusy)
		s.metrics.ShadowSkipped(shadowSkipBusy)
		return nil
	}

	decision.ShadowModel = m.ID
	job := &shadowJob{
		req:       req.Clone(),
		model:     m,
		estTokens: decision.EstimatedTokens,
		bucket:    decision.Bucket,
		primary:   make(chan telemetry.Side, 1),
		rec: telemetry.ShadowRecord{
			TS:              time.Now(),
			RequestID:       req.RequestID,
			Client:          clientName(r),
			Agent:           req.AgentProfile,
			Protocol:        req.Protocol,
			Mode:            decision.Mode,
			Complexity:      decision.Complexity,
			Bucket:          decision.Bucket,
			PrimaryModel:    decision.Model,
			PrimaryProvider: decision.Provider,
			PrimaryTier:     decision.Tier,
			ShadowModel:     m.ID,
			ShadowProvider:  m.Provider,
		},
	}
	job.req.Stream = false
	job.req.Pin = nil
	job.req.Model = m.ID

	s.shadowStats.started.Add(1)
	s.shadowWG.Add(1)
	go s.runShadow(job)
	return job
}

// pickShadowModel 选择影子基线模型。
//
// 显式配置 telemetry.shadow_model 时直接使用；否则在满足能力与健康约束的
// strong 档模型里取 quality 最高的，优先选额度闸门放行的模型。
func (s *Server) pickShadowModel(req *ir.Request, cfg *config.Config, now time.Time, est int) (config.ModelConfig, bool) {
	capable := func(m config.ModelConfig) bool {
		if !m.IsEnabled() || m.Tier != config.TierStrong {
			return false
		}
		if req.HasImage() && !m.HasCapability("vision") {
			return false
		}
		if len(req.Tools) > 0 && !m.HasCapability("tools") {
			return false
		}
		if req.Params.JSONMode && !m.HasCapability("json") {
			return false
		}
		if m.ContextLimit > 0 && est > m.ContextLimit {
			return false
		}
		if m.MaxOutput > 0 && req.Params.MaxOutputTokens > m.MaxOutput {
			return false
		}
		return true
	}

	if ref := cfg.Telemetry.ShadowModel; ref != "" {
		provider, id, ok := config.ParseRef(ref)
		if !ok {
			return config.ModelConfig{}, false
		}
		m, ok := cfg.ModelByRef(provider, id)
		if !ok || !capable(m) {
			return config.ModelConfig{}, false
		}
		return m, true
	}

	var best, bestAllowed *config.ModelConfig
	for i := range cfg.Models {
		m := cfg.Models[i]
		if !capable(m) {
			continue
		}
		if s.health != nil && !s.health.Healthy(m.ID, now) {
			continue
		}
		if best == nil || m.Quality > best.Quality {
			best = &m
		}
		if s.quota == nil {
			continue
		}
		if allowed, _ := s.quota.Allowed(m, est, now); allowed && (bestAllowed == nil || m.Quality > bestAllowed.Quality) {
			bestAllowed = &m
		}
	}
	if bestAllowed != nil {
		return *bestAllowed, true
	}
	if best != nil {
		return *best, true
	}
	return config.ModelConfig{}, false
}

// runShadow 执行影子调用，等主请求结果回填后写一条对比记录。
func (s *Server) runShadow(job *shadowJob) {
	defer s.shadowWG.Done()
	defer s.shadowInflight.Add(-1)

	cfg := s.cfg.Get()
	timeout := cfg.Telemetry.ShadowTimeout.Std()
	if timeout <= 0 {
		timeout = 120 * time.Second
	}

	rec := job.rec
	rec.Prompt, rec.Tools, rec.PromptHash = telemetry.RenderRequest(job.req, cfg.Telemetry.ShadowStoreContent)

	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	side, err := s.callShadow(ctx, job, cfg)
	cancel()
	rec.Shadow = side
	rec.Status = telemetry.ShadowOK
	if err != nil {
		rec.Status = telemetry.ShadowError
		rec.Error = err.Error()
	}

	// 影子调用结束后等主请求回填；主请求迟迟不结束则按超时记录。
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case primary := <-job.primary:
		rec.Primary = primary
		if !primary.OK {
			rec.Status = telemetry.ShadowPrimaryError
		}
	case <-timer.C:
		rec.Status = telemetry.ShadowPrimaryLate
	}

	if err := s.shadow.Log(rec); err != nil {
		log.Printf("写影子对比日志失败: %v", err)
	}
	switch rec.Status {
	case telemetry.ShadowOK:
		s.shadowStats.ok.Add(1)
	case telemetry.ShadowError:
		s.shadowStats.shadowErrors.Add(1)
	default:
		s.shadowStats.primaryErrors.Add(1)
	}
	s.metrics.ObserveShadow(rec.Client, rec.Status, rec.PrimaryModel, rec.ShadowModel, rec.Shadow.Cost, rec.ShadowProvider)
}

// callShadow 调用影子基线模型。额度预扣与结算和主链路一致，失败时全额回滚。
func (s *Server) callShadow(ctx context.Context, job *shadowJob, cfg *config.Config) (telemetry.Side, error) {
	m := job.model
	started := time.Now()

	res, err := s.reserve(ctx, m, job.estTokens, started)
	if err != nil {
		return telemetry.Side{}, err
	}
	up, err := s.providers.UpstreamFor(m, m.Plan != "")
	if err != nil {
		s.releaseReservation(ctx, res)
		return telemetry.Side{}, err
	}
	// 思考开关与强度：adaptive 模式下按主链路的复杂度档位定。
	up.Thinking, up.Effort = resolveThinking(m, job.bucket)
	resp, err := s.providers.Chat(ctx, up, job.req)
	if err != nil {
		s.releaseReservation(ctx, res)
		// 额度耗尽是真实信号：影子调用同样标记窗口冷却。
		s.markQuotaExhausted(ctx, m, err)
		return telemetry.Side{}, err
	}
	s.settleReservation(ctx, res, resp.Usage)

	out := telemetry.OutputFromResponse(resp)
	return s.shadowSide(ctx, cfg, m, resp.Usage, out, time.Since(started), true), nil
}

// shadowSide 组装对比的一侧：输出、用量、成本、订阅窗口占比与耗时。
func (s *Server) shadowSide(ctx context.Context, cfg *config.Config, m config.ModelConfig,
	usage ir.Usage, out telemetry.Output, latency time.Duration, ok bool) telemetry.Side {

	usage = usage.Normalize()
	side := telemetry.Side{
		OK:             ok,
		InputTokens:    usage.InputTokens,
		OutputTokens:   usage.OutputTokens,
		CacheRead:      usage.CacheReadTokens,
		TotalTokens:    usage.TotalTokens,
		UsageEstimated: usage.Estimated,
		LatencyMs:      latency.Milliseconds(),
	}
	if ok {
		if cfg.Telemetry.ShadowStoreContent {
			trimmed := telemetry.TruncateOutput(out)
			side.Output = &trimmed
		} else {
			side.Output = &telemetry.Output{FinishReason: out.FinishReason}
		}
	}
	if v, found := cost.EffectiveCost(m, cfg.Pricing, s.engine.Schedule(cfg), time.Now(), usage); found {
		side.Cost = v
	}
	if m.Plan != "" && s.quota != nil {
		side.WindowPct = s.quota.WindowPct(ctx, m, usage.InputTokens+usage.OutputTokens)
	}
	return side
}

// ShadowStats 返回影子流量计数快照。
func (s *Server) ShadowStats() map[string]int64 { return s.shadowStats.Snapshot() }

// WaitShadow 等待在途影子调用结束，最多等 timeout。用于优雅关闭与测试。
func (s *Server) WaitShadow(timeout time.Duration) {
	done := make(chan struct{})
	go func() {
		s.shadowWG.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(timeout):
	}
}
