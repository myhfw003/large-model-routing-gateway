package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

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
