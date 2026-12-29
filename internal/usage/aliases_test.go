package usage

import "testing"

func TestMergeAliasSummary(t *testing.T) {
	aliases := map[string]string{"minimax/DeepSeek-Flash": "DeepSeek-Flash", "opencode/deepseek-v4.1-flash": "DeepSeek-Flash"}
	rows := []SummaryRow{
		{Key: "minimax/DeepSeek-Flash", Calls: 30, OK: 30, InputTokens: 100, TotalTokens: 200, Cost: 0, AvgTTFTMs: 100, AvgDurationMs: 1000},
		{Key: "opencode/deepseek-v4.1-flash", Calls: 10, OK: 9, Errors: 1, InputTokens: 50, TotalTokens: 80, Cost: 0.2, Unpriced: 1, AvgTTFTMs: 300, AvgDurationMs: 2000},
		{Key: "MiniMax-M4", Calls: 20, OK: 20, InputTokens: 900, TotalTokens: 1000},
	}
	out := MergeAliasSummary(rows, aliases)
	if len(out) != 2 {
		t.Fatalf("应合并为两行，实际 %d 行: %+v", len(out), out)
	}
	// 调用数降序：DeepSeek-Flash 40 在前，M4 20 在后。
	if out[0].Key != "DeepSeek-Flash" || out[0].Calls != 40 || out[0].TotalTokens != 280 || out[0].Errors != 1 || out[0].Unpriced != 1 {
		t.Errorf("合并行数值不对: %+v", out[0])
	}
	wantTTFT := (100*30 + 300*10) / 40.0
	if diff := out[0].AvgTTFTMs - wantTTFT; diff > 0.001 || diff < -0.001 {
		t.Errorf("均值应按调用数加权，实际 %v 期望 %v", out[0].AvgTTFTMs, wantTTFT)
	}
	if out[1].Key != "MiniMax-M4" {
		t.Errorf("未配置别名的模型保持原名: %+v", out[1])
	}
}

func TestMergeAliasPeriodAndSeries(t *testing.T) {
	aliases := map[string]string{"a": "merged", "b": "merged"}
	p := MergeAliasPeriod([]PeriodRow{
		{Period: "2026-12-28", Key: "a", Calls: 2},
		{Period: "2026-12-28", Key: "b", Calls: 3},
		{Period: "2026-12-27", Key: "a", Calls: 1},
	}, aliases)
	if len(p) != 2 || p[0].Period != "2026-12-28" || p[0].Key != "merged" || p[0].Calls != 5 {
		t.Fatalf("周期合并不对: %+v", p)
	}
	s := MergeAliasSeries([]SeriesRow{
		{Bucket: 1000, Key: "a", Calls: 1},
		{Bucket: 1000, Key: "b", Calls: 2},
		{Bucket: 2000, Key: "a", Calls: 1},
	}, aliases)
	if len(s) != 2 || s[0].Key != "merged" || s[0].Calls != 3 {
		t.Fatalf("时间序列合并不对: %+v", s)
	}
}

func TestRenameModels(t *testing.T) {
	up := func(s string) string { return "oc-" + s }
	s := RenameSummaryModels([]SummaryRow{{Key: "a", Calls: 2}, {Key: "", Calls: 1}}, up)
	if s[0].Key != "oc-a" || s[1].Key != "" {
		t.Errorf("汇总改名不对: %+v", s)
	}
	p := RenamePeriodModels([]PeriodRow{{Key: "b"}}, up)
	if p[0].Key != "oc-b" {
		t.Errorf("周期改名不对: %+v", p)
	}
	se := RenameSeriesModels([]SeriesRow{{Key: "c"}}, up)
	if se[0].Key != "oc-c" {
		t.Errorf("序列改名不对: %+v", se)
	}
}
