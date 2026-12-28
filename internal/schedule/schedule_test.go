package schedule

import (
	"testing"
	"time"
)

func TestNextOffPeakAlwaysPeak(t *testing.T) {
	// 配置语法表达不出「全天高峰」（时段左闭右开），这里直接构造，
	// 验证防御分支：找不到空闲时段时返回 ok=false，调用方不应无限延迟。
	days := make(map[time.Weekday]bool, 7)
	for d := time.Sunday; d <= time.Saturday; d++ {
		days[d] = true
	}
	s := &Schedule{
		loc:   time.UTC,
		days:  days,
		spans: []span{{start: 0, end: 24 * 60}},
	}
	at := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC) // 周一
	if !s.IsPeak(at, nil) {
		t.Fatal("该时刻应处于高峰")
	}
	if got, ok := s.NextOffPeak(at, nil); ok {
		t.Errorf("找不到空闲时段时应返回 ok=false，实际 %v", got)
	}
}


func TestActiveSpanStart(t *testing.T) {
	s, err := Parse("Mon-Fri 08:30-12:00,14:00-18:00 Asia/Shanghai")
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	loc, _ := time.LoadLocation("Asia/Shanghai")
	// 2026-12-28 是周一。
	in := time.Date(2026, 12, 28, 15, 20, 0, 0, loc)
	start, ok := s.ActiveSpanStart(in, nil)
	if !ok || !start.Equal(time.Date(2026, 12, 28, 14, 0, 0, 0, loc)) {
		t.Fatalf("14:00-18:00 时段起点应为 14:00，实际 %v（ok=%v）", start, ok)
	}
	if _, ok := s.ActiveSpanStart(time.Date(2026, 12, 28, 13, 0, 0, 0, loc), nil); ok {
		t.Error("13:00 不在时段内")
	}
	if _, ok := s.ActiveSpanStart(time.Date(2026, 12, 27, 15, 0, 0, 0, loc), nil); ok {
		t.Error("周日不在 Mon-Fri 时段内")
	}
	if _, ok := s.ActiveSpanStart(in, []string{"2026-12-28"}); ok {
		t.Error("节假日不应在时段内")
	}
}
