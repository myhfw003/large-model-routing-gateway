package main

import "testing"

// 构建时间按 UTC 注入，展示层换算成北京时间（UTC+8）。
func TestFormatBuildTimeShowsBeijingTime(t *testing.T) {
	cases := map[string]string{
		"2026-12-11T02:59:21Z": "2026-12-11 10:59:21", // UTC 02:59 → 北京 10:59
		"2026-12-11T16:30:00Z": "2026-12-12 00:30:00", // 跨日
		"2026-01-01T00:00:00Z": "2026-01-01 08:00:00",
	}
	for in, want := range cases {
		if got := formatBuildTime(in); got != want {
			t.Errorf("formatBuildTime(%q) = %q，期望 %q", in, got, want)
		}
	}
}

// 非 RFC3339 的值（dev/unknown 构建或旧产物）原样返回，不吞掉也不报错。
func TestFormatBuildTimePassesThroughUnknown(t *testing.T) {
	for _, in := range []string{"unknown", "dev", "", "2026-12-11 02:59:21"} {
		if got := formatBuildTime(in); got != in {
			t.Errorf("formatBuildTime(%q) 应原样返回，实际 %q", in, got)
		}
	}
}
