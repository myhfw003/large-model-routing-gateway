package server

import (
	"context"
	"fmt"
	"github.com/myhfw003/large-model-routing-gateway/internal/alert"
	"log"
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

// markQuotaExhausted 把额度耗尽类 429 标记为窗口冷却（§6.5）。
//
// 顺序很重要：先立即同步一次官方余量，再按最新读数决定冷却时长。
//
// 只看上游那句「额度耗尽」就冷却到窗口重置，风险太大：一旦厂商把限速
// 也用同一句文案返回，整个订阅会被封到下一个窗口。反过来不冷却也不行，
// 官方快照每 30 秒才更新一次，窗口见底的那几十秒里请求会继续照发并被拒。
//
// 所以以同步回来的官方读数为准：窗口确实空了才冷却到重置，
// 额度仍然充足说明触发的是速率，短冷却即可。
func (s *Server) markQuotaExhausted(ctx context.Context, m config.ModelConfig, err error) {
	if s.quota == nil || m.Plan == "" || !provider.IsQuotaExhausted(err) {
		return
	}
	cctx, cancel := cleanupCtx(ctx)
	defer cancel()

	syncErr := s.quota.SyncNow(cctx, m.Plan)
	exhaustedAlert := func() {
		s.notifyAlert(alert.Event{
			Event:    "quota_exhausted",
			Severity: "critical",
			Message:  fmt.Sprintf("套餐 %s 额度耗尽（模型 %s 被上游拒绝），已暂停该套餐直到窗口重置", m.Plan, m.ID),
			Plan:     m.Plan,
			Model:    m.ID,
		})
	}
	if syncErr != nil {
		log.Printf("额度耗尽后立即同步失败（套餐 %s）: %v", m.Plan, syncErr)
		// 同步不成时按额度耗尽处理：宁可少用一段时间，也不要继续撞上游。
		s.quota.MarkExhausted(cctx, m.Plan, time.Now())
		exhaustedAlert()
		return
	}
	exhausted, err := s.quota.Exhausted(cctx, m.Plan)
	if err != nil {
		log.Printf("额度耗尽后读取快照失败（套餐 %s）: %v", m.Plan, err)
		s.quota.MarkExhausted(cctx, m.Plan, time.Now())
		exhaustedAlert()
		return
	}
	if exhausted {
		s.quota.MarkExhausted(cctx, m.Plan, time.Now())
		exhaustedAlert()
		return
	}
	// 官方读数显示额度充足：按限速处理，短冷却后恢复。
	s.quota.MarkThrottled(cctx, m.Plan, time.Now(), throttleCooldown)
}

// throttleCooldown 是「上游报额度耗尽、但官方读数显示额度充足」时的冷却时长。
const throttleCooldown = 30 * time.Second

func isQuotaDenied(err error) bool {
	_, ok := err.(*quotaDeniedError)
	return ok
}
