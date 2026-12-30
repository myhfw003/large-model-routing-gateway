package server

import (
	"context"
	"math/rand"
	"time"

	"github.com/myhfw003/large-model-routing-gateway/internal/config"
	"github.com/myhfw003/large-model-routing-gateway/internal/protocol/ir"
	"github.com/myhfw003/large-model-routing-gateway/internal/provider"
	"github.com/myhfw003/large-model-routing-gateway/internal/router"
)

// noteAttemptFailure 记录一次上游尝试失败对渠道健康的影响（参考 magpie 的失败约定）。
//
// 这些不是渠道故障，不计入熔断：客户端取消、额度耗尽（由套餐冷却处理）、
// 请求类 4xx（参数/工具声明等是请求本身的问题）、上下文超长（路由会换更大的候选）。
// 只归还半开探测名额；其余（429 限流、5xx、网络错误、首包超时）计入失败。
func (s *Server) noteAttemptFailure(ctx context.Context, m config.ModelConfig, err error) {
	if ctx.Err() != nil || provider.IsQuotaExhausted(err) || provider.IsContextOverflow(err) || provider.IsClientError(err) {
		s.healthRelease(m.ID)
		return
	}
	s.healthFailure(m.ID)
}

// sameModelRetryMaxWait 是未配置 routing.retry.max_wait 时的默认等待上限
// （参考 magpie 的最长暂停 8 秒）。
const sameModelRetryMaxWait = 8 * time.Second

// sameModelRetryDelay 判断第 attempt 次（从 0 开始）同模型重试前要不要等一会儿。
//
// 只对瞬时错误（429 限流、5xx、408、网络错误）重试：额度耗尽、上下文超长、
// 请求类 4xx 重试没有意义。有 Retry-After 就按它等，超过上限则不重试，
// 直接返回错误让客户端退避；否则按 base_backoff 指数退避并加随机抖动。
func sameModelRetryDelay(err error, rc config.RetryConfig, attempt int) (time.Duration, bool) {
	if err == nil || !provider.IsRetryable(err) || provider.IsQuotaExhausted(err) ||
		provider.IsContextOverflow(err) || provider.IsClientError(err) {
		return 0, false
	}
	maxWait := rc.MaxWait.Std()
	if maxWait <= 0 {
		maxWait = sameModelRetryMaxWait
	}
	if ra := provider.RetryAfter(err); ra > 0 {
		if ra > maxWait {
			return 0, false
		}
		return ra, true
	}
	base := rc.BaseBackoff.Std()
	if base <= 0 {
		base = 500 * time.Millisecond
	}
	wait := base
	for i := 0; i < attempt && wait < maxWait; i++ {
		wait *= 2
	}
	if wait > maxWait {
		wait = maxWait
	}
	if j := rc.Jitter; j > 0 {
		if j > 1 {
			j = 1
		}
		// 在 [1-j, 1+j] 内随机抖动，避免多个客户端同时重试形成尖峰。
		wait = time.Duration(float64(wait) * (1 + j*(rand.Float64()*2-1)))
	}
	if wait < 0 {
		wait = 0
	}
	return wait, true
}

// sleepWithContext 等待 d，期间 ctx 取消则提前返回 ctx.Err()。
func sleepWithContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

type retryResult struct {
	res  *reservation
	resp *ir.Response
	ch   <-chan ir.Event
	err  error
}

// retrySameModel 对同一个模型再发起一次尝试；拿不到资格（预扣、熔断、配置）时返回 false。
func (s *Server) retrySameModel(ctx context.Context, m *config.ModelConfig, payg bool,
	decision *router.Decision, req *ir.Request, nonStream bool) (*retryResult, bool) {
	var res *reservation
	var err error
	if !payg {
		res, err = s.reserve(ctx, *m, decision.EstimatedTokens, time.Now())
		if err != nil {
			return nil, false
		}
	}
	if !s.admit(m.ID) {
		s.releaseReservation(ctx, res)
		return nil, false
	}
	up, err := s.providers.UpstreamFor(*m, m.Plan != "" && !payg)
	if err != nil {
		s.healthRelease(m.ID)
		s.releaseReservation(ctx, res)
		return nil, false
	}
	up.Thinking, up.Effort = resolveThinking(*m, decision.Bucket)
	out := &retryResult{res: res}
	if nonStream {
		out.resp, out.err = s.providers.Chat(ctx, up, req)
	} else {
		out.ch, out.err = s.providers.ChatStream(ctx, up, req)
	}
	if out.err != nil {
		s.releaseReservation(ctx, res)
		out.res = nil
	}
	return out, true
}
