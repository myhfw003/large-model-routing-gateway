package webui

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/myhfw003/large-model-routing-gateway/internal/config"
	"github.com/myhfw003/large-model-routing-gateway/internal/health"
	"github.com/myhfw003/large-model-routing-gateway/internal/quota"
	"github.com/myhfw003/large-model-routing-gateway/internal/usage"
)

const baseYAML = `
server:
  addr: "127.0.0.1:10008"
  api_keys:
    - { name: generic, env: GATEWAY_API_KEY }
providers:
  deepseek:
    base_url: "https://api.deepseek.com"
    api_key_env: DEEPSEEK_API_KEY
pricing:
  peak_hours: "Mon-Fri 09:00-12:00,14:00-18:00 Asia/Shanghai"
  models:
    model-a: { peak: { in: 2, out: 8, cache_hit: 0.04 }, off: { in: 1, out: 4, cache_hit: 0.02 } }
models:
  - { id: model-a, provider: deepseek, tier: strong, quality: 0.9, capabilities: [tools], context_limit: 100000, max_output: 8000 }
routing:
  mode: complexity
  complexity:
    thresholds: { c0: 0.35, c1: 0.70 }
  min_quality: { c0: 0.0, c1: 0.75, c2: 0.90 }
telemetry:
  decision_log: "logs/decision.jsonl"
`

// fakeUsage 是用量查询的测试替身。
type fakeUsage struct {
	available bool
}

func (f *fakeUsage) Available() bool { return f.available }

func (f *fakeUsage) Summary(_ context.Context, since time.Time, groupBy string, until ...time.Time) (usage.SummaryResult, error) {
	end := time.Now()
	if len(until) > 0 && !until[0].IsZero() {
		end = until[0]
	}
	return usage.SummaryResult{
		Since: since, Until: end, GroupBy: groupBy,
		Rows:  []usage.SummaryRow{{Key: "model-a", Calls: 3, OK: 3, Cost: 0.5}},
		Total: usage.SummaryRow{Calls: 3, OK: 3, Cost: 0.5, TotalTokens: 100},
	}, nil
}

func (f *fakeUsage) Series(_ context.Context, since time.Time, bucket time.Duration, groupBy string) (usage.SeriesResult, error) {
	return usage.SeriesResult{
		Since: since, Until: time.Now(), BucketMS: bucket.Milliseconds(), GroupBy: groupBy,
		Rows: []usage.SeriesRow{{Bucket: since.UnixMilli(), Key: "model-a", Calls: 3}},
	}, nil
}

func (f *fakeUsage) Recent(_ context.Context, limit int) ([]usage.RecentRecord, error) {
	return []usage.RecentRecord{{TS: time.Now().UnixMilli(), Model: "model-a", Status: "ok"}}, nil
}

func testConfig(t *testing.T) *config.Config {
	t.Helper()
	cfg, err := config.Parse([]byte(baseYAML))
	if err != nil {
		t.Fatalf("解析配置: %v", err)
	}
	return cfg
}

func newServer(t *testing.T, usage UsageQuerier) *Server {
	t.Helper()
	s, err := New(Deps{
		Config:     config.NewStore(testConfig(t)),
		Usage:      usage,
		Health:     health.New(),
		Token:      "test-token",
		Version:    "0.0.0-test",
		Addr:       "127.0.0.1:10010",
		SessionTTL: time.Hour,
	})
	if err != nil {
		t.Fatalf("创建看板: %v", err)
	}
	return s
}

// login 走一次登录流程，返回会话 cookie。
func login(t *testing.T, s *Server, token string) *http.Cookie {
	t.Helper()
	body := strings.NewReader(`{"token":"` + token + `"}`)
	req := httptest.NewRequest(http.MethodPost, "/ui/api/login", body)
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("登录状态码 %d，期望 200：%s", rec.Code, rec.Body.String())
	}
	for _, c := range rec.Result().Cookies() {
		if c.Name == sessionCookie {
			return c
		}
	}
	t.Fatal("登录未下发会话 cookie")
	return nil
}

func TestIndexServedWithoutLogin(t *testing.T) {
	s := newServer(t, &fakeUsage{available: true})
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("首页状态码 %d，期望 200", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "<title>llmgw 用量看板</title>") {
		t.Fatalf("首页内容不含预期标题：%s", rec.Body.String()[:200])
	}
}

func TestLoginRejectsWrongToken(t *testing.T) {
	s := newServer(t, &fakeUsage{available: true})
	req := httptest.NewRequest(http.MethodPost, "/ui/api/login", strings.NewReader(`{"token":"wrong"}`))
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("错误令牌状态码 %d，期望 401", rec.Code)
	}
}

func TestDashboardRequiresSession(t *testing.T) {
	s := newServer(t, &fakeUsage{available: true})
	req := httptest.NewRequest(http.MethodGet, "/ui/api/dashboard", nil)
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("未登录状态码 %d，期望 401", rec.Code)
	}
}

func TestDashboardAfterLogin(t *testing.T) {
	s := newServer(t, &fakeUsage{available: true})
	cookie := login(t, s, "test-token")

	req := httptest.NewRequest(http.MethodGet, "/ui/api/dashboard?since=24h", nil)
	req.AddCookie(cookie)
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("看板状态码 %d，期望 200：%s", rec.Code, rec.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("响应不是合法 JSON: %v", err)
	}
	if _, ok := body["status"]; !ok {
		t.Error("响应缺少 status 字段")
	}
	if _, ok := body["usage"]; !ok {
		t.Error("响应缺少 usage 字段")
	}
	if _, ok := body["models"]; !ok {
		t.Error("响应缺少 models 字段")
	}
	status, _ := body["status"].(map[string]any)
	if status["routing_mode"] != "complexity" {
		t.Errorf("路由模式 = %v，期望 complexity", status["routing_mode"])
	}
}

func TestDashboardRejectsBadWindow(t *testing.T) {
	s := newServer(t, &fakeUsage{available: true})
	cookie := login(t, s, "test-token")

	req := httptest.NewRequest(http.MethodGet, "/ui/api/dashboard?since=abc", nil)
	req.AddCookie(cookie)
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("非法时间窗状态码 %d，期望 400", rec.Code)
	}
}

func TestDashboardWithoutUsageStore(t *testing.T) {
	s := newServer(t, &fakeUsage{available: false})
	cookie := login(t, s, "test-token")

	req := httptest.NewRequest(http.MethodGet, "/ui/api/dashboard", nil)
	req.AddCookie(cookie)
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 %d，期望 200：%s", rec.Code, rec.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("响应不是合法 JSON: %v", err)
	}
	usageView, _ := body["usage"].(map[string]any)
	if usageView["available"] != false {
		t.Errorf("usage.available = %v，期望 false", usageView["available"])
	}
}

func TestLogoutDropsSession(t *testing.T) {
	s := newServer(t, &fakeUsage{available: true})
	cookie := login(t, s, "test-token")

	req := httptest.NewRequest(http.MethodPost, "/ui/api/logout", nil)
	req.AddCookie(cookie)
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("退出状态码 %d，期望 200", rec.Code)
	}

	req = httptest.NewRequest(http.MethodGet, "/ui/api/dashboard", nil)
	req.AddCookie(cookie)
	rec = httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("退出后仍可访问，状态码 %d，期望 401", rec.Code)
	}
}

func TestLoginRateLimit(t *testing.T) {
	s := newServer(t, &fakeUsage{available: true})
	// 连续错误登录应触发频率限制。
	var last int
	for i := 0; i < 15; i++ {
		req := httptest.NewRequest(http.MethodPost, "/ui/api/login", strings.NewReader(`{"token":"wrong"}`))
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, req)
		last = rec.Code
	}
	if last != http.StatusTooManyRequests {
		t.Fatalf("连续错误登录后状态码 %d，期望 429", last)
	}
}

func TestSessionEndpoint(t *testing.T) {
	s := newServer(t, &fakeUsage{available: true})

	req := httptest.NewRequest(http.MethodGet, "/ui/api/session", nil)
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("会话接口状态码 %d，期望 200", rec.Code)
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("响应不是合法 JSON: %v", err)
	}
	if body["authenticated"] != false {
		t.Errorf("未登录时 authenticated = %v，期望 false", body["authenticated"])
	}
}

func TestNewRequiresToken(t *testing.T) {
	if _, err := New(Deps{Config: config.NewStore(testConfig(t))}); err == nil {
		t.Fatal("缺少令牌时应报错")
	}
}

func TestParseWindow(t *testing.T) {
	now := time.Now()
	for _, raw := range []string{"1h", "24h", "7d", "30d"} {
		spec, err := parseWindow(raw, now)
		if err != nil {
			t.Fatalf("解析 %q 失败: %v", raw, err)
		}
		if !spec.Since.Before(now) {
			t.Errorf("%q 的起点不在现在之前", raw)
		}
		if spec.Calendar {
			t.Errorf("%q 不应标记为自然日口径", raw)
		}
	}
	if _, err := parseWindow("abc", now); err == nil {
		t.Error("非法时间窗应报错")
	}
}

// 默认口径必须是自然日：今天 00:00:00 起，与 `llmgw usage` 一致。
func TestParseWindowDefaultsToCalendarDay(t *testing.T) {
	now := time.Now()
	for _, raw := range []string{"", "today", "day"} {
		spec, err := parseWindow(raw, now)
		if err != nil {
			t.Fatalf("解析 %q 失败: %v", raw, err)
		}
		if !spec.Calendar {
			t.Errorf("%q 未标记为自然日口径", raw)
		}
		y, m, d := spec.Since.Date()
		ny, nm, nd := now.Date()
		if y != ny || m != nm || d != nd {
			t.Errorf("%q 的起点是 %d-%d-%d，期望今天 %d-%d-%d", raw, y, m, d, ny, nm, nd)
		}
		if spec.Since.Hour() != 0 || spec.Since.Minute() != 0 || spec.Since.Second() != 0 {
			t.Errorf("%q 的起点不是零点: %v", raw, spec.Since)
		}
		if spec.Until.Before(now) {
			t.Errorf("%q 的上界早于当前时间: %v", raw, spec.Until)
		}
	}
}

// 昨天窗口的上界必须落在今天零点之前。
func TestParseWindowYesterday(t *testing.T) {
	now := time.Now()
	spec, err := parseWindow("yesterday", now)
	if err != nil {
		t.Fatalf("解析 yesterday 失败: %v", err)
	}
	todayStart := usage.PeriodStart(usage.PeriodDay, now)
	if !spec.Until.Before(todayStart) {
		t.Errorf("昨天的上界 %v 未早于今天起点 %v", spec.Until, todayStart)
	}
	if !spec.Calendar {
		t.Error("yesterday 未标记为自然日口径")
	}
}

// 不带 since 参数时，接口返回的必须是自然日窗口。
func TestDashboardDefaultsToToday(t *testing.T) {
	s := newServer(t, &fakeUsage{available: true})
	cookie := login(t, s, "test-token")

	req := httptest.NewRequest(http.MethodGet, "/ui/api/dashboard", nil)
	req.AddCookie(cookie)
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 %d，期望 200：%s", rec.Code, rec.Body.String())
	}
	var body struct {
		Window struct {
			Label    string `json:"label"`
			Calendar bool   `json:"calendar"`
			Since    string `json:"since"`
		} `json:"window"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("响应不是合法 JSON: %v", err)
	}
	if body.Window.Label != "today" {
		t.Errorf("窗口标签 = %q，期望 today", body.Window.Label)
	}
	if !body.Window.Calendar {
		t.Error("默认窗口未标记为自然日")
	}
	since, err := time.Parse(time.RFC3339, body.Window.Since)
	if err != nil {
		t.Fatalf("解析 since 失败: %v", err)
	}
	if since.Hour() != 0 || since.Minute() != 0 {
		t.Errorf("since = %v，期望今天零点", since)
	}
}

// 确认静态资源可访问，页面在离线环境下也能完整加载。
func TestStaticAssetsServed(t *testing.T) {
	s := newServer(t, &fakeUsage{available: true})
	for _, path := range []string{"/ui/app.css", "/ui/app.js"} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Errorf("%s 状态码 %d，期望 200", path, rec.Code)
		}
		if rec.Body.Len() == 0 {
			t.Errorf("%s 内容为空", path)
		}
	}
}

// 静态资源必须带 ETag 与强制校验缓存策略：
// 网关升级后浏览器要能立刻拿到新版页面，而不是一直用旧脚本。
func TestStaticAssetsCaching(t *testing.T) {
	s := newServer(t, &fakeUsage{available: true})
	req := httptest.NewRequest(http.MethodGet, "/ui/app.js", nil)
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)

	etag := rec.Header().Get("ETag")
	if etag == "" {
		t.Fatal("缺少 ETag 头")
	}
	if cc := rec.Header().Get("Cache-Control"); !strings.Contains(cc, "no-cache") {
		t.Errorf("Cache-Control = %q，期望含 no-cache", cc)
	}

	// 带 If-None-Match 应回 304
	req2 := httptest.NewRequest(http.MethodGet, "/ui/app.js", nil)
	req2.Header.Set("If-None-Match", etag)
	rec2 := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusNotModified {
		t.Errorf("带 If-None-Match 的状态码 %d，期望 304", rec2.Code)
	}
}

// 首页要写入界面版本号，并替换掉占位符。
func TestIndexCarriesUIVersion(t *testing.T) {
	s := newServer(t, &fakeUsage{available: true})
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)

	body := rec.Body.String()
	if strings.Contains(body, uiVersionPlaceholder) {
		t.Error("首页仍带版本号占位符，未被替换")
	}
	if !strings.Contains(body, "界面版本") {
		t.Error("首页缺少界面版本标记")
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
		t.Errorf("首页 Cache-Control = %q，期望 no-store", cc)
	}
}

// 确认资源路径经过 URL 转义后仍可访问（避免路径穿越）。
func TestStaticAssetPathRejected(t *testing.T) {
	s := newServer(t, &fakeUsage{available: true})
	req := httptest.NewRequest(http.MethodGet, "/ui/"+url.PathEscape("../webui.go"), nil)
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code == http.StatusOK && strings.Contains(rec.Body.String(), "package webui") {
		t.Fatal("静态资源目录穿越未被拦截")
	}
}

// 看板额度视图要透出可选的周/月限额与重置时间；标称无限制的套餐单独标记。
func TestQuotaViewWeeklyMonthly(t *testing.T) {
	raw := baseYAML + `
plans:
  oc:
    sync: { enabled: true, url: "https://example.com/usage", key_env: OC_KEY }
    week: unlimited
  plain:
    sync: { enabled: true, url: "https://example.com/usage", key_env: PLAIN_KEY }
`
	cfg, err := config.Parse([]byte(raw))
	if err != nil {
		t.Fatalf("解析配置: %v", err)
	}
	store := config.NewStore(cfg)
	backend := quota.NewMemoryBackend()
	mgr := quota.NewManager(store, backend, "memory", nil, nil)
	now := time.Now()
	ctx := context.Background()
	if err := backend.SetSnapshot(ctx, "oc", quota.Snapshot{
		PctRemaining: 70, WeeklyPct: 50, WeeklyAvailable: true, WeeklyResetAt: now.Add(72 * time.Hour),
		MonthlyPct: 25, MonthlyAvailable: true, MonthlyResetAt: now.Add(500 * time.Hour),
		WindowStart: now.Add(-time.Hour), ResetAt: now.Add(4 * time.Hour), SyncedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	if err := backend.SetSnapshot(ctx, "plain", quota.Snapshot{
		PctRemaining: 80, WeeklyPct: 60, WeeklyAvailable: true,
		WindowStart: now.Add(-time.Hour), ResetAt: now.Add(4 * time.Hour), SyncedAt: now,
	}); err != nil {
		t.Fatal(err)
	}

	s := &Server{deps: Deps{Config: store, Quota: mgr}}
	byPlan := map[string]map[string]any{}
	for _, item := range s.quotaView(ctx) {
		byPlan[item["plan"].(string)] = item
	}
	oc := byPlan["oc"]
	if v, ok := oc["weekly_pct_remaining"].(float64); !ok || v != 50 {
		t.Errorf("oc 周限额 = %v，期望 50", oc["weekly_pct_remaining"])
	}
	if v, ok := oc["monthly_pct_remaining"].(float64); !ok || v != 25 {
		t.Errorf("oc 月限额 = %v，期望 25", oc["monthly_pct_remaining"])
	}
	if _, ok := oc["monthly_reset_at"].(time.Time); !ok {
		t.Errorf("oc 缺月限额重置时间: %v", oc["monthly_reset_at"])
	}
	if oc["week_unlimited"] != true {
		t.Errorf("oc 应标记周额度无限制，实际 %v", oc["week_unlimited"])
	}
	plain := byPlan["plain"]
	if _, ok := plain["monthly_pct_remaining"]; ok {
		t.Error("没有月限额的套餐不应出现 monthly_pct_remaining")
	}
	if plain["week_unlimited"] != nil {
		t.Error("普通套餐不应标记周额度无限制")
	}
}
