package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

func TestFormatWan(t *testing.T) {
	cases := []struct {
		in   int64
		want string
	}{
		{0, "0"},
		{1, "1"},
		{999, "999"},
		{1000, "1000"},    // 不足 5 位不加逗号
		{9999, "9999"},    // 4 位整不加逗号
		{10000, "1,0000"}, // 恰好一万
		{12345, "1,2345"},
		{10841053, "1084,1053"},    // 1084 万 1053
		{100000000, "1,0000,0000"}, // 一亿
		{1234567890, "12,3456,7890"},
		{-12345, "-1,2345"}, // 负数保留符号
	}
	for _, c := range cases {
		if got := formatWan(c.in); got != c.want {
			t.Errorf("formatWan(%d) = %q，期望 %q", c.in, got, c.want)
		}
	}
}

// 确认分隔符只作用于计数类列，成本与耗时列不受影响。
func TestUsageCellsFormatting(t *testing.T) {
	cells := usageCells(usageRow{
		Calls: 151, OK: 136, Errors: 14, Cancelled: 1, CacheHits: 0,
		InputTokens: 10750941, OutputTokens: 90112,
		CacheReadTokens: 10203812, TotalTokens: 10841053,
		Cost: 7.005911, AvgTTFTMs: 1383, AvgDurationMs: 8387,
	})
	out := strings.Join(cells, " ")
	for _, want := range []string{
		"1075,0941", "9,0112", "1020,3812", "1084,1053", // 万分位计数
		"7.005911", // 成本保持 6 位小数
	} {
		if !strings.Contains(out, want) {
			t.Errorf("输出缺少 %q:\n%s", want, out)
		}
	}
	// 小数值不应被加分隔符。
	for _, bad := range []string{"1,51", "1,36", "8,387"} {
		if strings.Contains(out, bad) {
			t.Errorf("输出不应出现 %q:\n%s", bad, out)
		}
	}
}

// 网格表格应有框线、表头与合计行，且各行列数一致。
func TestPrintGrid(t *testing.T) {
	var buf bytes.Buffer
	printGrid(&buf,
		[]string{"KEY", "CALLS"},
		[][]string{{"MiniMax-M4", "3"}, {"deepseek-v4-pro", "1"}},
		[]string{"TOTAL", "4"},
	)
	out := buf.String()
	for _, want := range []string{"┌", "┬", "┐", "├", "┼", "┤", "└", "┴", "┘", "│", "MiniMax-M4", "TOTAL"} {
		if !strings.Contains(out, want) {
			t.Errorf("表格缺少 %q:\n%s", want, out)
		}
	}
}

func TestUsageCommand(t *testing.T) {
	var gotSince, gotGroup string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/admin/usage/summary" {
			t.Errorf("路径 = %s", r.URL.Path)
		}
		gotSince = r.URL.Query().Get("since")
		gotGroup = r.URL.Query().Get("group_by")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"available": true,
			"since":     "2026-12-07T10:00:00Z",
			"until":     "2026-12-08T10:00:00Z",
			"group_by":  "model",
			"rows": []map[string]any{
				{
					"key": "MiniMax-M4", "calls": 3, "ok": 3, "errors": 0, "cancelled": 0,
					"input_tokens": 300, "output_tokens": 60, "cache_read_tokens": 30,
					"total_tokens": 360, "cost": 0.0, "avg_ttft_ms": 120, "avg_duration_ms": 900,
				},
			},
			"total": map[string]any{
				"calls": 3, "ok": 3, "input_tokens": 300, "output_tokens": 60,
				"cache_read_tokens": 30, "total_tokens": 360, "cost": 0.0,
				"avg_ttft_ms": 120, "avg_duration_ms": 900,
			},
		})
	}))
	defer srv.Close()

	t.Setenv("GW_ADMIN_ADDR", srv.URL)
	t.Setenv("GW_ADMIN_TOKEN", "test-token")

	out := captureStdout(t, func() {
		if err := run([]string{"usage", "--since", "24h", "--group-by", "model"}); err != nil {
			t.Fatalf("run(usage): %v", err)
		}
	})

	if gotSince != "24h" || gotGroup != "model" {
		t.Errorf("查询参数 since=%q group_by=%q", gotSince, gotGroup)
	}
	if !strings.Contains(out, "MiniMax-M4") || !strings.Contains(out, "TOTAL") {
		t.Errorf("输出缺少汇总行:\n%s", out)
	}
}

func TestUsageCommandUnavailable(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"available": false,
			"detail":    "用量库未启用（telemetry.usage_db 为空）",
		})
	}))
	defer srv.Close()

	t.Setenv("GW_ADMIN_ADDR", srv.URL)
	t.Setenv("GW_ADMIN_TOKEN", "test-token")

	err := run([]string{"usage"})
	if err == nil {
		t.Fatal("用量库不可用时应返回错误")
	}
	if ee, ok := err.(*exitError); !ok || ee.Code != 1 {
		t.Errorf("错误 = %v，期望 exitError(1)", err)
	}
}

func captureStdout(t *testing.T, fn func()) string {
	t.Helper()
	old := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = w
	done := make(chan string, 1)
	go func() {
		data, _ := io.ReadAll(r)
		done <- string(data)
	}()

	fn()

	_ = w.Close()
	os.Stdout = old
	out := <-done
	_ = r.Close()
	return out
}

func TestUsageByPeriod(t *testing.T) {
	var gotBy, gotGroup, gotSince string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/admin/usage/period" {
			t.Errorf("路径 = %s", r.URL.Path)
		}
		gotBy = r.URL.Query().Get("by")
		gotGroup = r.URL.Query().Get("group_by")
		gotSince = r.URL.Query().Get("since")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"available": true,
			"since":     "2026-11-09T00:00:00+08:00",
			"until":     "2026-12-08T10:00:00+08:00",
			"period":    "day",
			"group_by":  "model",
			"rows": []map[string]any{
				{
					"period": "2026-12-08", "key": "MiniMax-M4", "calls": 3, "ok": 3, "errors": 0,
					"input_tokens": 300, "output_tokens": 60, "cache_read_tokens": 30,
					"total_tokens": 360, "cost": 0.0012, "avg_ttft_ms": 120, "avg_duration_ms": 900,
				},
				{
					"period": "2026-12-07", "key": "deepseek-v4-pro", "calls": 1, "ok": 0, "errors": 1,
					"input_tokens": 100, "output_tokens": 0, "total_tokens": 100,
					"cost": 0.0003, "avg_ttft_ms": 0, "avg_duration_ms": 300,
				},
			},
			"total": map[string]any{
				"calls": 4, "ok": 3, "errors": 1, "input_tokens": 400, "output_tokens": 60,
				"cache_read_tokens": 30, "total_tokens": 460, "cost": 0.0015,
				"avg_ttft_ms": 90, "avg_duration_ms": 750,
			},
		})
	}))
	defer srv.Close()

	t.Setenv("GW_ADMIN_ADDR", srv.URL)
	t.Setenv("GW_ADMIN_TOKEN", "test-token")

	out := captureStdout(t, func() {
		if err := run([]string{"usage", "--by", "day", "--since", "30d"}); err != nil {
			t.Fatalf("run(usage --by day): %v", err)
		}
	})

	if gotBy != "day" || gotGroup != "model" || gotSince != "30d" {
		t.Errorf("查询参数 by=%q group_by=%q since=%q", gotBy, gotGroup, gotSince)
	}
	for _, want := range []string{
		"按 day 汇总", "PERIOD", "2026-12-08", "MiniMax-M4", "2026-12-07", "deepseek-v4-pro", "合计",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("输出缺少 %q:\n%s", want, out)
		}
	}
	// 合计行的数字应与各周期之和一致。
	if !strings.Contains(out, "4") || !strings.Contains(out, "460") {
		t.Errorf("输出缺少合计数字:\n%s", out)
	}
}

func TestUsageByPeriodDefaultSinceAndWeekNote(t *testing.T) {
	var gotSince string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotSince = r.URL.Query().Get("since")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"available": true,
			"since":     "2026-09-21T00:00:00+08:00",
			"until":     "2026-12-08T10:00:00+08:00",
			"period":    "week",
			"group_by":  "model",
			"rows":      []any{},
			"total":     map[string]any{},
		})
	}))
	defer srv.Close()

	t.Setenv("GW_ADMIN_ADDR", srv.URL)
	t.Setenv("GW_ADMIN_TOKEN", "test-token")

	out := captureStdout(t, func() {
		if err := run([]string{"usage", "--by", "week"}); err != nil {
			t.Fatalf("run(usage --by week): %v", err)
		}
	})
	if gotSince != "" {
		t.Errorf("未传 --since 时不应带 since，实际 %q", gotSince)
	}
	if !strings.Contains(out, "周一为起点") || !strings.Contains(out, "该时间窗内没有记录") {
		t.Errorf("输出:\n%s", out)
	}
}
