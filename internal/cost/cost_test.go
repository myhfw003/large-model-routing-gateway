package cost

import (
	"testing"
	"time"

	"github.com/myhfw003/large-model-routing-gateway/internal/config"
	"github.com/myhfw003/large-model-routing-gateway/internal/protocol/ir"
)

func mustSchedule(t *testing.T, expr string) *Schedule {
	t.Helper()
	s, err := ParseSchedule(expr)
	if err != nil {
		t.Fatalf("ParseSchedule(%q) 报错: %v", expr, err)
	}
	return s
}

func beijing(t *testing.T, year int, month time.Month, day, hour, minute int) time.Time {
	t.Helper()
	loc, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		t.Fatalf("加载时区失败: %v", err)
	}
	return time.Date(year, month, day, hour, minute, 0, 0, loc)
}

func TestSchedulePeak(t *testing.T) {
	s := mustSchedule(t, "Mon-Fri 09:00-12:00,14:00-18:00 Asia/Shanghai")
	holidays := []string{"2026-12-08"}

	tests := []struct {
		name string
		at   time.Time
		want bool
	}{
		// 2026-12-07 是周一。
		{"周一上午高峰", beijing(t, 2026, 12, 7, 9, 30), true},
		{"周一中午空闲", beijing(t, 2026, 12, 7, 12, 30), false},
		{"周一下午高峰", beijing(t, 2026, 12, 7, 17, 59), true},
		{"周一下午 18:00 结束", beijing(t, 2026, 12, 7, 18, 0), false},
		{"周一早于 9 点", beijing(t, 2026, 12, 7, 8, 59), false},
		{"周六不在工作日", beijing(t, 2026, 12, 12, 10, 0), false},
		{"法定节假日全天空闲", beijing(t, 2026, 12, 8, 10, 0), false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := s.IsPeak(tc.at, holidays); got != tc.want {
				t.Errorf("IsPeak(%v) = %v, 期望 %v", tc.at, got, tc.want)
			}
		})
	}
}

func TestScheduleUTCConversion(t *testing.T) {
	s := mustSchedule(t, "Mon-Fri 09:00-18:00 Asia/Shanghai")
	// 北京时间周一 10:00 = UTC 周一 02:00。
	at := time.Date(2026, 12, 7, 2, 0, 0, 0, time.UTC)
	if !s.IsPeak(at, nil) {
		t.Error("UTC 时间应换算到 Asia/Shanghai 后判定为高峰")
	}
}

func TestParseScheduleRejects(t *testing.T) {
	for _, expr := range []string{
		"Mon-Fri",
		"Mon-Fri 25:00-26:00 Asia/Shanghai",
		"Mon-Fri 09:00-08:00 Asia/Shanghai",
		"Xyz 09:00-10:00 Asia/Shanghai",
		"Mon-Fri 09:00-10:00 Nowhere/Nothing",
	} {
		if _, err := ParseSchedule(expr); err == nil {
			t.Errorf("ParseSchedule(%q) 应当报错", expr)
		}
	}
}

func TestEffectiveCost(t *testing.T) {
	s := mustSchedule(t, "Mon-Fri 09:00-12:00,14:00-18:00 Asia/Shanghai")
	pricing := config.PricingConfig{
		Models: map[string]config.ModelPricing{
			"deepseek-flash": {
				Peak: config.Price{In: 2.0, Out: 8.0, CacheHit: 0.04},
				Off:  config.Price{In: 1.0, Out: 4.0, CacheHit: 0.02},
			},
		},
	}
	model := config.ModelConfig{ID: "deepseek-flash", Provider: "deepseek"}
	u := ir.Usage{InputTokens: 1_000_000, OutputTokens: 1_000_000, CacheReadTokens: 500_000}

	peakAt := beijing(t, 2026, 12, 7, 10, 0)
	offAt := beijing(t, 2026, 12, 7, 12, 30)

	if got, ok := EffectiveCost(model, pricing, s, peakAt, u); !ok || got != 9.02 {
		// 0.5M 未命中 * 2 + 0.5M 命中 * 0.04 + 1M 输出 * 8 = 1 + 0.02 + 8
		t.Errorf("高峰成本 = %v（ok=%v），期望 9.02", got, ok)
	}
	if got, ok := EffectiveCost(model, pricing, s, offAt, u); !ok || got != 4.51 {
		// 0.5 * 1 + 0.5 * 0.02 + 4
		t.Errorf("空闲成本 = %v（ok=%v），期望 4.51", got, ok)
	}
}

func TestEffectiveCostSubscriptionIsFree(t *testing.T) {
	m := config.ModelConfig{ID: "MiniMax-M4", Plan: "minimax_tokenplan_max"}
	if got, ok := EffectiveCost(m, config.PricingConfig{}, nil, time.Now(), ir.Usage{InputTokens: 1e6}); !ok || got != 0 {
		t.Errorf("订阅模型成本 = %v（ok=%v），期望 0", got, ok)
	}
}

func TestEffectiveCostMissingPricing(t *testing.T) {
	m := config.ModelConfig{ID: "unknown"}
	if _, ok := EffectiveCost(m, config.PricingConfig{}, nil, time.Now(), ir.Usage{}); ok {
		t.Error("缺少定价的按量模型应返回 ok=false")
	}
}

func TestNextOffPeak(t *testing.T) {
	s := mustSchedule(t, "Mon-Fri 09:00-12:00,14:00-18:00 Asia/Shanghai")
	holidays := []string{"2026-12-08"}

	tests := []struct {
		name   string
		at     time.Time
		want   time.Time
		wantOK bool
	}{
		// 2026-12-07 是周一。
		{"高峰中段", beijing(t, 2026, 12, 7, 9, 30), beijing(t, 2026, 12, 7, 12, 0), true},
		{"下午高峰", beijing(t, 2026, 12, 7, 14, 0), beijing(t, 2026, 12, 7, 18, 0), true},
		{"已经是空闲时段", beijing(t, 2026, 12, 7, 20, 0), beijing(t, 2026, 12, 7, 20, 0), true},
		// 周五下午高峰的下一段空闲从 18:00 开始，跨周末。
		{"周五傍晚", beijing(t, 2026, 12, 11, 17, 30), beijing(t, 2026, 12, 11, 18, 0), true},
		// 节假日全天按空闲价。
		{"节假日视为空闲", beijing(t, 2026, 12, 8, 10, 0), beijing(t, 2026, 12, 8, 10, 0), true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := s.NextOffPeak(tc.at, holidays)
			if ok != tc.wantOK {
				t.Fatalf("ok = %v，期望 %v", ok, tc.wantOK)
			}
			if !got.Equal(tc.want) {
				t.Errorf("NextOffPeak = %v，期望 %v", got, tc.want)
			}
		})
	}
}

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

func TestEffectiveCostForPayg(t *testing.T) {
	sched := mustSchedule(t, "")
	pricing := config.PricingConfig{Models: map[string]config.ModelPricing{
		"MiniMax-M4": {Peak: config.Price{In: 10, Out: 30, CacheHit: 0.5}, Off: config.Price{In: 5, Out: 15, CacheHit: 0.25}},
	}}
	sub := config.ModelConfig{ID: "MiniMax-M4", Provider: "minimax", Plan: "plan"}
	u := ir.Usage{InputTokens: 1_000_000, OutputTokens: 1_000_000}

	// 订阅内边际成本为 0。
	if v, ok := EffectiveCost(sub, pricing, sched, time.Now(), u); !ok || v != 0 {
		t.Errorf("订阅模型成本 = %v/%v，期望 0", v, ok)
	}
	// 按量兜底按 off 价计费：5 + 15 = 20 元。
	v, ok := EffectiveCostFor(sub, pricing, sched, time.Now(), u, true)
	if !ok || v != 20 {
		t.Errorf("按量成本 = %v/%v，期望 20", v, ok)
	}
	// 缺少价格时返回 ok=false。
	if _, ok := EffectiveCostFor(config.ModelConfig{ID: "nope", Plan: "plan"}, pricing, sched, time.Now(), u, true); ok {
		t.Error("缺少价格应返回 ok=false")
	}
}
