package admin

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestRejectUnknownParams(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/admin/usage/summary?group_by=model&buckets=5m", nil)
	rec := httptest.NewRecorder()
	if rejectUnknownParams(rec, req, "since", "group_by") {
		t.Fatal("带未知参数 buckets 应被拒绝")
	}
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "buckets") {
		t.Fatalf("应 400 并点名未知参数，实际 %d %s", rec.Code, rec.Body.String())
	}
	req2 := httptest.NewRequest(http.MethodGet, "/admin/usage/summary?group_by=model&since=1h", nil)
	if !rejectUnknownParams(httptest.NewRecorder(), req2, "since", "group_by") {
		t.Fatal("合法参数不应被拒")
	}
}
