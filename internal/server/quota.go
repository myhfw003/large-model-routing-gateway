package server

import (
	"context"
	"fmt"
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
	if total <= 0 {
		s.quota.Release(ctx, plan, token)
		return
	}
	s.quota.Settle(ctx, plan, model, token, total)
}

// releaseReservation 全额回滚。
func (s *Server) releaseReservation(ctx context.Context, res *reservation) {
	if res == nil || res.token == "" || s.quota == nil {
		return
	}
	token, plan := res.token, res.plan
	res.token = ""
	s.quota.Release(ctx, plan, token)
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
	s.quota.MarkExhausted(ctx, m.Plan, time.Now())
}

func isQuotaDenied(err error) bool {
	_, ok := err.(*quotaDeniedError)
	return ok
}

func quotaDeniedMessage(err error) string {
	if qe, ok := err.(*quotaDeniedError); ok {
		return qe.reason
	}
	return fmt.Sprint(err)
}
