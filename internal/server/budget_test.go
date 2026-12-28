package server

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/myhfw003/large-model-routing-gateway/internal/cache"
	"github.com/myhfw003/large-model-routing-gateway/internal/config"
)

const budgetAgentKey = "test\x00openai-generic"

func budgetOKUpstream(t *testing.T) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"OK"},"finish_reason":"stop"}],
		  "usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`)
	}))
}

// 预算按上游返回的真实 usage 结算，而不是进门时的估算；在途预留随之释放。
func TestBudgetSettlesActualUsage(t *testing.T) {
	up := budgetOKUpstream(t)
	defer up.Close()
	cfg := testConfig(up.URL)
	cfg.Isolation.Limits.PerAgent.DailyTokens = 100000
	srv, _, _ := newServer(t, cfg)

	if rec := postChat(t, srv.Handler(), basicBody, "sk-test", nil); rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d；body=%s", rec.Code, rec.Body.String())
	}
	st := srv.limiter.BudgetUsed(budgetAgentKey, time.Now())
	if st.DailyTokens != 15 || st.WeeklyTokens != 15 {
		t.Fatalf("应按真实用量 15 结算，实际 %+v", st)
	}
}

// 超预算时 429，且被拒请求不占预算、不留预留。
func TestBudgetDeniedNotCounted(t *testing.T) {
	up := budgetOKUpstream(t)
	defer up.Close()
	cfg := testConfig(up.URL)
	cfg.Isolation.Limits.PerAgent.DailyTokens = 1
	srv, _, _ := newServer(t, cfg)

	rec := postChat(t, srv.Handler(), basicBody, "sk-test", nil)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("状态码 = %d，期望 429；body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "今日 token 预算已用完") {
		t.Errorf("错误文案不对: %s", rec.Body.String())
	}
	if st := srv.limiter.BudgetUsed(budgetAgentKey, time.Now()); st.DailyTokens != 0 || st.WeeklyTokens != 0 {
		t.Fatalf("被拒请求不应计入预算: %+v", st)
	}
}

// 重启回填：用量库里当天的用量计入预算，重启后不会归零。
func TestBudgetSeededFromUsage(t *testing.T) {
	up := budgetOKUpstream(t)
	defer up.Close()
	cfg := testConfig(up.URL)
	cfg.Isolation.Limits.PerAgent.DailyTokens = 20
	srv, _, _ := newServer(t, cfg)

	now := time.Now()
	srv.SeedBudgets(
		[]BudgetSeed{{Client: "test", Agent: "openai-generic", Provider: "deepseek", Model: "model-a", Tokens: 19, Cost: 0.1}},
		[]BudgetSeed{{Client: "test", Agent: "openai-generic", Provider: "deepseek", Model: "model-a", Tokens: 19, Cost: 0.1}},
		now,
	)
	rec := postChat(t, srv.Handler(), basicBody, "sk-test", nil)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("回填后 19 + 本轮估算超 20 应 429，实际 %d；body=%s", rec.Code, rec.Body.String())
	}
}

// 费用预算按挂牌价估算：按量模型的花费计入，超限 429。
func TestBudgetCostDenied(t *testing.T) {
	up := budgetOKUpstream(t)
	defer up.Close()
	cfg := testConfig(up.URL)
	cfg.Isolation.Limits.PerAgent.DailyCost = 0.000001
	srv, _, _ := newServer(t, cfg)

	first := postChat(t, srv.Handler(), basicBody, "sk-test", nil)
	if first.Code != http.StatusOK {
		t.Fatalf("首笔应通过（进门估算费用为 0），实际 %d；body=%s", first.Code, first.Body.String())
	}
	if st := srv.limiter.BudgetUsed(budgetAgentKey, time.Now()); st.DailyCost <= 0 {
		t.Fatalf("结算后应有挂牌价费用，实际 %+v", st)
	}
	second := postChat(t, srv.Handler(), basicBody, "sk-test", nil)
	if second.Code != http.StatusTooManyRequests || !strings.Contains(second.Body.String(), "费用预算已用完") {
		t.Fatalf("超费用预算应 429，实际 %d；body=%s", second.Code, second.Body.String())
	}
}

// 模型预算到上限时路由改走其他模型。
func TestModelBudgetRejectsModelInRouting(t *testing.T) {
	var gotModel string
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		gotModel, _ = body["model"].(string)
		io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"OK"},"finish_reason":"stop"}],
		  "usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`)
	}))
	defer up.Close()
	cfg := testConfig(up.URL)
	cfg.Isolation.Limits.PerModel = []config.ModelLimitsConfig{{Model: "deepseek/model-a", DailyTokens: 100}}
	srv, _, _ := newServer(t, cfg)
	srv.limiter.AddModelBudgetUsage("deepseek/model-a", 99, 0, time.Now())

	if rec := postChat(t, srv.Handler(), basicBody, "sk-test", nil); rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d；body=%s", rec.Code, rec.Body.String())
	}
	if gotModel != "model-b" {
		t.Fatalf("model-a 模型预算不足应改走 model-b，实际上游收到 %q", gotModel)
	}
}

// L1 缓存命中不消耗预算，也不遗留预留。
func TestBudgetCacheHitReleasesHold(t *testing.T) {
	up := budgetOKUpstream(t)
	defer up.Close()
	cfg := testConfig(up.URL)
	cfg.Cache.L1Exact.Enabled = true
	cfg.Cache.L1Exact.TTL = config.Duration(time.Hour)
	cfg.Isolation.Limits.PerAgent.DailyTokens = 1000
	srv, _, _ := newServer(t, cfg)
	srv.cache = cache.NewMemory(0, 0)

	first := postChat(t, srv.Handler(), basicBody, "sk-test", nil)
	if first.Code != http.StatusOK {
		t.Fatalf("首个请求状态码 = %d", first.Code)
	}
	before := srv.limiter.BudgetUsed(budgetAgentKey, time.Now())
	second := postChat(t, srv.Handler(), basicBody, "sk-test", nil)
	if second.Header().Get("X-GW-Cache") != "hit" {
		t.Fatalf("第二次应为缓存命中，X-GW-Cache = %q", second.Header().Get("X-GW-Cache"))
	}
	after := srv.limiter.BudgetUsed(budgetAgentKey, time.Now())
	if after != before {
		t.Fatalf("缓存命中不应改变预算已用: before=%+v after=%+v", before, after)
	}
}

// 决策记录里带会话键短哈希：同一会话一致、不同会话不同，且不含原文。
func TestSessionHashRecorded(t *testing.T) {
	up := budgetOKUpstream(t)
	defer up.Close()
	srv, _, _ := newServer(t, testConfig(up.URL))
	fake := &fakeUsage{}
	srv.usage = fake

	h1 := map[string]string{"X-GW-Session": "chat-one"}
	h2 := map[string]string{"X-GW-Session": "chat-two"}
	for _, h := range []map[string]string{h1, h1, h2} {
		if rec := postChat(t, srv.Handler(), basicBody, "sk-test", h); rec.Code != http.StatusOK {
			t.Fatalf("状态码 = %d；body=%s", rec.Code, rec.Body.String())
		}
	}
	got := fake.snapshot()
	if len(got) != 3 {
		t.Fatalf("记录数 = %d", len(got))
	}
	if got[0].Session == "" || len(got[0].Session) != 16 {
		t.Fatalf("会话哈希格式不对: %q", got[0].Session)
	}
	if got[0].Session != got[1].Session {
		t.Errorf("同一会话哈希应一致: %q vs %q", got[0].Session, got[1].Session)
	}
	if got[0].Session == got[2].Session {
		t.Errorf("不同会话哈希应不同: %q", got[0].Session)
	}
	if strings.Contains(got[0].Session, "chat-one") {
		t.Errorf("会话哈希不应包含原文: %q", got[0].Session)
	}
}

// 暂停规则：时段内直接暂停；配了阈值则本时段用量达到阈值后才暂停，时段外不暂停。
func TestModelPauseRules(t *testing.T) {
	up := budgetOKUpstream(t)
	defer up.Close()
	cfg := testConfig(up.URL)
	cfg.Isolation.Limits.PerModel = []config.ModelLimitsConfig{
		{Model: "deepseek/model-a", PauseHours: "daily 10:00-11:00 Asia/Shanghai", PauseAfterTokens: 100},
		{Model: "deepseek/model-b", PauseHours: "daily 10:00-11:00 Asia/Shanghai"},
	}
	srv, _, _ := newServer(t, cfg)
	mA := cfg.Models[0]
	mB := cfg.Models[1]
	shanghai, _ := time.LoadLocation("Asia/Shanghai")
	now := time.Date(2026, 12, 28, 10, 30, 0, 0, shanghai)

	// 时段内、未到阈值：model-a 可用；model-b 无阈值，整个时段暂停。
	if ok, reason := srv.modelBudgetAllowed(mA, 10, now); !ok {
		t.Fatalf("model-a 未达阈值应可用: %s", reason)
	}
	if ok, reason := srv.modelBudgetAllowed(mB, 10, now); ok || !strings.Contains(reason, "暂停时段") {
		t.Fatalf("model-b 应整个时段暂停: ok=%v reason=%s", ok, reason)
	}
	// model-a 本时段用了 90：还没到 100。
	srv.limiter.AddModelBudgetUsage(mA.Ref(), 90, 0, now.Add(-5*time.Minute))
	if ok, _ := srv.modelBudgetAllowed(mA, 5, now); !ok {
		t.Fatal("model-a 90 < 100 应可用")
	}
	// 时段外不暂停，也不看阈值。
	outside := time.Date(2026, 12, 28, 11, 30, 0, 0, shanghai)
	if ok, _ := srv.modelBudgetAllowed(mB, 10, outside); !ok {
		t.Fatal("时段外 model-b 应可用")
	}
	// 再加 10 到 100：达到阈值后暂停。
	srv.limiter.AddModelBudgetUsage(mA.Ref(), 10, 0, now.Add(-1*time.Minute))
	if ok, reason := srv.modelBudgetAllowed(mA, 5, now); ok || !strings.Contains(reason, "暂停阈值") {
		t.Fatalf("model-a 达到阈值应暂停: ok=%v reason=%s", ok, reason)
	}
}

// 没用价目表的模型：成功调用标 unpriced，费用保持 0 但汇总里单列，不假装免费。
func TestUnpricedModelMarked(t *testing.T) {
	up := budgetOKUpstream(t)
	defer up.Close()
	cfg := testConfig(up.URL)
	cfg.Pricing.Models = nil
	srv, _, _ := newServer(t, cfg)
	fake := &fakeUsage{}
	srv.usage = fake
	if rec := postChat(t, srv.Handler(), basicBody, "sk-test", nil); rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d；body=%s", rec.Code, rec.Body.String())
	}
	recs := fake.snapshot()
	if len(recs) != 1 || !recs[0].Unpriced {
		t.Fatalf("缺价目表的模型应标 unpriced: %+v", recs)
	}
}
