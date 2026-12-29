package admin

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/myhfw003/large-model-routing-gateway/internal/usage"
)

// UsageQuerier 是管理面需要的用量查询能力。
type UsageQuerier interface {
	Available() bool
	// Summary 汇总 [since, until] 区间内的用量；until 省略时取当前时间。
	Summary(ctx context.Context, since time.Time, groupBy string, until ...time.Time) (usage.SummaryResult, error)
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
//
// 不传 since 时默认统计**当前自然日**：今天 00:00:00 到今天 23:59:59.999。
// 这是「今天花了多少」的口径，与按日历周期切分保持一致；
// 滚动窗口（默认 24 小时）跨了日界，看到的数会含昨天的量。
//
// 传 since 时按该时间点往前推（--since 24h 这类），行为与旧版一致。
func (s *Server) handleUsageSummary(w http.ResponseWriter, r *http.Request) {
	if !s.usageReady(w) {
		return
	}
	if !rejectUnknownParams(w, r, "since", "group_by") {
		return
	}
	now := time.Now()
	since := usage.PeriodStart(usage.PeriodDay, now)
	until := endOfDay(since)

	if raw := r.URL.Query().Get("since"); raw != "" {
		window, err := usage.ParseWindow(raw)
		if err != nil {
			writeAdminError(w, http.StatusBadRequest, err.Error())
			return
		}
		if window < time.Minute || window > maxUsageSince {
			writeAdminError(w, http.StatusBadRequest,
				"since 必须在 1m 到 365d 之间")
			return
		}
		// 显式指定时用滚动窗口，until 取当前时间。
		since = now.Add(-window)
		until = now
	}

	groupBy := r.URL.Query().Get("group_by")
	if groupBy == "" {
		groupBy = usage.GroupByModel
	}
	if !usage.ValidGroupBy(groupBy) {
		writeAdminError(w, http.StatusBadRequest,
			"group_by 必须是 model / provider / client / agent / session")
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	res, err := s.deps.Usage.Summary(ctx, since, groupBy, until)
	if errors.Is(err, usage.ErrUnavailable) {
		writeUsageUnavailable(w)
		return
	}
	if err != nil {
		writeAdminError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if groupBy == usage.GroupByModel {
		res.Rows = usage.MergeAliasSummary(res.Rows, s.usageAliases())
		res.Rows = usage.RenameSummaryModels(res.Rows, s.modelDisplayName())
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

// endOfDay 返回该自然日的最后一刻（23:59:59.999）。
func endOfDay(dayStart time.Time) time.Time {
	return dayStart.AddDate(0, 0, 1).Add(-time.Millisecond)
}

// handleUsagePeriod 返回按天/周/月汇总的用量，每个周期每个分组一行。
//
// by：day / week / month（默认 day）；since 省略时按默认周期数回看，
// 也可传绝对日期（2026-11-01）或时长（30d、12w）。
func (s *Server) handleUsagePeriod(w http.ResponseWriter, r *http.Request) {
	if !s.usageReady(w) {
		return
	}
	if !rejectUnknownParams(w, r, "by", "since", "group_by") {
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
			"group_by 必须是 model / provider / client / agent / session")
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
	if groupBy == usage.GroupByModel {
		res.Rows = usage.MergeAliasPeriod(res.Rows, s.usageAliases())
		res.Rows = usage.RenamePeriodModels(res.Rows, s.modelDisplayName())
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
	if !rejectUnknownParams(w, r, "since", "group_by", "bucket") {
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
			"group_by 必须是 model / provider / client / agent / session")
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
	if groupBy == usage.GroupByModel {
		res.Rows = usage.MergeAliasSeries(res.Rows, s.usageAliases())
		res.Rows = usage.RenameSeriesModels(res.Rows, s.modelDisplayName())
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

// rejectUnknownParams 拒绝不认识的查询参数：静默忽略会让调用方误以为过滤生效
// （例如把 bucket 传给 summary 却拿到默认窗口），暴露参数写错（参考 magpie 的严格校验）。
func rejectUnknownParams(w http.ResponseWriter, r *http.Request, allowed ...string) bool {
	for k := range r.URL.Query() {
		ok := false
		for _, a := range allowed {
			if k == a {
				ok = true
				break
			}
		}
		if !ok {
			writeAdminError(w, http.StatusBadRequest,
				fmt.Sprintf("不支持的参数 %q（可用：%s）", k, strings.Join(allowed, " / ")))
			return false
		}
	}
	return true
}

func (s *Server) usageAliases() map[string]string {
	if s.deps.Config == nil {
		return nil
	}
	return s.deps.Config.Get().UsageAliases
}

// modelDisplayName 返回报表里模型键的显示名转换（厂商前缀 + 显示名）；
// 只影响展示，不改模型实际 ID 与调用。
func (s *Server) modelDisplayName() func(string) string {
	if s.deps.Config == nil {
		return func(id string) string { return id }
	}
	return s.deps.Config.Get().ModelDisplayName
}
