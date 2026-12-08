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
}

// SummaryResult 是按时间窗聚合后的汇总结果。
type SummaryResult struct {
	Since   time.Time    `json:"since"`
	Until   time.Time    `json:"until"`
	GroupBy string       `json:"group_by"`
	Rows    []SummaryRow `json:"rows"`
	Total   SummaryRow   `json:"total"`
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
	default:
		return "", fmt.Errorf("不支持的分组维度 %q（可选 model / provider / client / agent）", groupBy)
	}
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
func (s *Store) Summary(ctx context.Context, since time.Time, groupBy string) (SummaryResult, error) {
	res := SummaryResult{Since: since, Until: time.Now(), GroupBy: groupBy, Rows: []SummaryRow{}}
	if s == nil || s.roDB == nil {
		return res, ErrUnavailable
	}
	col, err := groupColumn(groupBy)
	if err != nil {
		return res, err
	}

	query := fmt.Sprintf(`SELECT %s AS k, %s
		FROM usage_records WHERE ts >= ?
		GROUP BY k ORDER BY calls DESC, k ASC`, col, summaryAggregates)

	rows, err := s.roDB.QueryContext(ctx, query, since.UnixMilli())
	if err != nil {
		return res, fmt.Errorf("查询用量汇总: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var row SummaryRow
		if err := rows.Scan(
			&row.Key, &row.Calls, &row.OK, &row.Errors, &row.Cancelled, &row.CacheHits,
			&row.InputTokens, &row.OutputTokens, &row.CacheReadTokens, &row.TotalTokens,
			&row.Cost, &row.AvgTTFTMs, &row.AvgDurationMs,
		); err != nil {
			return res, fmt.Errorf("读取用量汇总: %w", err)
		}
		res.Rows = append(res.Rows, row)
	}
	if err := rows.Err(); err != nil {
		return res, fmt.Errorf("查询用量汇总: %w", err)
	}

	totalQuery := fmt.Sprintf(`SELECT %s FROM usage_records WHERE ts >= ?`, summaryAggregates)
	if err := s.roDB.QueryRowContext(ctx, totalQuery, since.UnixMilli()).Scan(
		&res.Total.Calls, &res.Total.OK, &res.Total.Errors, &res.Total.Cancelled, &res.Total.CacheHits,
		&res.Total.InputTokens, &res.Total.OutputTokens, &res.Total.CacheReadTokens, &res.Total.TotalTokens,
		&res.Total.Cost, &res.Total.AvgTTFTMs, &res.Total.AvgDurationMs,
	); err != nil && err != sql.ErrNoRows {
		return res, fmt.Errorf("查询用量合计: %w", err)
	}
	return res, nil
}

const summaryAggregates = `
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
	COALESCE(AVG(CASE WHEN ttft_ms > 0 THEN ttft_ms END), 0) AS avg_ttft_ms,
	COALESCE(AVG(duration_ms), 0) AS avg_duration_ms`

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

	query := fmt.Sprintf(`SELECT (ts / ?) * ? AS bucket, %s AS k,
		COUNT(*) AS calls,
		COALESCE(SUM(CASE WHEN status = 'ok' THEN 1 ELSE 0 END), 0) AS ok,
		COALESCE(SUM(CASE WHEN status = 'error' THEN 1 ELSE 0 END), 0) AS errors,
		COALESCE(SUM(CASE WHEN status = 'cancelled' THEN 1 ELSE 0 END), 0) AS cancelled,
		COALESCE(SUM(CASE WHEN cache_hit = 1 THEN 1 ELSE 0 END), 0) AS cache_hits,
		COALESCE(SUM(input_tokens), 0) AS input_tokens,
		COALESCE(SUM(output_tokens), 0) AS output_tokens,
		COALESCE(SUM(cache_read_tokens), 0) AS cache_read_tokens,
		COALESCE(SUM(total_tokens), 0) AS total_tokens,
		COALESCE(SUM(cost), 0) AS cost
		FROM usage_records WHERE ts >= ?
		GROUP BY bucket, k ORDER BY bucket ASC, k ASC`, col)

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
