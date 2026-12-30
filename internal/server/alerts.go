package server

import (
	"context"
	"fmt"
	"time"

	"github.com/myhfw003/large-model-routing-gateway/internal/alert"
)

// notifyAlert 异步发一条告警；未启用 webhook 时是空操作。
func (s *Server) notifyAlert(ev alert.Event) {
	if s == nil || s.alerts == nil {
		return
	}
	s.alerts.Notify(ev)
}

// RunAlerts 周期检查订阅套餐的官方余量快照，低于 alerts.quota_low_pct 时告警；
// 额度归零时发 quota_exhausted。ctx 取消即退出。由 main 在启动时以 goroutine 运行。
func (s *Server) RunAlerts(ctx context.Context) {
	if s.quota == nil {
		return
	}
	tick := time.NewTicker(30 * time.Second)
	defer tick.Stop()
	s.checkQuotaAlerts(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			s.checkQuotaAlerts(ctx)
		}
	}
}

func (s *Server) checkQuotaAlerts(ctx context.Context) {
	cfg := s.cfg.Get()
	if cfg == nil || cfg.Alerts.WebhookURL == "" {
		return
	}
	low := cfg.Alerts.QuotaLowPct
	for _, st := range s.quota.Statuses(ctx) {
		if st.Snapshot == nil {
			continue
		}
		pct := st.Snapshot.PctRemaining
		data := map[string]any{
			"plan":          st.Plan,
			"remaining_pct": pct,
			"inflight_pct":  st.InflightPct,
			"reset_at":      st.Snapshot.ResetAt.Format(time.RFC3339),
			"burn_pct_hour": st.BurnPctPerHour,
		}
		switch {
		case pct <= 0:
			s.notifyAlert(alert.Event{
				Event:    "quota_exhausted",
				Severity: "critical",
				Message:  fmt.Sprintf("套餐 %s 窗口额度已耗尽，预计 %s 重置", st.Plan, st.Snapshot.ResetAt.Format("15:04")),
				Plan:     st.Plan,
				Data:     data,
			})
		case pct <= low:
			s.notifyAlert(alert.Event{
				Event:    "quota_low",
				Severity: "warning",
				Message:  fmt.Sprintf("套餐 %s 窗口额度仅剩 %.0f%%（阈值 %.0f%%），预计 %s 重置", st.Plan, pct, low, st.Snapshot.ResetAt.Format("15:04")),
				Plan:     st.Plan,
				Data:     data,
			})
		}
	}
}

// WaitAlerts 等待已触发的告警发送完成（优雅退出时用，最多等 timeout）。
func (s *Server) WaitAlerts(timeout time.Duration) {
	if s == nil || s.alerts == nil {
		return
	}
	done := make(chan struct{})
	go func() {
		s.alerts.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(timeout):
	}
}
