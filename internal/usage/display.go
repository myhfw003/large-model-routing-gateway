package usage

// 报表显示名转换（只影响展示）：把模型键按调用方给的映射函数改名。
// 看板与用量接口用 config.ModelDisplayName（厂商 display_prefix + display_name），
// 不改模型实际 ID、请求名与上游调用。

// RenameSummaryModels 改写汇总行的模型键，同时保持行顺序。
func RenameSummaryModels(rows []SummaryRow, name func(string) string) []SummaryRow {
	for i := range rows {
		if rows[i].Key != "" {
			rows[i].Key = name(rows[i].Key)
		}
	}
	return rows
}

// RenamePeriodModels 改写周期汇总行的模型键。
func RenamePeriodModels(rows []PeriodRow, name func(string) string) []PeriodRow {
	for i := range rows {
		if rows[i].Key != "" {
			rows[i].Key = name(rows[i].Key)
		}
	}
	return rows
}

// RenameSeriesModels 改写时间序列行的模型键。
func RenameSeriesModels(rows []SeriesRow, name func(string) string) []SeriesRow {
	for i := range rows {
		if rows[i].Key != "" {
			rows[i].Key = name(rows[i].Key)
		}
	}
	return rows
}
