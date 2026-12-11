package server

import (
	"context"
	"time"

	"github.com/myhfw003/large-model-routing-gateway/internal/config"
	"github.com/myhfw003/large-model-routing-gateway/internal/protocol/ir"
	"github.com/myhfw003/large-model-routing-gateway/internal/provider"
)

// quotaDeniedError 表示订阅额度闸门在预扣阶段拒绝，应映射为 429 而不是上游错误。
type quotaDeniedError struct{ reason string }

func (e *quotaDeniedError) Error() string { return "额度闸门未通过: " + e.reason }

type reservation struct {
	token string
	plan  string
	model string
}

// quotaCleanupTimeout 是回滚与结算这类清理动作的超时。
const quotaCleanupTimeout = 5 * time.Second

// cleanupCtx 派生一个不受客户端取消影响的 context。
//
// 回滚与结算是「清理动作」，必须能在请求已经失败或被取消之后仍然执行。
// 客户端断开、首包超时、上游中断时，原来的 ctx 已经被标记取消，
// 用它发 Redis 命令会立刻返回 context.Canceled：在途预扣要等 TTL 到期才消失，
// 额度闸门因此被虚高的在途额度压死（§6.2）。
func cleanupCtx(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), quotaCleanupTimeout)
}

// reserve 为订阅模型执行原子预扣；按量模型返回 nil 且不报错。
func (s *Server) reserve(ctx context.Context, m config.ModelConfig, estTokens int, now time.Time) (*reservation, error) {
	if s.quota == nil || m.Plan == "" {
		return nil, nil
	}
	token, reason, ok := s.quota.Reserve(ctx, m, estTokens, now)
	if !ok {
		return nil, &quotaDeniedError{reason: reason}
	}
	return &reservation{token: token, plan: m.Plan, model: m.ID}, nil
}

// settleReservation 用真实 usage 结算；token 置空保证只结算一次。
func (s *Server) settleReservation(ctx context.Context, res *reservation, usage ir.Usage) {
	if res == nil || res.token == "" || s.quota == nil {
		return
	}
	token, plan, model := res.token, res.plan, res.model
	res.token = ""
	total := usage.InputTokens + usage.OutputTokens
	cctx, cancel := cleanupCtx(ctx)
	defer cancel()
	if total <= 0 {
		s.quota.Release(cctx, plan, token)
		return
	}
	s.quota.Settle(cctx, plan, model, token, total)
}

// releaseReservation 全额回滚。
func (s *Server) releaseReservation(ctx context.Context, res *reservation) {
	if res == nil || res.token == "" || s.quota == nil {
		return
	}
	token, plan := res.token, res.plan
	res.token = ""
	cctx, cancel := cleanupCtx(ctx)
	defer cancel()
	s.quota.Release(cctx, plan, token)
}

// settleIfUsed 在流式请求结束时：拿到 usage 就结算，否则回滚。
func (s *Server) settleIfUsed(ctx context.Context, res *reservation, usage ir.Usage) {
	if usage.TotalTokens > 0 {
		s.settleReservation(ctx, res, usage)
		return
	}
	s.releaseReservation(ctx, res)
}

// markQuotaExhausted 把额度耗尽类 429 标记为窗口冷却。
func (s *Server) markQuotaExhausted(ctx context.Context, m config.ModelConfig, err error) {
	if s.quota == nil || m.Plan == "" || !provider.IsQuotaExhausted(err) {
		return
	}
	cctx, cancel := cleanupCtx(ctx)
	defer cancel()
	s.quota.MarkExhausted(cctx, m.Plan, time.Now())
}

func isQuotaDenied(err error) bool {
	_, ok := err.(*quotaDeniedError)
	return ok
}
