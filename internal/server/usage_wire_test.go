package server

import (
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/myhfw003/large-model-routing-gateway/internal/cache"
	"github.com/myhfw003/large-model-routing-gateway/internal/config"
	"github.com/myhfw003/large-model-routing-gateway/internal/telemetry"
)

// fakeUsage 记录服务器交给用量落库的记录。
type fakeUsage struct {
	mu   sync.Mutex
	recs []telemetry.DecisionRecord
}

func (f *fakeUsage) Record(rec telemetry.DecisionRecord) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.recs = append(f.recs, rec)
}

func (f *fakeUsage) snapshot() []telemetry.DecisionRecord {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]telemetry.DecisionRecord(nil), f.recs...)
}

func TestUsageRecordsDecision(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"OK"},"finish_reason":"stop"}],
		  "usage":{"prompt_tokens":8,"completion_tokens":2,"total_tokens":10}}`)
	}))
	defer up.Close()

	srv, _, _ := newServer(t, testConfig(up.URL))
	fake := &fakeUsage{}
	srv.usage = fake

	rec := postChat(t, srv.Handler(), basicBody, "sk-test", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d，body=%s", rec.Code, rec.Body.String())
	}
	got := fake.snapshot()
	if len(got) != 1 {
		t.Fatalf("用量记录数 = %d，期望 1", len(got))
	}
	r := got[0]
	if r.RequestID == "" || r.Status != "ok" || r.Decision.Model != "model-a" {
		t.Errorf("记录 = %+v", r)
	}
	if r.InputTokens != 8 || r.OutputTokens != 2 || r.TotalTokens != 10 {
		t.Errorf("用量字段 = %+v", r)
	}
	if r.Client != "test" || r.Agent != "openai-generic" || r.Protocol != "chat" {
		t.Errorf("归因字段 = %s/%s/%s", r.Client, r.Agent, r.Protocol)
	}
	if r.Decision.PrefixState != "first" {
		t.Errorf("前缀校验结论 = %q，期望 first", r.Decision.PrefixState)
	}
}

func TestUsageRecordsCacheHit(t *testing.T) {
	var calls int
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"OK"},"finish_reason":"stop"}],
		  "usage":{"prompt_tokens":8,"completion_tokens":2,"total_tokens":10}}`)
	}))
	defer up.Close()

	cfg := testConfig(up.URL)
	cfg.Cache.L1Exact.Enabled = true
	cfg.Cache.L1Exact.TTL = configDurationHours(1)
	srv, _, _ := newServer(t, cfg)
	srv.cache = cache.NewMemory(0, 0)
	fake := &fakeUsage{}
	srv.usage = fake

	if rec := postChat(t, srv.Handler(), basicBody, "sk-test", nil); rec.Code != http.StatusOK {
		t.Fatalf("首次状态码 = %d", rec.Code)
	}
	rec := postChat(t, srv.Handler(), basicBody, "sk-test", nil)
	if got := rec.Header().Get("X-GW-Cache"); got != "hit" {
		t.Fatalf("第二次应为缓存命中，X-GW-Cache = %q", got)
	}
	if calls != 1 {
		t.Errorf("上游调用数 = %d，期望 1", calls)
	}

	got := fake.snapshot()
	if len(got) != 2 {
		t.Fatalf("用量记录数 = %d，期望 2（含缓存命中）", len(got))
	}
	if got[0].CacheHit || !got[1].CacheHit {
		t.Errorf("缓存标记错误: first=%v second=%v", got[0].CacheHit, got[1].CacheHit)
	}
	// 缓存命中不经过上游，前缀校验结论应清空而不是沿用原始请求的结论。
	if got[1].Decision.PrefixState != "" || got[1].Decision.PrefixBreak != "" {
		t.Errorf("缓存命中的前缀结论应为空: %+v", got[1].Decision)
	}
}

func configDurationHours(h int) config.Duration { return config.Duration(time.Duration(h) * time.Hour) }
