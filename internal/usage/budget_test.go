package usage

import (
	"context"
	"database/sql"
	"path/filepath"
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

// 按会话汇总：同一会话的多次请求跨模型合并统计。
func TestSummaryGroupBySession(t *testing.T) {
	s, _ := openTestStore(t, 0)
	now := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	r1 := testRecord("req-1", now)
	r1.Session = "abcdef0123456789"
	r2 := testRecord("req-2", now.Add(time.Minute))
	r2.Session = "abcdef0123456789"
	r2.Decision.Model = "MiniMax-M3.1-Flash"
	r2.InputTokens, r2.OutputTokens, r2.TotalTokens = 200, 50, 250
	r3 := testRecord("req-3", now.Add(2*time.Minute))
	r3.Session = "ffffffffffffffff"
	s.Record(r1)
	s.Record(r2)
	s.Record(r3)
	if !s.WaitIdle(5 * time.Second) {
		t.Fatal("写入未完成")
	}
	res, err := s.Summary(context.Background(), now.Add(-time.Hour), GroupBySession)
	if err != nil {
		t.Fatalf("Summary: %v", err)
	}
	byKey := map[string]SummaryRow{}
	for _, row := range res.Rows {
		byKey[row.Key] = row
	}
	if got := byKey["abcdef0123456789"]; got.Calls != 2 || got.TotalTokens != 370 {
		t.Errorf("会话汇总不对: %+v", got)
	}
	if got := byKey["ffffffffffffffff"]; got.Calls != 1 {
		t.Errorf("另一会话汇总不对: %+v", got)
	}
}

// 老库升级：缺 session / list_cost 列时 Open 要能补列并建索引（索引不能先于补列创建）。
func TestOpenMigratesOldDatabase(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "old.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("打开老库: %v", err)
	}
	_, err = db.Exec(`CREATE TABLE usage_records (
	  request_id TEXT PRIMARY KEY, ts INTEGER NOT NULL, client TEXT NOT NULL DEFAULT '',
	  agent TEXT NOT NULL DEFAULT '', protocol TEXT NOT NULL DEFAULT '',
	  requested_model TEXT NOT NULL DEFAULT '', model TEXT NOT NULL DEFAULT '',
	  provider TEXT NOT NULL DEFAULT '', tier TEXT NOT NULL DEFAULT '',
	  mode TEXT NOT NULL DEFAULT '', complexity REAL NOT NULL DEFAULT 0,
	  input_tokens INTEGER NOT NULL DEFAULT 0, output_tokens INTEGER NOT NULL DEFAULT 0,
	  cache_read_tokens INTEGER NOT NULL DEFAULT 0, total_tokens INTEGER NOT NULL DEFAULT 0,
	  cost REAL NOT NULL DEFAULT 0, status TEXT NOT NULL DEFAULT '', error TEXT NOT NULL DEFAULT '',
	  ttft_ms INTEGER NOT NULL DEFAULT 0, duration_ms INTEGER NOT NULL DEFAULT 0,
	  attempts INTEGER NOT NULL DEFAULT 1, usage_estimated INTEGER NOT NULL DEFAULT 0,
	  cache_hit INTEGER NOT NULL DEFAULT 0, prefix_hash TEXT NOT NULL DEFAULT '',
	  prefix_state TEXT NOT NULL DEFAULT '', prefix_break TEXT NOT NULL DEFAULT '',
	  shadow_model TEXT NOT NULL DEFAULT '', absorbed TEXT NOT NULL DEFAULT '');
	INSERT INTO usage_records (request_id, ts) VALUES ('old', 1)`)
	if err != nil {
		t.Fatalf("建老表: %v", err)
	}
	_ = db.Close()

	s, err := Open(path, 0)
	if err != nil {
		t.Fatalf("Open 老库失败: %v", err)
	}
	defer s.Close()
	s.Record(testRecord("new", time.Now()))
	if !s.WaitIdle(5 * time.Second) {
		t.Fatal("写入未完成")
	}
	if _, err := s.Summary(context.Background(), time.Now().Add(-time.Hour), GroupBySession); err != nil {
		t.Fatalf("按会话汇总失败: %v", err)
	}
}

// 未计价调用在汇总与周期里单独计数。
func TestSummaryCountsUnpriced(t *testing.T) {
	s, _ := openTestStore(t, 0)
	now := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	r1 := testRecord("req-1", now)
	r1.Unpriced = true
	r2 := testRecord("req-2", now.Add(time.Minute))
	s.Record(r1)
	s.Record(r2)
	if !s.WaitIdle(5 * time.Second) {
		t.Fatal("写入未完成")
	}
	res, err := s.Summary(context.Background(), now.Add(-time.Hour), GroupByModel)
	if err != nil {
		t.Fatalf("Summary: %v", err)
	}
	if res.Total.Unpriced != 1 {
		t.Errorf("Total.Unpriced = %d，期望 1", res.Total.Unpriced)
	}
	per, err := s.Period(context.Background(), now.Add(-time.Hour), PeriodDay, GroupByModel)
	if err != nil {
		t.Fatalf("Period: %v", err)
	}
	if per.Total.Unpriced != 1 {
		t.Errorf("Period Total.Unpriced = %d，期望 1", per.Total.Unpriced)
	}
}
