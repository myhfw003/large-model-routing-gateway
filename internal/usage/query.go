package usage

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// ErrUnavailable 表示用量库未启用或只读连接不可用。
var ErrUnavailable = errors.New("用量库未启用或不可用")

// 支持的分组维度。
const (
	GroupByModel    = "model"
	GroupByProvider = "provider"
	GroupByClient   = "client"
	GroupByAgent    = "agent"
	// GroupBySession 按会话键短哈希分组（跨 Agent、跨模型的整段对话成本）。
	GroupBySession = "session"
)

// SummaryRow 是一个分组维度的用量汇总。
type SummaryRow struct {
	Key             string  `json:"key"`
	Calls           int64   `json:"calls"`
	OK              int64   `json:"ok"`
	Errors          int64   `json:"errors"`
	Cancelled       int64   `json:"cancelled"`
	CacheHits       int64   `json:"cache_hits"`
	InputTokens     int64   `json:"input_tokens"`
	OutputTokens    int64   `json:"output_tokens"`
	CacheReadTokens int64   `json:"cache_read_tokens"`
	TotalTokens     int64   `json:"total_tokens"`
	Cost            float64 `json:"cost"`
	AvgTTFTMs       float64 `json:"avg_ttft_ms"`
	AvgDurationMs   float64 `json:"avg_duration_ms"`
	// Switched 是换了模型的请求数；换模型要把整段上下文按全价重发。
	Switched int64 `json:"switched"`
	// SwitchedUncached 是这些请求里没命中上游缓存的输入 token。
	// 它是「因为换模型而多付的钱」的量级。
	SwitchedUncached int64 `json:"switched_uncached"`
	// Unpriced 是所用模型没有配置价格的调用次数（费用未知，不按 0 计）。
	Unpriced int64 `json:"unpriced"`
}

// SummaryResult 是按时间窗聚合后的汇总结果。
type SummaryResult struct {
	Since   time.Time    `json:"since"`
	Until   time.Time    `json:"until"`
	GroupBy string       `json:"group_by"`
	Rows    []SummaryRow `json:"rows"`
	Total   SummaryRow   `json:"total"`
}

// 支持的汇总周期。周以周一为起点，全部按本地时区切分。
const (
	PeriodDay   = "day"
	PeriodWeek  = "week"
	PeriodMonth = "month"
)

// PeriodRow 是某个周期内某个分组维度的用量汇总。
type PeriodRow struct {
	Period          string  `json:"period"`
	Key             string  `json:"key"`
	Calls           int64   `json:"calls"`
	OK              int64   `json:"ok"`
	Errors          int64   `json:"errors"`
	Cancelled       int64   `json:"cancelled"`
	CacheHits       int64   `json:"cache_hits"`
	InputTokens     int64   `json:"input_tokens"`
	OutputTokens    int64   `json:"output_tokens"`
	CacheReadTokens int64   `json:"cache_read_tokens"`
	TotalTokens     int64   `json:"total_tokens"`
	Cost            float64 `json:"cost"`
	AvgTTFTMs       float64 `json:"avg_ttft_ms"`
	AvgDurationMs   float64 `json:"avg_duration_ms"`
	// Switched 是换了模型的请求数；SwitchedUncached 是这些请求未命中缓存的输入 token。
	Switched        int64   `json:"switched"`
	SwitchedUncached int64  `json:"switched_uncached"`
	// Unpriced 是所用模型没有配置价格的调用次数（费用未知，不按 0 计）。
	Unpriced int64 `json:"unpriced"`
}

// PeriodResult 是按日历周期聚合后的结果，Rows 按周期倒序、周期内按调用数倒序。
type PeriodResult struct {
	Since   time.Time   `json:"since"`
	Until   time.Time   `json:"until"`
	Period  string      `json:"period"`
	GroupBy string      `json:"group_by"`
	Rows    []PeriodRow `json:"rows"`
	Total   SummaryRow  `json:"total"`
}

// SeriesRow 是时间分桶后的一个数据点。
type SeriesRow struct {
	Bucket          int64   `json:"bucket"` // Unix 毫秒
	Key             string  `json:"key"`
	Calls           int64   `json:"calls"`
	OK              int64   `json:"ok"`
	Errors          int64   `json:"errors"`
	Cancelled       int64   `json:"cancelled"`
	CacheHits       int64   `json:"cache_hits"`
	InputTokens     int64   `json:"input_tokens"`
	OutputTokens    int64   `json:"output_tokens"`
	CacheReadTokens int64   `json:"cache_read_tokens"`
	TotalTokens     int64   `json:"total_tokens"`
	Cost            float64 `json:"cost"`
	// Switched 是换了模型的请求数；SwitchedUncached 是这些请求未命中缓存的输入 token。
	Switched         int64 `json:"switched"`
	SwitchedUncached int64 `json:"switched_uncached"`
}

// SeriesResult 是时间序列查询结果。
type SeriesResult struct {
	Since    time.Time   `json:"since"`
	Until    time.Time   `json:"until"`
	BucketMS int64       `json:"bucket_ms"`
	GroupBy  string      `json:"group_by"`
	Rows     []SeriesRow `json:"rows"`
}

// ValidGroupBy 判断分组维度是否受支持。
func ValidGroupBy(groupBy string) bool {
	_, err := groupColumn(groupBy)
	return err == nil
}

func groupColumn(groupBy string) (string, error) {
	switch groupBy {
	case GroupByModel:
		return "model", nil
	case GroupByProvider:
		return "provider", nil
	case GroupByClient:
		return "client", nil
	case GroupByAgent:
		return "agent", nil
	case GroupBySession:
		return "session", nil
	default:
		return "", fmt.Errorf("不支持的分组维度 %q（可选 model / provider / client / agent / session）", groupBy)
	}
}

// ValidPeriod 判断汇总周期是否受支持。
func ValidPeriod(period string) bool {
	_, err := periodExpr(period)
	return err == nil
}

// periodExpr 返回把 Unix 毫秒时间戳映射到周期起点的 SQL 表达式。
func periodExpr(period string) (string, error) {
	switch period {
	case PeriodDay:
		return `date(ts / 1000, 'unixepoch', 'localtime')`, nil
	case PeriodWeek:
		// weekday 0 推到本周日（周日当天不动），再退 6 天即本周一。
		return `date(ts / 1000, 'unixepoch', 'localtime', 'weekday 0', '-6 days')`, nil
	case PeriodMonth:
		return `strftime('%Y-%m', ts / 1000, 'unixepoch', 'localtime')`, nil
	}
	return "", fmt.Errorf("不支持的周期 %q（可选 day / week / month）", period)
}

// PeriodStart 把 t 向下取整到所在周期的起点（本地时区）：当天零点、本周一零点、当月一号零点。
// 未知周期按天处理，调用方应先用 ValidPeriod 校验。
func PeriodStart(period string, t time.Time) time.Time {
	t = t.Local()
	year, month, day := t.Date()
	switch period {
	case PeriodWeek:
		back := (int(t.Weekday()) + 6) % 7 // time.Weekday 里周日是 0，这里换成周一为 0
		return time.Date(year, month, day-back, 0, 0, 0, 0, t.Location())
	case PeriodMonth:
		return time.Date(year, month, 1, 0, 0, 0, 0, t.Location())
	default:
		return time.Date(year, month, day, 0, 0, 0, 0, t.Location())
	}
}

// DefaultPeriods 返回各周期默认回看的周期数（含当前周期）。
func DefaultPeriods(period string) int {
	switch period {
	case PeriodWeek, PeriodMonth:
		return 12
	default:
		return 30
	}
}

// DefaultSince 返回周期查询的默认起点：往前数 DefaultPeriods 个周期的起点。
func DefaultSince(period string, now time.Time) time.Time {
	n := DefaultPeriods(period)
	start := PeriodStart(period, now)
	switch period {
	case PeriodWeek:
		return start.AddDate(0, 0, -7*(n-1))
	case PeriodMonth:
		return start.AddDate(0, -(n - 1), 0)
	default:
		return start.AddDate(0, 0, -(n - 1))
	}
}

// ParseSince 解析周期查询的起点：绝对日期（2006-01-02 或 2006-01，本地时区零点）
// 或时长（7d、12w、24h，相对 now 往回算）。
func ParseSince(s string, now time.Time) (time.Time, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Time{}, fmt.Errorf("时间不能为空")
	}
	for _, layout := range []string{"2006-01-02", "2006-01"} {
		if d, err := time.ParseInLocation(layout, s, now.Location()); err == nil {
			return d, nil
		}
	}
	window, err := ParseWindow(s)
	if err != nil {
		return time.Time{}, fmt.Errorf("非法时间 %q（示例：30d、12w、2026-11-01）", s)
	}
	return now.Add(-window), nil
}

// ParseWindow 解析时间窗，除 Go 原生时长外额外支持 d（天）与 w（周）。
func ParseWindow(s string) (time.Duration, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, fmt.Errorf("时间窗不能为空")
	}
	lower := strings.ToLower(s)
	for _, unit := range []struct {
		suffix string
		scale  time.Duration
	}{
		{"d", 24 * time.Hour},
		{"w", 7 * 24 * time.Hour},
	} {
		if strings.HasSuffix(lower, unit.suffix) {
			n, err := strconv.ParseFloat(strings.TrimSuffix(lower, unit.suffix), 64)
			if err != nil || n <= 0 {
				return 0, fmt.Errorf("非法时间窗 %q（示例：24h、7d、90m）", s)
			}
			return time.Duration(n * float64(unit.scale)), nil
		}
	}
	d, err := time.ParseDuration(s)
	if err != nil || d <= 0 {
		return 0, fmt.Errorf("非法时间窗 %q（示例：24h、7d、90m）", s)
	}
	return d, nil
}

// DefaultBucket 根据时间窗选择默认分桶粒度，保证曲线点数不过多。
func DefaultBucket(since time.Duration) time.Duration {
	switch {
	case since <= time.Hour:
		return time.Minute
	case since <= 24*time.Hour:
		return 5 * time.Minute
	case since <= 7*24*time.Hour:
		return 30 * time.Minute
	default:
		return time.Hour
	}
}

// Available 判断用量库是否可查询。
func (s *Store) Available() bool {
	return s != nil && s.roDB != nil
}

// Summary 按维度汇总时间窗内的用量。
//
// since 与 until 共同界定时间窗：until 为零值时取当前时间。
// 传 until 是为了支持「自然日」这种日历边界窗口
// （今天 00:00:00 到 23:59:59.999），只靠 since 表达不了。
func (s *Store) Summary(ctx context.Context, since time.Time, groupBy string, until ...time.Time) (SummaryResult, error) {
	end := time.Now()
	if len(until) > 0 && !until[0].IsZero() {
		end = until[0]
	}
	res := SummaryResult{Since: since, Until: end, GroupBy: groupBy, Rows: []SummaryRow{}}
	if s == nil || s.roDB == nil {
		return res, ErrUnavailable
	}
	col, err := groupColumn(groupBy)
	if err != nil {
		return res, err
	}

	query := fmt.Sprintf(`SELECT %s AS k, %s
		FROM usage_records WHERE ts >= ? AND ts <= ?
		GROUP BY k ORDER BY calls DESC, k ASC`, col, summaryAggregates)

	rows, err := s.roDB.QueryContext(ctx, query, since.UnixMilli(), end.UnixMilli())
	if err != nil {
		return res, fmt.Errorf("查询用量汇总: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var row SummaryRow
		if err := rows.Scan(
			&row.Key, &row.Calls, &row.OK, &row.Errors, &row.Cancelled, &row.CacheHits,
			&row.InputTokens, &row.OutputTokens, &row.CacheReadTokens, &row.TotalTokens,
			&row.Cost, &row.Switched, &row.SwitchedUncached, &row.Unpriced,
			&row.AvgTTFTMs, &row.AvgDurationMs,
		); err != nil {
			return res, fmt.Errorf("读取用量汇总: %w", err)
		}
		res.Rows = append(res.Rows, row)
	}
	if err := rows.Err(); err != nil {
		return res, fmt.Errorf("查询用量汇总: %w", err)
	}

	total, err := s.totalRange(ctx, since, end)
	if err != nil {
		return res, err
	}
	res.Total = total
	return res, nil
}

// totalSince 汇总 since 之后（含）的全部用量，不分维度。
//
// 不设上界：周期汇总的窗口是「从 since 到现在」，
// 给它加上界会让未来时间戳的记录（时钟漂移、补录）被漏掉。
func (s *Store) totalSince(ctx context.Context, since time.Time) (SummaryRow, error) {
	var total SummaryRow
	query := fmt.Sprintf(`SELECT %s FROM usage_records WHERE ts >= ?`, summaryAggregates)
	if err := s.roDB.QueryRowContext(ctx, query, since.UnixMilli()).Scan(
		&total.Calls, &total.OK, &total.Errors, &total.Cancelled, &total.CacheHits,
		&total.InputTokens, &total.OutputTokens, &total.CacheReadTokens, &total.TotalTokens,
		&total.Cost, &total.Switched, &total.SwitchedUncached, &total.Unpriced,
		&total.AvgTTFTMs, &total.AvgDurationMs,
	); err != nil && err != sql.ErrNoRows {
		return total, fmt.Errorf("查询用量合计: %w", err)
	}
	return total, nil
}

// totalRange 汇总 [since, until] 闭区间内的全部用量，不分维度。
//
// 用于自然日这类两端都有明确边界的窗口。
func (s *Store) totalRange(ctx context.Context, since, until time.Time) (SummaryRow, error) {
	var total SummaryRow
	query := fmt.Sprintf(`SELECT %s FROM usage_records WHERE ts >= ? AND ts <= ?`, summaryAggregates)
	if err := s.roDB.QueryRowContext(ctx, query, since.UnixMilli(), until.UnixMilli()).Scan(
		&total.Calls, &total.OK, &total.Errors, &total.Cancelled, &total.CacheHits,
		&total.InputTokens, &total.OutputTokens, &total.CacheReadTokens, &total.TotalTokens,
		&total.Cost, &total.Switched, &total.SwitchedUncached, &total.Unpriced,
		&total.AvgTTFTMs, &total.AvgDurationMs,
	); err != nil && err != sql.ErrNoRows {
		return total, fmt.Errorf("查询用量合计: %w", err)
	}
	return total, nil
}

// periodAggregates 是汇总、周期与时间序列共用的计数与求和列。
const periodAggregates = `
	COUNT(*) AS calls,
	COALESCE(SUM(CASE WHEN status = 'ok' THEN 1 ELSE 0 END), 0) AS ok,
	COALESCE(SUM(CASE WHEN status = 'error' THEN 1 ELSE 0 END), 0) AS errors,
	COALESCE(SUM(CASE WHEN status = 'cancelled' THEN 1 ELSE 0 END), 0) AS cancelled,
	COALESCE(SUM(CASE WHEN cache_hit = 1 THEN 1 ELSE 0 END), 0) AS cache_hits,
	COALESCE(SUM(input_tokens), 0) AS input_tokens,
	COALESCE(SUM(output_tokens), 0) AS output_tokens,
	COALESCE(SUM(cache_read_tokens), 0) AS cache_read_tokens,
	COALESCE(SUM(total_tokens), 0) AS total_tokens,
	COALESCE(SUM(cost), 0) AS cost,
	COALESCE(SUM(CASE WHEN switched_from != '' THEN 1 ELSE 0 END), 0) AS switched,
	COALESCE(SUM(CASE WHEN switched_from != '' THEN input_tokens - cache_read_tokens ELSE 0 END), 0) AS switched_uncached`

// avgAggregates 是汇总与周期共用的平均值列；首包耗时只统计有值的请求。
const avgAggregates = `,
	COALESCE(AVG(CASE WHEN ttft_ms > 0 THEN ttft_ms END), 0) AS avg_ttft_ms,
	COALESCE(AVG(duration_ms), 0) AS avg_duration_ms`

// summaryAggregates 是汇总视图的全部聚合列。
const summaryAggregates = periodAggregates + `,
	COALESCE(SUM(unpriced), 0) AS unpriced` + avgAggregates

// Period 按日历周期（天/周/月）汇总用量，每个周期每个分组一行。
func (s *Store) Period(ctx context.Context, since time.Time, period, groupBy string) (PeriodResult, error) {
	res := PeriodResult{Since: since, Until: time.Now(), Period: period, GroupBy: groupBy, Rows: []PeriodRow{}}
	if s == nil || s.roDB == nil {
		return res, ErrUnavailable
	}
	expr, err := periodExpr(period)
	if err != nil {
		return res, err
	}
	col, err := groupColumn(groupBy)
	if err != nil {
		return res, err
	}

	query := fmt.Sprintf(`SELECT %s AS period, %s AS k, %s
		FROM usage_records WHERE ts >= ?
		GROUP BY period, k ORDER BY period DESC, calls DESC, k ASC`, expr, col, summaryAggregates)

	rows, err := s.roDB.QueryContext(ctx, query, since.UnixMilli())
	if err != nil {
		return res, fmt.Errorf("查询周期用量: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var row PeriodRow
		if err := rows.Scan(
			&row.Period, &row.Key, &row.Calls, &row.OK, &row.Errors, &row.Cancelled, &row.CacheHits,
			&row.InputTokens, &row.OutputTokens, &row.CacheReadTokens, &row.TotalTokens, &row.Cost,
			&row.Switched, &row.SwitchedUncached, &row.Unpriced, &row.AvgTTFTMs, &row.AvgDurationMs,
		); err != nil {
			return res, fmt.Errorf("读取周期用量: %w", err)
		}
		res.Rows = append(res.Rows, row)
	}
	if err := rows.Err(); err != nil {
		return res, fmt.Errorf("读取周期用量: %w", err)
	}

	total, err := s.totalSince(ctx, since)
	if err != nil {
		return res, err
	}
	res.Total = total
	return res, nil
}

// Series 返回按 bucket 分桶的用量时间序列。
func (s *Store) Series(ctx context.Context, since time.Time, bucket time.Duration, groupBy string) (SeriesResult, error) {
	res := SeriesResult{Since: since, Until: time.Now(), BucketMS: bucket.Milliseconds(), GroupBy: groupBy, Rows: []SeriesRow{}}
	if s == nil || s.roDB == nil {
		return res, ErrUnavailable
	}
	if bucket < time.Second {
		return res, fmt.Errorf("分桶粒度不能小于 1s")
	}
	col, err := groupColumn(groupBy)
	if err != nil {
		return res, err
	}
	bucketMS := bucket.Milliseconds()

	query := fmt.Sprintf(`SELECT (ts / ?) * ? AS bucket, %s AS k, %s
		FROM usage_records WHERE ts >= ?
		GROUP BY bucket, k ORDER BY bucket ASC, k ASC`, col, periodAggregates)

	rows, err := s.roDB.QueryContext(ctx, query, bucketMS, bucketMS, since.UnixMilli())
	if err != nil {
		return res, fmt.Errorf("查询用量时间序列: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var row SeriesRow
		if err := rows.Scan(
			&row.Bucket, &row.Key, &row.Calls, &row.OK, &row.Errors, &row.Cancelled, &row.CacheHits,
			&row.InputTokens, &row.OutputTokens, &row.CacheReadTokens, &row.TotalTokens, &row.Cost,
			&row.Switched, &row.SwitchedUncached,
		); err != nil {
			return res, fmt.Errorf("读取用量时间序列: %w", err)
		}
		res.Rows = append(res.Rows, row)
	}
	if err := rows.Err(); err != nil {
		return res, fmt.Errorf("查询用量时间序列: %w", err)
	}
	return res, nil
}

// RecentRecord 是最近一条请求的摘要记录。
//
// 看板的「最近活动」列表用：汇总接口只能给聚合数，
// 但排查问题时最需要的是「刚才那几条具体失败在哪」。
type RecentRecord struct {
	TS         int64   `json:"ts"`
	Model      string  `json:"model"`
	Provider   string  `json:"provider"`
	Client     string  `json:"client"`
	Agent      string  `json:"agent"`
	Session    string  `json:"session,omitempty"`
	Protocol   string  `json:"protocol"`
	Mode       string  `json:"mode"`
	Status     string  `json:"status"`
	Error      string  `json:"error"`
	Cost       float64 `json:"cost"`
	DurationMs int64   `json:"duration_ms"`
	Attempts   int64   `json:"attempts"`
}

// Recent 返回最近 limit 条请求记录，按时间倒序。
//
// limit 会被夹到 1 到 200，防止看板被当成明细导出接口。
func (s *Store) Recent(ctx context.Context, limit int) ([]RecentRecord, error) {
	out := []RecentRecord{}
	if s == nil || s.roDB == nil {
		return out, ErrUnavailable
	}
	if limit <= 0 {
		limit = 20
	}
	if limit > 200 {
		limit = 200
	}

	rows, err := s.roDB.QueryContext(ctx, `SELECT ts, model, provider, client, agent, session,
		protocol, mode, status, error, cost, duration_ms, attempts
		FROM usage_records ORDER BY ts DESC LIMIT ?`, limit)
	if err != nil {
		return out, fmt.Errorf("查询最近记录: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var r RecentRecord
		if err := rows.Scan(
			&r.TS, &r.Model, &r.Provider, &r.Client, &r.Agent, &r.Session,
			&r.Protocol, &r.Mode, &r.Status, &r.Error, &r.Cost, &r.DurationMs, &r.Attempts,
		); err != nil {
			return out, fmt.Errorf("读取最近记录: %w", err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return out, fmt.Errorf("查询最近记录: %w", err)
	}
	return out, nil
}
