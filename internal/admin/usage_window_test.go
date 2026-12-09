package admin

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/myhfw003/large-model-routing-gateway/internal/router"
	"github.com/myhfw003/large-model-routing-gateway/internal/telemetry"
)

// usageSummaryWindow 是 summary 端点返回的时间窗。
type usageSummaryWindow struct {
	Available bool      `json:"available"`
	Since     time.Time `json:"since"`
	Until     time.Time `json:"until"`
	Total     struct {
		Calls int64 `json:"calls"`
	} `json:"total"`
}

// 不传 since 时，summary 默认统计当前自然日：今天 00:00:00 ~ 23:59:59。
//
// 这是「今天花了多少」的口径。滚动 24 小时窗口跨了日界，
// 早上看会含昨天的量，和日历口径对不上。
func TestUsageSummaryDefaultsToCurrentNaturalDay(t *testing.T) {
	h := newHarness(t)

	rec := h.request(t, http.MethodGet, "/admin/usage/summary?group_by=model", "admin-token", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d: %s", rec.Code, rec.Body.String())
	}
	var resp usageSummaryWindow
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}

	since := resp.Since.Local()
	until := resp.Until.Local()
	if since.Hour() != 0 || since.Minute() != 0 || since.Second() != 0 {
		t.Errorf("起点 = %s，期望今天 00:00:00", since.Format("15:04:05"))
	}
	if until.Hour() != 23 || until.Minute() != 59 || until.Second() != 59 {
		t.Errorf("终点 = %s，期望今天 23:59:59", until.Format("15:04:05"))
	}
	if since.Year() != until.Year() || since.YearDay() != until.YearDay() {
		t.Errorf("起止跨了日界：%s ~ %s", since, until)
	}
}

// 自然日窗口只统计当天的记录，不含昨天的。
func TestUsageSummaryNaturalDayExcludesYesterday(t *testing.T) {
	h := newHarness(t)

	// 昨天的记录（昨天 12:00）。
	yesterday := time.Now().AddDate(0, 0, -1).Truncate(24 * time.Hour).Add(12 * time.Hour)
	// 今天的记录（今天 1 小时前）。
	today := time.Now().Add(-time.Hour)

	records := []telemetry.DecisionRecord{
		{
			TS: yesterday, RequestID: "yesterday-1", Client: "claude-code", Status: "ok",
			TotalTokens: 100, Cost: 0.01,
			Decision: router.Decision{Model: "model-a", Provider: "deepseek", Tier: "strong"},
		},
		{
			TS: today, RequestID: "today-1", Client: "claude-code", Status: "ok",
			TotalTokens: 200, Cost: 0.02,
			Decision: router.Decision{Model: "model-a", Provider: "deepseek", Tier: "strong"},
		},
	}
	for _, rec := range records {
		h.usage.Record(rec)
	}
	if !h.usage.WaitIdle(5 * time.Second) {
		t.Fatalf("用量写入未完成，dropped=%d", h.usage.Dropped())
	}

	rec := h.request(t, http.MethodGet, "/admin/usage/summary?group_by=model", "admin-token", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d: %s", rec.Code, rec.Body.String())
	}
	var resp usageSummaryWindow
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Total.Calls != 1 {
		t.Errorf("自然日窗口的调用数 = %d，期望 1（只含今天的）", resp.Total.Calls)
	}
}

// 显式传 since 时改回滚动窗口，不受自然日默认影响。
func TestUsageSummaryExplicitSinceUsesRollingWindow(t *testing.T) {
	h := newHarness(t)

	rec := h.request(t, http.MethodGet, "/admin/usage/summary?since=2h&group_by=model", "admin-token", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d: %s", rec.Code, rec.Body.String())
	}
	var resp usageSummaryWindow
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}

	// 滚动窗口：起点在 2 小时前，终点是当前时间，不是自然日边界。
	since := resp.Since.Local()
	until := resp.Until.Local()
	if since.Hour() == 0 && since.Minute() == 0 && since.Second() == 0 {
		t.Errorf("显式 since 时起点不应是自然日边界：%s", since.Format("15:04:05"))
	}
	if until.Hour() == 23 && until.Minute() == 59 && until.Second() == 59 {
		t.Errorf("显式 since 时终点应是当前时间，不是日末：%s", until.Format("15:04:05"))
	}
	if gap := until.Sub(since); gap > 3*time.Hour || gap < time.Hour {
		t.Errorf("滚动窗口长度 = %v，期望约 2h", gap)
	}
}

// 非法的 since 仍然要报错。
func TestUsageSummaryRejectsInvalidSince(t *testing.T) {
	h := newHarness(t)

	for _, bad := range []string{"abc", "0h", "-1h", "400d"} {
		rec := h.request(t, http.MethodGet, "/admin/usage/summary?since="+bad, "admin-token", nil)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("since=%s 状态码 = %d，期望 400", bad, rec.Code)
		}
	}
}

// endOfDay 返回自然日的最后一刻。
func TestEndOfDay(t *testing.T) {
	day := time.Date(2026, 12, 9, 0, 0, 0, 0, time.Local)
	end := endOfDay(day)
	if end.Year() != 2026 || end.Month() != 12 || end.Day() != 9 {
		t.Errorf("终点日期 = %s，期望 2026-12-09", end.Format("2006-01-02"))
	}
	if end.Hour() != 23 || end.Minute() != 59 || end.Second() != 59 {
		t.Errorf("终点时刻 = %s，期望 23:59:59", end.Format("15:04:05"))
	}
	// 跨月时也要正确。
	monthEnd := endOfDay(time.Date(2026, 12, 31, 0, 0, 0, 0, time.Local))
	if monthEnd.Day() != 31 {
		t.Errorf("月末终点 = %s，期望 12-31", monthEnd.Format("2006-01-02"))
	}
}
