// Package schedule 解析与判断时段表达式（高峰时段用于定价，暂停时段用于路由）。
//
// 表达式形如 "Mon-Fri 09:00-12:00,14:00-18:00 Asia/Shanghai"；
// 落在时段内为 true，holidays 中的日期全天为 false。
package schedule

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

// Schedule 是时段定义，例如
// "Mon-Fri 09:00-12:00,14:00-18:00 Asia/Shanghai"。
//
// 落在高峰时段内按 peak 价，否则按 off 价；holidays 中的日期全天按 off 价。
type Schedule struct {
	days  map[time.Weekday]bool
	spans []span
	loc   *time.Location
}

type span struct{ start, end int } // 一天中的分钟数，左闭右开

var weekdayNames = map[string]time.Weekday{
	"sun": time.Sunday, "mon": time.Monday, "tue": time.Tuesday,
	"wed": time.Wednesday, "thu": time.Thursday, "fri": time.Friday,
	"sat": time.Saturday,
}

// Parse 解析时段表达式。空字符串表示没有时段（恒为 false）。
func Parse(expr string) (*Schedule, error) {
	expr = strings.TrimSpace(expr)
	if expr == "" {
		return &Schedule{loc: time.UTC}, nil
	}
	fields := strings.Fields(expr)
	if len(fields) < 2 {
		return nil, fmt.Errorf("时段至少需要「星期 时段」两段: %q", expr)
	}

	loc := time.UTC
	if len(fields) >= 3 {
		name := fields[len(fields)-1]
		parsed, err := time.LoadLocation(name)
		if err != nil {
			return nil, fmt.Errorf("无法加载时区 %q: %w", name, err)
		}
		loc = parsed
		fields = fields[:len(fields)-1]
	}

	s := &Schedule{loc: loc, days: make(map[time.Weekday]bool, 7)}

	days := fields[0]
	if err := s.parseDays(days); err != nil {
		return nil, err
	}

	timeSpec := strings.Join(fields[1:], "")
	if timeSpec == "" {
		return nil, fmt.Errorf("缺少时段范围: %q", expr)
	}
	for _, r := range strings.Split(timeSpec, ",") {
		start, end, err := parseRange(r)
		if err != nil {
			return nil, fmt.Errorf("时段 %q: %w", r, err)
		}
		s.spans = append(s.spans, span{start, end})
	}
	return s, nil
}

func (s *Schedule) parseDays(spec string) error {
	if strings.EqualFold(spec, "daily") || strings.EqualFold(spec, "all") {
		for d := time.Sunday; d <= time.Saturday; d++ {
			s.days[d] = true
		}
		return nil
	}
	for _, part := range strings.Split(spec, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if lo, hi, ok := strings.Cut(part, "-"); ok {
			start, err := parseWeekday(lo)
			if err != nil {
				return err
			}
			end, err := parseWeekday(hi)
			if err != nil {
				return err
			}
			for d := start; ; d = (d + 1) % 7 {
				s.days[d] = true
				if d == end {
					break
				}
			}
			continue
		}
		d, err := parseWeekday(part)
		if err != nil {
			return err
		}
		s.days[d] = true
	}
	if len(s.days) == 0 {
		return fmt.Errorf("没有有效的星期")
	}
	return nil
}

func parseWeekday(s string) (time.Weekday, error) {
	d, ok := weekdayNames[strings.ToLower(strings.TrimSpace(s))]
	if !ok {
		return 0, fmt.Errorf("无法解析星期 %q", s)
	}
	return d, nil
}

func parseRange(s string) (start, end int, err error) {
	lo, hi, ok := strings.Cut(strings.TrimSpace(s), "-")
	if !ok {
		return 0, 0, fmt.Errorf("缺少 '-'")
	}
	start, err = parseClock(lo)
	if err != nil {
		return 0, 0, err
	}
	end, err = parseClock(hi)
	if err != nil {
		return 0, 0, err
	}
	if start >= end {
		return 0, 0, fmt.Errorf("起始时间必须早于结束时间")
	}
	return start, end, nil
}

func parseClock(s string) (int, error) {
	h, m, ok := strings.Cut(strings.TrimSpace(s), ":")
	if !ok {
		return 0, fmt.Errorf("时间 %q 必须是 HH:MM", s)
	}
	hh, err := strconv.Atoi(h)
	if err != nil || hh < 0 || hh > 23 {
		return 0, fmt.Errorf("小时 %q 非法", h)
	}
	mm, err := strconv.Atoi(m)
	if err != nil || mm < 0 || mm > 59 {
		return 0, fmt.Errorf("分钟 %q 非法", m)
	}
	return hh*60 + mm, nil
}

// IsPeak 判断某一时刻是否处于时段内。holidays 中的日期全天返回 false。
func (s *Schedule) IsPeak(now time.Time, holidays []string) bool {
	if s == nil || len(s.spans) == 0 {
		return false
	}
	local := now.In(s.loc)
	date := local.Format("2006-01-02")
	for _, h := range holidays {
		if h == date {
			return false
		}
	}
	if !s.days[local.Weekday()] {
		return false
	}
	minute := local.Hour()*60 + local.Minute()
	for _, sp := range s.spans {
		if minute >= sp.start && minute < sp.end {
			return true
		}
	}
	return false
}

// ActiveSpanStart 返回 now 所在时段的那一段的起始时刻（按今天本地日期与时段起点）；
// 不在任何时段内时 ok=false。用于「本时段内已用多少 token」这类按窗口累计的判断。
func (s *Schedule) ActiveSpanStart(now time.Time, holidays []string) (time.Time, bool) {
	if s == nil || len(s.spans) == 0 {
		return time.Time{}, false
	}
	local := now.In(s.loc)
	date := local.Format("2006-01-02")
	for _, h := range holidays {
		if h == date {
			return time.Time{}, false
		}
	}
	if !s.days[local.Weekday()] {
		return time.Time{}, false
	}
	minute := local.Hour()*60 + local.Minute()
	for _, sp := range s.spans {
		if minute >= sp.start && minute < sp.end {
			return time.Date(local.Year(), local.Month(), local.Day(), sp.start/60, sp.start%60, 0, 0, s.loc), true
		}
	}
	return time.Time{}, false
}

// NextOffPeak 返回 now 之后（含 now）第一个不在高峰时段的时刻。
//
// 用于分时段调度：高峰期入队的任务在这里返回的时刻之后执行。
// 当前已是空闲时段时直接返回 now；7 天内找不到空闲时段（配置把全天都
// 划成高峰）时返回 ok=false，调用方应放弃延迟或拒绝入队。
func (s *Schedule) NextOffPeak(now time.Time, holidays []string) (time.Time, bool) {
	if s == nil || !s.IsPeak(now, holidays) {
		return now, true
	}
	// 峰值窗口边界都在整分钟上，按分钟递推即可。
	t := now.Truncate(time.Minute).Add(time.Minute)
	const maxLookahead = 7 * 24 * 60
	for i := 0; i < maxLookahead; i++ {
		if !s.IsPeak(t, holidays) {
			return t, true
		}
		t = t.Add(time.Minute)
	}
	return time.Time{}, false
}

