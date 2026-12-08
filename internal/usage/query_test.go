package usage

import (
	"context"
	"testing"
	"time"
)

func TestSummaryByModel(t *testing.T) {
	s, _ := openTestStore(t, 0)
	now := time.Now().Add(-2 * time.Hour)

	ok := testRecord("sum-ok", now)
	failed := testRecord("sum-failed", now.Add(time.Minute))
	failed.Decision.Model = "deepseek-flash"
	failed.Decision.Provider = "deepseek"
	failed.Client = "codex"
	failed.Agent = "codex"
	failed.Status = "error"
	failed.InputTokens = 10
	failed.OutputTokens = 5
	failed.CacheRead = 0
	failed.TotalTokens = 15
	failed.Cost = 0.0001

	s.Record(ok)
	s.Record(failed)
	if !s.WaitIdle(5 * time.Second) {
		t.Fatal("写入未完成")
	}

	res, err := s.Summary(context.Background(), time.Now().Add(-3*time.Hour), GroupByModel)
	if err != nil {
		t.Fatalf("Summary: %v", err)
	}
	if res.GroupBy != GroupByModel || len(res.Rows) != 2 {
		t.Fatalf("分组结果 = %d 行，group_by=%s", len(res.Rows), res.GroupBy)
	}
	if res.Rows[0].Key != "MiniMax-M4" || res.Rows[0].Calls != 1 || res.Rows[0].OK != 1 {
		t.Errorf("第一行 = %+v", res.Rows[0])
	}
	if res.Rows[1].Key != "deepseek-flash" || res.Rows[1].Errors != 1 {
		t.Errorf("第二行 = %+v", res.Rows[1])
	}
	if res.Total.Calls != 2 || res.Total.OK != 1 || res.Total.Errors != 1 {
		t.Errorf("合计 = %+v", res.Total)
	}
	if res.Total.InputTokens != 110 || res.Total.OutputTokens != 25 || res.Total.TotalTokens != 135 {
		t.Errorf("合计 token = %+v", res.Total)
	}
	if res.Total.Cost < 0.00129 || res.Total.Cost > 0.00131 {
		t.Errorf("合计成本 = %v", res.Total.Cost)
	}
}

func TestSummaryByClient(t *testing.T) {
	s, _ := openTestStore(t, 0)
	now := time.Now().Add(-time.Hour)
	rec := testRecord("client-1", now)
	rec.Client = "codex"
	rec.Agent = "codex"
	s.Record(rec)
	if !s.WaitIdle(5 * time.Second) {
		t.Fatal("写入未完成")
	}

	res, err := s.Summary(context.Background(), time.Now().Add(-2*time.Hour), GroupByClient)
	if err != nil {
		t.Fatalf("Summary: %v", err)
	}
	if len(res.Rows) != 1 || res.Rows[0].Key != "codex" || res.Rows[0].Calls != 1 {
		t.Errorf("按客户端分组 = %+v", res.Rows)
	}
}

func TestSeries(t *testing.T) {
	s, _ := openTestStore(t, 0)
	now := time.Now()
	first := testRecord("series-1", now.Add(-90*time.Minute))
	second := testRecord("series-2", now.Add(-10*time.Minute))
	s.Record(first)
	s.Record(second)
	if !s.WaitIdle(5 * time.Second) {
		t.Fatal("写入未完成")
	}

	res, err := s.Series(context.Background(), now.Add(-2*time.Hour), 30*time.Minute, GroupByModel)
	if err != nil {
		t.Fatalf("Series: %v", err)
	}
	if res.BucketMS != (30 * time.Minute).Milliseconds() {
		t.Errorf("bucket_ms = %d", res.BucketMS)
	}
	if len(res.Rows) != 2 {
		t.Fatalf("时间序列行数 = %d，期望 2", len(res.Rows))
	}
	if res.Rows[0].Bucket >= res.Rows[1].Bucket {
		t.Errorf("桶未按时间升序: %d >= %d", res.Rows[0].Bucket, res.Rows[1].Bucket)
	}
	if res.Rows[0].Calls != 1 || res.Rows[1].Calls != 1 {
		t.Errorf("分桶调用数 = %+v", res.Rows)
	}
}

func TestSummaryInvalidGroupBy(t *testing.T) {
	s, _ := openTestStore(t, 0)
	if _, err := s.Summary(context.Background(), time.Now().Add(-time.Hour), "status"); err == nil {
		t.Error("不支持的维度应返回错误")
	}
	if _, err := s.Series(context.Background(), time.Now().Add(-time.Hour), time.Minute, "status"); err == nil {
		t.Error("不支持的维度应返回错误")
	}
}

func TestQueryUnavailable(t *testing.T) {
	var s *Store
	if s.Available() {
		t.Error("nil store 不应可用")
	}
	if _, err := s.Summary(context.Background(), time.Now().Add(-time.Hour), GroupByModel); err != ErrUnavailable {
		t.Errorf("Summary 错误 = %v", err)
	}
	if _, err := s.Series(context.Background(), time.Now().Add(-time.Hour), time.Minute, GroupByModel); err != ErrUnavailable {
		t.Errorf("Series 错误 = %v", err)
	}
}

func TestParseWindow(t *testing.T) {
	cases := []struct {
		in   string
		want time.Duration
	}{
		{"24h", 24 * time.Hour},
		{"90m", 90 * time.Minute},
		{"7d", 7 * 24 * time.Hour},
		{"1w", 7 * 24 * time.Hour},
		{"1.5d", 36 * time.Hour},
	}
	for _, tc := range cases {
		got, err := ParseWindow(tc.in)
		if err != nil || got != tc.want {
			t.Errorf("ParseWindow(%q) = %v, %v；期望 %v", tc.in, got, err, tc.want)
		}
	}
	for _, bad := range []string{"", "0h", "-1h", "abc", "7x"} {
		if _, err := ParseWindow(bad); err == nil {
			t.Errorf("ParseWindow(%q) 应失败", bad)
		}
	}
}

func TestDefaultBucket(t *testing.T) {
	cases := []struct {
		since time.Duration
		want  time.Duration
	}{
		{time.Hour, time.Minute},
		{24 * time.Hour, 5 * time.Minute},
		{7 * 24 * time.Hour, 30 * time.Minute},
		{30 * 24 * time.Hour, time.Hour},
	}
	for _, tc := range cases {
		if got := DefaultBucket(tc.since); got != tc.want {
			t.Errorf("DefaultBucket(%v) = %v，期望 %v", tc.since, got, tc.want)
		}
	}
}
