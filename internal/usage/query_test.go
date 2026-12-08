package usage

import (
	"context"
	"testing"
	"time"

	"github.com/myhfw003/large-model-routing-gateway/internal/telemetry"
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

func periodTestRecords() []telemetry.DecisionRecord {
	loc := time.Local
	at := func(y int, m time.Month, d, h int) time.Time {
		return time.Date(y, m, d, h, 0, 0, 0, loc)
	}
	// 2026-12-07 是周一；2026-12-13 是周日；2027-01-01 是周五。
	specs := []struct {
		id     string
		ts     time.Time
		model  string
		status string
	}{
		{"p-before", at(2026, 12, 6, 23), "MiniMax-M4", "ok"}, // 早于 since，应被排除
		{"p-mon-1", at(2026, 12, 7, 10), "MiniMax-M4", "ok"},
		{"p-mon-2", at(2026, 12, 7, 12), "MiniMax-M4", "ok"},
		{"p-tue", at(2026, 12, 8, 9), "deepseek-flash", "error"},
		{"p-sun", at(2026, 12, 13, 23), "MiniMax-M4", "ok"},
		{"p-fri", at(2027, 1, 1, 8), "MiniMax-M4", "ok"},
	}
	out := make([]telemetry.DecisionRecord, 0, len(specs))
	for _, sp := range specs {
		rec := testRecord(sp.id, sp.ts)
		rec.Decision.Model = sp.model
		rec.Decision.Provider = "test"
		rec.Status = sp.status
		out = append(out, rec)
	}
	return out
}

func TestPeriodByDay(t *testing.T) {
	s, _ := openTestStore(t, 0)
	for _, rec := range periodTestRecords() {
		s.Record(rec)
	}
	if !s.WaitIdle(5 * time.Second) {
		t.Fatal("写入未完成")
	}

	since := time.Date(2026, 12, 7, 0, 0, 0, 0, time.Local)
	res, err := s.Period(context.Background(), since, PeriodDay, GroupByModel)
	if err != nil {
		t.Fatalf("Period: %v", err)
	}
	if res.Period != PeriodDay || res.GroupBy != GroupByModel {
		t.Errorf("period/group_by = %s/%s", res.Period, res.GroupBy)
	}
	want := []PeriodRow{
		{Period: "2027-01-01", Key: "MiniMax-M4", Calls: 1, OK: 1},
		{Period: "2026-12-13", Key: "MiniMax-M4", Calls: 1, OK: 1},
		{Period: "2026-12-08", Key: "deepseek-flash", Calls: 1, Errors: 1},
		{Period: "2026-12-07", Key: "MiniMax-M4", Calls: 2, OK: 2},
	}
	if len(res.Rows) != len(want) {
		t.Fatalf("行数 = %d，期望 %d: %+v", len(res.Rows), len(want), res.Rows)
	}
	for i, w := range want {
		got := res.Rows[i]
		if got.Period != w.Period || got.Key != w.Key || got.Calls != w.Calls || got.OK != w.OK || got.Errors != w.Errors {
			t.Errorf("第 %d 行 = %+v，期望 %+v", i, got, w)
		}
	}
	// 每条记录 120 token（100 入 + 20 出），早于 since 的一条不计入。
	if res.Total.Calls != 5 || res.Total.TotalTokens != 600 || res.Total.InputTokens != 500 {
		t.Errorf("合计 = %+v", res.Total)
	}
	if res.Rows[3].TotalTokens != 240 || res.Rows[3].Cost < 0.00239 || res.Rows[3].Cost > 0.00241 {
		t.Errorf("12-07 行 token/成本 = %+v", res.Rows[3])
	}
	// 周期行也带平均值：12-07 两条记录的首包都是 120ms、总耗时都是 900ms。
	if res.Rows[3].AvgTTFTMs != 120 || res.Rows[3].AvgDurationMs != 900 {
		t.Errorf("12-07 行平均值 = ttft %v / duration %v", res.Rows[3].AvgTTFTMs, res.Rows[3].AvgDurationMs)
	}
}

func TestPeriodByWeek(t *testing.T) {
	s, _ := openTestStore(t, 0)
	for _, rec := range periodTestRecords() {
		s.Record(rec)
	}
	if !s.WaitIdle(5 * time.Second) {
		t.Fatal("写入未完成")
	}

	since := time.Date(2026, 12, 7, 0, 0, 0, 0, time.Local)
	res, err := s.Period(context.Background(), since, PeriodWeek, GroupByModel)
	if err != nil {
		t.Fatalf("Period: %v", err)
	}
	// 周一 12-07、周二 12-08、周日 12-13 属于同一周；周五 2027-01-01 属于 12-28 那一周。
	want := []PeriodRow{
		{Period: "2026-12-28", Key: "MiniMax-M4", Calls: 1, OK: 1},
		{Period: "2026-12-07", Key: "MiniMax-M4", Calls: 3, OK: 3},
		{Period: "2026-12-07", Key: "deepseek-flash", Calls: 1, Errors: 1},
	}
	if len(res.Rows) != len(want) {
		t.Fatalf("行数 = %d，期望 %d: %+v", len(res.Rows), len(want), res.Rows)
	}
	for i, w := range want {
		got := res.Rows[i]
		if got.Period != w.Period || got.Key != w.Key || got.Calls != w.Calls || got.OK != w.OK || got.Errors != w.Errors {
			t.Errorf("第 %d 行 = %+v，期望 %+v", i, got, w)
		}
	}
}

func TestPeriodByMonth(t *testing.T) {
	s, _ := openTestStore(t, 0)
	for _, rec := range periodTestRecords() {
		s.Record(rec)
	}
	if !s.WaitIdle(5 * time.Second) {
		t.Fatal("写入未完成")
	}

	since := time.Date(2026, 12, 7, 0, 0, 0, 0, time.Local)
	res, err := s.Period(context.Background(), since, PeriodMonth, GroupByModel)
	if err != nil {
		t.Fatalf("Period: %v", err)
	}
	want := []PeriodRow{
		{Period: "2027-01", Key: "MiniMax-M4", Calls: 1, OK: 1},
		{Period: "2026-12", Key: "MiniMax-M4", Calls: 3, OK: 3},
		{Period: "2026-12", Key: "deepseek-flash", Calls: 1, Errors: 1},
	}
	if len(res.Rows) != len(want) {
		t.Fatalf("行数 = %d，期望 %d: %+v", len(res.Rows), len(want), res.Rows)
	}
	for i, w := range want {
		got := res.Rows[i]
		if got.Period != w.Period || got.Key != w.Key || got.Calls != w.Calls || got.OK != w.OK || got.Errors != w.Errors {
			t.Errorf("第 %d 行 = %+v，期望 %+v", i, got, w)
		}
	}
}

func TestPeriodInvalidArgs(t *testing.T) {
	s, _ := openTestStore(t, 0)
	since := time.Now().Add(-time.Hour)
	if _, err := s.Period(context.Background(), since, "quarter", GroupByModel); err == nil {
		t.Error("不支持的周期应返回错误")
	}
	if _, err := s.Period(context.Background(), since, PeriodDay, "status"); err == nil {
		t.Error("不支持的维度应返回错误")
	}
	var nilStore *Store
	if _, err := nilStore.Period(context.Background(), since, PeriodDay, GroupByModel); err != ErrUnavailable {
		t.Errorf("nil store 错误 = %v", err)
	}
	if ValidPeriod("quarter") || !ValidPeriod(PeriodDay) || !ValidPeriod(PeriodWeek) || !ValidPeriod(PeriodMonth) {
		t.Error("ValidPeriod 判断错误")
	}
}

func TestPeriodStart(t *testing.T) {
	loc := time.Local
	cases := []struct {
		period string
		in     time.Time
		want   time.Time
	}{
		{PeriodDay, time.Date(2026, 12, 8, 15, 30, 0, 0, loc), time.Date(2026, 12, 8, 0, 0, 0, 0, loc)},
		{PeriodWeek, time.Date(2026, 12, 8, 15, 30, 0, 0, loc), time.Date(2026, 12, 7, 0, 0, 0, 0, loc)},
		{PeriodWeek, time.Date(2026, 12, 7, 0, 0, 0, 0, loc), time.Date(2026, 12, 7, 0, 0, 0, 0, loc)},
		{PeriodWeek, time.Date(2026, 12, 13, 23, 59, 0, 0, loc), time.Date(2026, 12, 7, 0, 0, 0, 0, loc)},
		{PeriodWeek, time.Date(2027, 1, 1, 8, 0, 0, 0, loc), time.Date(2026, 12, 28, 0, 0, 0, 0, loc)},
		{PeriodMonth, time.Date(2026, 12, 31, 23, 59, 0, 0, loc), time.Date(2026, 12, 1, 0, 0, 0, 0, loc)},
		{PeriodMonth, time.Date(2027, 1, 1, 0, 0, 0, 0, loc), time.Date(2027, 1, 1, 0, 0, 0, 0, loc)},
	}
	for _, tc := range cases {
		if got := PeriodStart(tc.period, tc.in); !got.Equal(tc.want) {
			t.Errorf("PeriodStart(%s, %s) = %s，期望 %s", tc.period, tc.in, got, tc.want)
		}
	}
}

func TestDefaultSince(t *testing.T) {
	now := time.Date(2026, 12, 8, 15, 30, 0, 0, time.Local)
	cases := []struct {
		period string
		want   time.Time
	}{
		{PeriodDay, time.Date(2026, 11, 9, 0, 0, 0, 0, time.Local)},  // 含今天共 30 天
		{PeriodWeek, time.Date(2026, 9, 21, 0, 0, 0, 0, time.Local)}, // 含本周共 12 周
		{PeriodMonth, time.Date(2026, 1, 1, 0, 0, 0, 0, time.Local)}, // 含本月共 12 个月
	}
	for _, tc := range cases {
		got := DefaultSince(tc.period, now)
		if !got.Equal(tc.want) {
			t.Errorf("DefaultSince(%s) = %s，期望 %s", tc.period, got, tc.want)
		}
		if got.Weekday() != time.Monday && tc.period == PeriodWeek {
			t.Errorf("周起点 %s 不是周一", got)
		}
	}
	if DefaultPeriods(PeriodDay) != 30 || DefaultPeriods(PeriodWeek) != 12 || DefaultPeriods(PeriodMonth) != 12 {
		t.Error("默认周期数错误")
	}
}

func TestParseSince(t *testing.T) {
	now := time.Date(2026, 12, 8, 15, 30, 0, 0, time.Local)
	cases := []struct {
		in   string
		want time.Time
	}{
		{"2026-11-01", time.Date(2026, 11, 1, 0, 0, 0, 0, time.Local)},
		{"2026-11", time.Date(2026, 11, 1, 0, 0, 0, 0, time.Local)},
		{"7d", now.AddDate(0, 0, -7)},
		{"12w", now.AddDate(0, 0, -84)},
		{" 24h ", now.Add(-24 * time.Hour)},
	}
	for _, tc := range cases {
		got, err := ParseSince(tc.in, now)
		if err != nil || !got.Equal(tc.want) {
			t.Errorf("ParseSince(%q) = %s, %v；期望 %s", tc.in, got, err, tc.want)
		}
	}
	for _, bad := range []string{"", "abc", "0h", "-1h", "2026-13-01", "2026/11/01"} {
		if _, err := ParseSince(bad, now); err == nil {
			t.Errorf("ParseSince(%q) 应失败", bad)
		}
	}
}
