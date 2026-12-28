package usage

import "sort"

// 报表别名合并（参考 magpie 的 usageAliases）：把同一模型在不同渠道/不同 id 的
// 用量在汇总视图里合并为一行显示；请求明细、计价与预算仍按各自 id。
//
// 合并规则：数值列相加；均值列（AvgTTFTMs / AvgDurationMs）按调用数加权；
// 合并后按原排序约定重排（调用数降序）。

func aliasKey(key string, aliases map[string]string) string {
	if dst, ok := aliases[key]; ok && dst != "" {
		return dst
	}
	return key
}

func weightedAvg(a, b float64, callsA, callsB int64) float64 {
	total := callsA + callsB
	if total <= 0 {
		return 0
	}
	return (a*float64(callsA) + b*float64(callsB)) / float64(total)
}

// MergeAliasSummary 按别名合并汇总行。
func MergeAliasSummary(rows []SummaryRow, aliases map[string]string) []SummaryRow {
	if len(aliases) == 0 {
		return rows
	}
	idx := map[string]int{}
	out := make([]SummaryRow, 0, len(rows))
	for _, r := range rows {
		k := aliasKey(r.Key, aliases)
		if i, ok := idx[k]; ok {
			o := &out[i]
			o.OK += r.OK
			o.Errors += r.Errors
			o.Cancelled += r.Cancelled
			o.CacheHits += r.CacheHits
			o.InputTokens += r.InputTokens
			o.OutputTokens += r.OutputTokens
			o.CacheReadTokens += r.CacheReadTokens
			o.TotalTokens += r.TotalTokens
			o.Cost += r.Cost
			o.Switched += r.Switched
			o.SwitchedUncached += r.SwitchedUncached
			o.Unpriced += r.Unpriced
			o.AvgTTFTMs = weightedAvg(o.AvgTTFTMs, r.AvgTTFTMs, o.Calls, r.Calls)
			o.AvgDurationMs = weightedAvg(o.AvgDurationMs, r.AvgDurationMs, o.Calls, r.Calls)
			o.Calls += r.Calls
			continue
		}
		r.Key = k
		idx[k] = len(out)
		out = append(out, r)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Calls != out[j].Calls {
			return out[i].Calls > out[j].Calls
		}
		return out[i].Key < out[j].Key
	})
	return out
}

// MergeAliasPeriod 按别名合并周期汇总行（周期 + 键）。
func MergeAliasPeriod(rows []PeriodRow, aliases map[string]string) []PeriodRow {
	if len(aliases) == 0 {
		return rows
	}
	type key struct{ period, name string }
	idx := map[key]int{}
	out := make([]PeriodRow, 0, len(rows))
	for _, r := range rows {
		k := key{r.Period, aliasKey(r.Key, aliases)}
		if i, ok := idx[k]; ok {
			o := &out[i]
			o.OK += r.OK
			o.Errors += r.Errors
			o.Cancelled += r.Cancelled
			o.CacheHits += r.CacheHits
			o.InputTokens += r.InputTokens
			o.OutputTokens += r.OutputTokens
			o.CacheReadTokens += r.CacheReadTokens
			o.TotalTokens += r.TotalTokens
			o.Cost += r.Cost
			o.Switched += r.Switched
			o.SwitchedUncached += r.SwitchedUncached
			o.Unpriced += r.Unpriced
			o.AvgTTFTMs = weightedAvg(o.AvgTTFTMs, r.AvgTTFTMs, o.Calls, r.Calls)
			o.AvgDurationMs = weightedAvg(o.AvgDurationMs, r.AvgDurationMs, o.Calls, r.Calls)
			o.Calls += r.Calls
			continue
		}
		r.Key = k.name
		idx[k] = len(out)
		out = append(out, r)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Period != out[j].Period {
			return out[i].Period > out[j].Period
		}
		if out[i].Calls != out[j].Calls {
			return out[i].Calls > out[j].Calls
		}
		return out[i].Key < out[j].Key
	})
	return out
}

// MergeAliasSeries 按别名合并时间序列行（桶 + 键）。
func MergeAliasSeries(rows []SeriesRow, aliases map[string]string) []SeriesRow {
	if len(aliases) == 0 {
		return rows
	}
	type key struct {
		bucket int64
		name   string
	}
	idx := map[key]int{}
	out := make([]SeriesRow, 0, len(rows))
	for _, r := range rows {
		k := key{r.Bucket, aliasKey(r.Key, aliases)}
		if i, ok := idx[k]; ok {
			o := &out[i]
			o.Calls += r.Calls
			o.OK += r.OK
			o.Errors += r.Errors
			o.Cancelled += r.Cancelled
			o.CacheHits += r.CacheHits
			o.InputTokens += r.InputTokens
			o.OutputTokens += r.OutputTokens
			o.CacheReadTokens += r.CacheReadTokens
			o.TotalTokens += r.TotalTokens
			o.Cost += r.Cost
			o.Switched += r.Switched
			o.SwitchedUncached += r.SwitchedUncached
			continue
		}
		r.Key = k.name
		idx[k] = len(out)
		out = append(out, r)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Bucket != out[j].Bucket {
			return out[i].Bucket < out[j].Bucket
		}
		if out[i].Calls != out[j].Calls {
			return out[i].Calls > out[j].Calls
		}
		return out[i].Key < out[j].Key
	})
	return out
}
