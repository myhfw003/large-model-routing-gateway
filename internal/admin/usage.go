package admin

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/myhfw003/large-model-routing-gateway/internal/usage"
)

// UsageQuerier 是管理面需要的用量查询能力。
type UsageQuerier interface {
	Available() bool
	Summary(ctx context.Context, since time.Time, groupBy string) (usage.SummaryResult, error)
	Series(ctx context.Context, since time.Time, bucket time.Duration, groupBy string) (usage.SeriesResult, error)
	Period(ctx context.Context, since time.Time, period, groupBy string) (usage.PeriodResult, error)
}

const (
	defaultUsageSince = 24 * time.Hour
	maxUsageSince     = 365 * 24 * time.Hour
	maxPeriodSince    = 5 * 365 * 24 * time.Hour
	maxSeriesPoints   = 1000
)

// handleUsageSummary 返回按模型/厂商/客户端/Agent 聚合的用量。
func (s *Server) handleUsageSummary(w http.ResponseWriter, r *http.Request) {
	if !s.usageReady(w) {
		return
	}
	window, err := parseUsageWindow(r, defaultUsageSince)
	if err != nil {
		writeAdminError(w, http.StatusBadRequest, err.Error())
		return
	}
	since := time.Now().Add(-window)
	groupBy := r.URL.Query().Get("group_by")
	if groupBy == "" {
		groupBy = usage.GroupByModel
	}
	if !usage.ValidGroupBy(groupBy) {
		writeAdminError(w, http.StatusBadRequest,
			"group_by 必须是 model / provider / client / agent")
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	res, err := s.deps.Usage.Summary(ctx, since, groupBy)
	if errors.Is(err, usage.ErrUnavailable) {
		writeUsageUnavailable(w)
		return
	}
	if err != nil {
		writeAdminError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeAdminJSON(w, http.StatusOK, map[string]any{
		"available": true,
		"since":     res.Since,
		"until":     res.Until,
		"group_by":  res.GroupBy,
		"rows":      res.Rows,
		"total":     res.Total,
	})
}

// handleUsagePeriod 返回按天/周/月汇总的用量，每个周期每个分组一行。
//
// by：day / week / month（默认 day）；since 省略时按默认周期数回看，
// 也可传绝对日期（2026-11-01）或时长（30d、12w）。
func (s *Server) handleUsagePeriod(w http.ResponseWriter, r *http.Request) {
	if !s.usageReady(w) {
		return
	}
	period := r.URL.Query().Get("by")
	if period == "" {
		period = usage.PeriodDay
	}
	if !usage.ValidPeriod(period) {
		writeAdminError(w, http.StatusBadRequest, "by 必须是 day / week / month")
		return
	}
	groupBy := r.URL.Query().Get("group_by")
	if groupBy == "" {
		groupBy = usage.GroupByModel
	}
	if !usage.ValidGroupBy(groupBy) {
		writeAdminError(w, http.StatusBadRequest,
			"group_by 必须是 model / provider / client / agent")
		return
	}

	now := time.Now()
	since := usage.DefaultSince(period, now)
	if raw := r.URL.Query().Get("since"); raw != "" {
		t, err := usage.ParseSince(raw, now)
		if err != nil {
			writeAdminError(w, http.StatusBadRequest, err.Error())
			return
		}
		if age := now.Sub(t); age < time.Minute || age > maxPeriodSince {
			writeAdminError(w, http.StatusBadRequest,
				fmt.Sprintf("since 必须在 1m 到 %s 之间", maxPeriodSince))
			return
		}
		since = t
	}
	// 对齐到周期起点，保证首尾都是完整周期（当前周期除外）。
	since = usage.PeriodStart(period, since)

	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	res, err := s.deps.Usage.Period(ctx, since, period, groupBy)
	if errors.Is(err, usage.ErrUnavailable) {
		writeUsageUnavailable(w)
		return
	}
	if err != nil {
		writeAdminError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeAdminJSON(w, http.StatusOK, map[string]any{
		"available": true,
		"since":     res.Since,
		"until":     res.Until,
		"period":    res.Period,
		"group_by":  res.GroupBy,
		"rows":      res.Rows,
		"total":     res.Total,
	})
}

// handleUsageSeries 返回按时间分桶的用量序列，供趋势图使用。
func (s *Server) handleUsageSeries(w http.ResponseWriter, r *http.Request) {
	if !s.usageReady(w) {
		return
	}
	window, err := parseUsageWindow(r, time.Hour)
	if err != nil {
		writeAdminError(w, http.StatusBadRequest, err.Error())
		return
	}
	since := time.Now().Add(-window)
	groupBy := r.URL.Query().Get("group_by")
	if groupBy == "" {
		groupBy = usage.GroupByModel
	}
	if !usage.ValidGroupBy(groupBy) {
		writeAdminError(w, http.StatusBadRequest,
			"group_by 必须是 model / provider / client / agent")
		return
	}

	bucket := usage.DefaultBucket(window)
	if raw := r.URL.Query().Get("bucket"); raw != "" {
		bucket, err = usage.ParseWindow(raw)
		if err != nil {
			writeAdminError(w, http.StatusBadRequest, err.Error())
			return
		}
	}
	if bucket < time.Second {
		writeAdminError(w, http.StatusBadRequest, "bucket 不能小于 1s")
		return
	}
	if int64(window/bucket) > maxSeriesPoints {
		writeAdminError(w, http.StatusBadRequest,
			fmt.Sprintf("bucket 过细：最多 %d 个数据点，请调大 bucket 或缩短 since", maxSeriesPoints))
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	res, err := s.deps.Usage.Series(ctx, since, bucket, groupBy)
	if errors.Is(err, usage.ErrUnavailable) {
		writeUsageUnavailable(w)
		return
	}
	if err != nil {
		writeAdminError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeAdminJSON(w, http.StatusOK, map[string]any{
		"available": true,
		"since":     res.Since,
		"until":     res.Until,
		"bucket_ms": res.BucketMS,
		"group_by":  res.GroupBy,
		"rows":      res.Rows,
	})
}

func (s *Server) usageReady(w http.ResponseWriter) bool {
	if s.deps.Usage == nil {
		writeAdminJSON(w, http.StatusOK, map[string]any{
			"available": false,
			"detail":    "用量库未启用（telemetry.usage_db 为空）",
		})
		return false
	}
	if !s.deps.Usage.Available() {
		writeUsageUnavailable(w)
		return false
	}
	return true
}

func writeUsageUnavailable(w http.ResponseWriter) {
	writeAdminJSON(w, http.StatusOK, map[string]any{
		"available": false,
		"detail":    "用量库未启用或只读连接不可用",
	})
}

func parseUsageWindow(r *http.Request, def time.Duration) (time.Duration, error) {
	window := def
	if raw := r.URL.Query().Get("since"); raw != "" {
		d, err := usage.ParseWindow(raw)
		if err != nil {
			return 0, err
		}
		window = d
	}
	if window < time.Minute || window > maxUsageSince {
		return 0, fmt.Errorf("since 必须在 1m 到 365d 之间")
	}
	return window, nil
}
