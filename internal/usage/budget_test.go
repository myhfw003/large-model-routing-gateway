package usage

import (
	"context"
	"testing"
	"time"
)

// BudgetTotals 按 client/agent/模型汇总；token 只算「未命中缓存的输入 + 输出」，
// 费用优先取挂牌价估算（list_cost），老记录没有时退回 cost。
func TestBudgetTotals(t *testing.T) {
	s, _ := openTestStore(t, 0)
	now := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	r1 := testRecord("req-1", now)
	r1.InputTokens, r1.CacheRead, r1.OutputTokens = 100, 30, 20
	r1.Cost, r1.ListCost = 0, 0.5 // 订阅模型：实付 0，挂牌价 0.5
	r2 := testRecord("req-2", now.Add(time.Minute))
	r2.Agent = "workbuddy"
	r2.Decision.Model = "MiniMax-M3.1-Flash"
	r2.InputTokens, r2.CacheRead, r2.OutputTokens = 50, 80, 10 // 缓存命中比输入还大：输入部分记 0
	r2.Cost, r2.ListCost = 0.2, 0
	old := testRecord("req-old", now.Add(-48*time.Hour))
	s.Record(r1)
	s.Record(r2)
	s.Record(old)
	if !s.WaitIdle(5 * time.Second) {
		t.Fatal("写入未完成")
	}

	totals, err := s.BudgetTotals(context.Background(), now.Add(-time.Hour))
	if err != nil {
		t.Fatalf("BudgetTotals: %v", err)
	}
	byKey := map[string]BudgetTotal{}
	for _, x := range totals {
		byKey[x.Agent+"/"+x.Model] = x
	}
	if _, ok := byKey["claude-code/MiniMax-M4"]; !ok {
		t.Fatalf("缺少 req-old 之外的记录: %+v", totals)
	}
	c1 := byKey["claude-code/MiniMax-M4"]
	if c1.Tokens != 90 || c1.Cost != 0.5 {
		t.Errorf("订阅模型应记未缓存输入+输出 90、挂牌价 0.5，实际 %+v", c1)
	}
	c2 := byKey["workbuddy/MiniMax-M3.1-Flash"]
	if c2.Tokens != 10 || c2.Cost != 0.2 {
		t.Errorf("缓存命中的输入不计入 token，费用缺 list_cost 时用 cost，实际 %+v", c2)
	}
}
