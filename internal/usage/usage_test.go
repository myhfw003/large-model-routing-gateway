package usage

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	"github.com/myhfw003/large-model-routing-gateway/internal/router"
	"github.com/myhfw003/large-model-routing-gateway/internal/telemetry"
)

func testRecord(id string, ts time.Time) telemetry.DecisionRecord {
	return telemetry.DecisionRecord{
		TS:             ts,
		RequestID:      id,
		Client:         "claude-code",
		Agent:          "claude-code",
		Protocol:       "messages",
		RequestedModel: "auto",
		Decision: router.Decision{
			Model: "MiniMax-M4", Provider: "minimax", Tier: "strong",
			Mode: "strong_only", Complexity: 0.42,
			PrefixState: "stable", ShadowModel: "deepseek-v4-pro",
		},
		Attempts:     1,
		InputTokens:  100,
		OutputTokens: 20,
		CacheRead:    30,
		TotalTokens:  120,
		Cost:         0.0012,
		Status:       "ok",
		TTFTMs:       120,
		DurationMs:   900,
		PrefixHash:   "abc123",
		Absorbed:     []string{"thinking.adaptive"},
	}
}

func openTestStore(t *testing.T, retention time.Duration) (*Store, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "usage.db")
	s, err := Open(path, retention)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s, path
}

func TestRecordAndQuery(t *testing.T) {
	s, path := openTestStore(t, 0)
	now := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)
	s.Record(testRecord("req-1", now))
	s.Record(testRecord("req-2", now.Add(time.Second)))
	if !s.WaitIdle(5 * time.Second) {
		t.Fatalf("写入未完成，dropped=%d", s.Dropped())
	}

	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("打开只读连接: %v", err)
	}
	defer db.Close()

	var count int
	if err := db.QueryRow(`SELECT COUNT(*) FROM usage_records`).Scan(&count); err != nil {
		t.Fatalf("计数: %v", err)
	}
	if count != 2 {
		t.Fatalf("记录数 = %d，期望 2", count)
	}

	var (
		client, agent, model, provider, tier, mode, status string
		complexity, cost                                   float64
		input, output, cacheRead, total, attempts          int
		ttft, duration                                     int64
		prefixState, prefixBreak, shadowModel, absorbed    string
	)
	err = db.QueryRow(`SELECT client, agent, model, provider, tier, mode, status, complexity, cost,
	  input_tokens, output_tokens, cache_read_tokens, total_tokens, attempts, ttft_ms, duration_ms,
	  prefix_state, prefix_break, shadow_model, absorbed
	  FROM usage_records WHERE request_id = 'req-1'`).Scan(
		&client, &agent, &model, &provider, &tier, &mode, &status, &complexity, &cost,
		&input, &output, &cacheRead, &total, &attempts, &ttft, &duration,
		&prefixState, &prefixBreak, &shadowModel, &absorbed)
	if err != nil {
		t.Fatalf("查询: %v", err)
	}
	if client != "claude-code" || model != "MiniMax-M4" || provider != "minimax" || status != "ok" {
		t.Errorf("字段错误: %s %s %s %s", client, model, provider, status)
	}
	if complexity != 0.42 || cost != 0.0012 || input != 100 || cacheRead != 30 || total != 120 {
		t.Errorf("数值字段错误: %v %v %d %d %d", complexity, cost, input, cacheRead, total)
	}
	if ttft != 120 || duration != 900 || attempts != 1 {
		t.Errorf("延迟字段错误: %d %d %d", ttft, duration, attempts)
	}
	if prefixState != "stable" || shadowModel != "deepseek-v4-pro" || absorbed != `["thinking.adaptive"]` {
		t.Errorf("扩展字段错误: %s %s %s", prefixState, shadowModel, absorbed)
	}
}

func TestInsertReplaceSameRequest(t *testing.T) {
	s, path := openTestStore(t, 0)
	now := time.Now()
	rec := testRecord("req-dup", now)
	s.Record(rec)
	rec.Status = "error"
	rec.Error = "boom"
	s.Record(rec)
	if !s.WaitIdle(5 * time.Second) {
		t.Fatal("写入未完成")
	}
	db, _ := sql.Open("sqlite", path)
	defer db.Close()
	var count int
	var status string
	if err := db.QueryRow(`SELECT COUNT(*), MAX(status) FROM usage_records`).Scan(&count, &status); err != nil {
		t.Fatal(err)
	}
	if count != 1 || status != "error" {
		t.Errorf("同一 request_id 应覆盖: count=%d status=%s", count, status)
	}
}

func TestPrune(t *testing.T) {
	s, path := openTestStore(t, 24*time.Hour)
	now := time.Now()
	s.Record(testRecord("old", now.Add(-48*time.Hour)))
	s.Record(testRecord("new", now.Add(-time.Hour)))
	if !s.WaitIdle(5 * time.Second) {
		t.Fatal("写入未完成")
	}
	deleted, err := s.Prune(context.Background(), now)
	if err != nil {
		t.Fatalf("Prune: %v", err)
	}
	if deleted != 1 {
		t.Errorf("删除数 = %d，期望 1", deleted)
	}
	db, _ := sql.Open("sqlite", path)
	defer db.Close()
	var id string
	if err := db.QueryRow(`SELECT request_id FROM usage_records`).Scan(&id); err != nil {
		t.Fatal(err)
	}
	if id != "new" {
		t.Errorf("剩余记录 = %s，期望 new", id)
	}
}

func TestPruneDisabled(t *testing.T) {
	s, _ := openTestStore(t, 0)
	if n, err := s.Prune(context.Background(), time.Now()); err != nil || n != 0 {
		t.Errorf("retention=0 时不应清理: n=%d err=%v", n, err)
	}
}

func TestNilStoreSafe(t *testing.T) {
	var s *Store
	s.Record(testRecord("x", time.Now()))
	if !s.WaitIdle(time.Second) || s.Dropped() != 0 || s.Close() != nil {
		t.Error("nil store 应为安全的空操作")
	}
}

func TestCloseFlushesQueue(t *testing.T) {
	path := filepath.Join(t.TempDir(), "usage.db")
	s, err := Open(path, 0)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	for i := 0; i < 50; i++ {
		s.Record(testRecord("req-"+time.Now().Format("150405.000000")+"-"+string(rune('a'+i%26)), time.Now()))
	}
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	db, _ := sql.Open("sqlite", path)
	defer db.Close()
	var count int
	if err := db.QueryRow(`SELECT COUNT(*) FROM usage_records`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count == 0 {
		t.Error("Close 应把队列中的记录写盘")
	}
}

func TestOpenCreatesDirectory(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nested", "dir", "usage.db")
	s, err := Open(path, 0)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()
	if _, err := s.Prune(context.Background(), time.Now()); err != nil {
		t.Errorf("Prune: %v", err)
	}
}
