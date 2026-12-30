package admin

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/myhfw003/large-model-routing-gateway/internal/config"
	"github.com/myhfw003/large-model-routing-gateway/internal/health"
	"github.com/myhfw003/large-model-routing-gateway/internal/identity"
	"github.com/myhfw003/large-model-routing-gateway/internal/metrics"
	"github.com/myhfw003/large-model-routing-gateway/internal/quota"
	"github.com/myhfw003/large-model-routing-gateway/internal/router"
	"github.com/myhfw003/large-model-routing-gateway/internal/telemetry"
	"github.com/myhfw003/large-model-routing-gateway/internal/usage"
)

const baseYAML = `
server:
  addr: "127.0.0.1:8080"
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
    model-b: { peak: { in: 2, out: 8, cache_hit: 0.04 }, off: { in: 1, out: 4, cache_hit: 0.02 } }
plans:
  plan:
    sync:
      enabled: true
      url: "https://example.invalid/remains"
      key_env: MM_KEY
      interval: 30s
      stale_after: 2m
    window: { name: general_5h, api_model_name: general, safety_pct: 3, stale_safety_pct: 10, hard_stop_after: 10m }
    consumption: { model-a: 1000000 }
models:
  - { id: model-a, provider: deepseek, tier: strong, quality: 0.9, capabilities: [tools, json], context_limit: 100000, max_output: 8000, plan: plan }
  - { id: model-b, provider: deepseek, tier: strong, quality: 0.9, capabilities: [tools, json], context_limit: 100000, max_output: 8000 }
model_aliases:
  claude-sonnet-4-6: auto:strong
agents:
  profiles:
    - name: openai-generic
      protocol: chat
      base_url_hint: v1
routing:
  mode: strong_only
  complexity:
    thresholds: { c0: 0.35, c1: 0.70 }
  min_quality: { c0: 0.0, c1: 0.75, c2: 0.90 }
  fallback: [model-b]
  max_attempts: 2
telemetry:
  decision_log: "DECISION_LOG"
  usage_db: "USAGE_DB"
`

type harness struct {
	handler     http.Handler
	store       *config.Store
	basePath    string
	overrides   string
	auditPath   string
	decisionLog string
	usage       *usage.Store
	managed     *identity.ManagedStore
	srv         *Server
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	dir := t.TempDir()
	basePath := filepath.Join(dir, "config.yaml")
	overrides := filepath.Join(dir, "overrides.yaml")
	auditPath := filepath.Join(dir, "admin-audit.jsonl")
	decisionLog := filepath.Join(dir, "decision.jsonl")
	usagePath := filepath.Join(dir, "usage.db")

	yaml := strings.Replace(baseYAML, "DECISION_LOG", decisionLog, 1)
	yaml = strings.Replace(yaml, "USAGE_DB", usagePath, 1)
	if err := os.WriteFile(basePath, []byte(yaml), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg, err := config.LoadLayered(basePath, overrides)
	if err != nil {
		t.Fatalf("LoadLayered: %v", err)
	}
	store := config.NewStore(cfg)
	reload := func() error {
		next, err := config.LoadLayered(basePath, overrides)
		if err != nil {
			return err
		}
		store.Set(next)
		return nil
	}
	usageStore, err := usage.Open(usagePath, 0)
	if err != nil {
		t.Fatalf("打开用量库: %v", err)
	}
	managed, err := identity.OpenManagedStore(filepath.Join(dir, "virtual-keys.json"))
	if err != nil {
		t.Fatalf("打开托管 Key 存储: %v", err)
	}

	srv, err := New(Deps{
		Config:        store,
		BasePath:      basePath,
		OverridesPath: overrides,
		Version:       "test",
		Health:        health.New(),
		Quota:         quota.NewManager(store, quota.NewMemoryBackend(), "memory", func(string) string { return "k" }, nil),
		Usage:         usageStore,
		Metrics:       metrics.New(),
		Token:         "admin-token",
		AdminAddr:     "127.0.0.1:10007",
		AuditPath:     auditPath,
		DecisionsPath: decisionLog,
		Reload:        reload,
		ManagedKeys:   managed,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() {
		_ = srv.Close()
		_ = usageStore.Close()
	})
	return &harness{
		handler: srv.Handler(), store: store, basePath: basePath,
		overrides: overrides, auditPath: auditPath, decisionLog: decisionLog,
		usage: usageStore, managed: managed, srv: srv,
	}
}

func (h *harness) request(t *testing.T, method, path, token string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var reader *strings.Reader
	if body == nil {
		reader = strings.NewReader("")
	} else {
		data, _ := json.Marshal(body)
		reader = strings.NewReader(string(data))
	}
	req := httptest.NewRequest(method, path, reader)
	req.RemoteAddr = "127.0.0.1:34567"
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	h.handler.ServeHTTP(rec, req)
	return rec
}

func TestAdminAuth(t *testing.T) {
	h := newHarness(t)

	rec := h.request(t, http.MethodGet, "/admin/status", "", nil)
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("无 token 状态码 = %d，期望 401", rec.Code)
	}
	rec = h.request(t, http.MethodGet, "/admin/status", "wrong", nil)
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("错误 token 状态码 = %d，期望 401", rec.Code)
	}

	req := httptest.NewRequest(http.MethodGet, "/admin/status", nil)
	req.RemoteAddr = "192.0.2.10:1234"
	req.Header.Set("Authorization", "Bearer admin-token")
	rec = httptest.NewRecorder()
	h.handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Errorf("非回环来源状态码 = %d，期望 403", rec.Code)
	}

	if data, err := os.ReadFile(h.auditPath); err != nil || len(data) == 0 {
		t.Errorf("失败尝试应写入审计日志: err=%v", err)
	}
}

func TestUsageSummaryAndSeries(t *testing.T) {
	h := newHarness(t)
	now := time.Now().Add(-30 * time.Minute)
	records := []telemetry.DecisionRecord{
		{
			TS: now, RequestID: "usage-1", Client: "claude-code", Agent: "claude-code",
			Protocol: "messages", Status: "ok",
			InputTokens: 100, OutputTokens: 20, CacheRead: 10, TotalTokens: 120,
			Cost: 0.001, TTFTMs: 100, DurationMs: 800,
			Decision: router.Decision{Model: "model-a", Provider: "deepseek", Tier: "strong"},
		},
		{
			TS: now.Add(time.Minute), RequestID: "usage-2", Client: "codex", Agent: "codex",
			Protocol: "responses", Status: "error",
			InputTokens: 50, OutputTokens: 0, TotalTokens: 50,
			Cost: 0.0005, DurationMs: 300,
			Decision: router.Decision{Model: "model-b", Provider: "deepseek", Tier: "strong"},
		},
	}
	for _, rec := range records {
		h.usage.Record(rec)
	}
	if !h.usage.WaitIdle(5 * time.Second) {
		t.Fatalf("用量写入未完成，dropped=%d", h.usage.Dropped())
	}

	rec := h.request(t, http.MethodGet, "/admin/usage/summary?since=2h&group_by=model", "admin-token", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("summary 状态码 = %d: %s", rec.Code, rec.Body.String())
	}
	var summary struct {
		Available bool               `json:"available"`
		Rows      []usage.SummaryRow `json:"rows"`
		Total     usage.SummaryRow   `json:"total"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &summary); err != nil {
		t.Fatal(err)
	}
	if !summary.Available || len(summary.Rows) != 2 {
		t.Fatalf("summary = %+v", summary)
	}
	if summary.Total.Calls != 2 || summary.Total.OK != 1 || summary.Total.Errors != 1 {
		t.Errorf("summary 合计 = %+v", summary.Total)
	}
	if summary.Total.TotalTokens != 170 || summary.Total.InputTokens != 150 {
		t.Errorf("summary token 合计 = %+v", summary.Total)
	}

	rec = h.request(t, http.MethodGet, "/admin/usage/series?since=2h&bucket=1m&group_by=model", "admin-token", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("series 状态码 = %d: %s", rec.Code, rec.Body.String())
	}
	var series struct {
		Available bool              `json:"available"`
		BucketMS  int64             `json:"bucket_ms"`
		Rows      []usage.SeriesRow `json:"rows"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &series); err != nil {
		t.Fatal(err)
	}
	if !series.Available || series.BucketMS != int64(time.Minute/time.Millisecond) || len(series.Rows) != 2 {
		t.Errorf("series = %+v", series)
	}

	rec = h.request(t, http.MethodGet, "/admin/usage/summary?group_by=status", "admin-token", nil)
	if rec.Code != http.StatusBadRequest {
		t.Errorf("非法 group_by 状态码 = %d，期望 400", rec.Code)
	}
	rec = h.request(t, http.MethodGet, "/admin/usage/series?since=30d&bucket=1s", "admin-token", nil)
	if rec.Code != http.StatusBadRequest {
		t.Errorf("过细分桶状态码 = %d，期望 400", rec.Code)
	}
}

func TestAdminStatusAndConfigGet(t *testing.T) {
	h := newHarness(t)

	rec := h.request(t, http.MethodGet, "/admin/status", "admin-token", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d", rec.Code)
	}
	var st map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &st); err != nil {
		t.Fatal(err)
	}
	if st["routing_mode"] != "strong_only" {
		t.Errorf("routing_mode = %v", st["routing_mode"])
	}

	rec = h.request(t, http.MethodGet, "/admin/config?path=routing.mode", "admin-token", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("config get 状态码 = %d", rec.Code)
	}
	var got struct {
		Value string `json:"value"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &got)
	if got.Value != "strong_only" {
		t.Errorf("routing.mode = %q", got.Value)
	}

	rec = h.request(t, http.MethodGet, "/admin/config?path=no.such.path", "admin-token", nil)
	if rec.Code != http.StatusNotFound {
		t.Errorf("不存在路径状态码 = %d，期望 404", rec.Code)
	}
}

func TestAdminConfigSetHotAndRollback(t *testing.T) {
	h := newHarness(t)

	rec := h.request(t, http.MethodPut, "/admin/config", "admin-token",
		map[string]any{"path": "routing.alpha", "value": 0.77})
	if rec.Code != http.StatusOK {
		t.Fatalf("config set 状态码 = %d, body=%s", rec.Code, rec.Body.String())
	}
	if got := h.store.Get().Routing.Alpha; got != 0.77 {
		t.Errorf("热加载后 alpha = %v，期望 0.77", got)
	}
	if data, err := os.ReadFile(h.overrides); err != nil || !strings.Contains(string(data), "alpha") {
		t.Errorf("overrides 应写入 alpha: err=%v data=%s", err, data)
	}

	// 非法值：校验失败必须回滚覆盖文件且不生效。
	rec = h.request(t, http.MethodPut, "/admin/config", "admin-token",
		map[string]any{"path": "routing.mode", "value": "cheapest"})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("非法 routing.mode 状态码 = %d，期望 400", rec.Code)
	}
	if got := h.store.Get().Routing.Mode; got != "strong_only" {
		t.Errorf("校验失败后路由模式 = %q，应保持 strong_only", got)
	}
	data, _ := os.ReadFile(h.overrides)
	if strings.Contains(string(data), "cheapest") {
		t.Errorf("校验失败后 overrides 不应保留非法值: %s", data)
	}

	// 重启项：写入覆盖但返回 restart_required。
	rec = h.request(t, http.MethodPut, "/admin/config", "admin-token",
		map[string]any{"path": "server.addr", "value": "127.0.0.1:9999"})
	if rec.Code != http.StatusOK {
		t.Fatalf("重启项状态码 = %d", rec.Code)
	}
	var resp struct {
		RestartRequired bool `json:"restart_required"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &resp)
	if !resp.RestartRequired {
		t.Error("server.addr 应标记 restart_required")
	}
	if h.store.Get().Server.Addr != "127.0.0.1:8080" {
		t.Errorf("重启项不应热生效，当前 addr=%s", h.store.Get().Server.Addr)
	}
}

func TestAdminModelToggle(t *testing.T) {
	h := newHarness(t)

	rec := h.request(t, http.MethodPost, "/admin/models/deepseek/model-a", "admin-token",
		map[string]any{"enabled": false})
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d, body=%s", rec.Code, rec.Body.String())
	}
	m, ok := h.store.Get().ModelByRef("deepseek", "model-a")
	if !ok || m.IsEnabled() {
		t.Errorf("model-a 应被停用: %+v", m)
	}
	if rec := h.request(t, http.MethodPost, "/admin/models/deepseek/nope", "admin-token",
		map[string]any{"enabled": true}); rec.Code != http.StatusNotFound {
		t.Errorf("不存在的模型状态码 = %d，期望 404", rec.Code)
	}
}

func TestAdminPinScopes(t *testing.T) {
	h := newHarness(t)

	rec := h.request(t, http.MethodPut, "/admin/pin", "admin-token",
		map[string]any{"scope": "agent:openai-generic", "model": "deepseek/model-b"})
	if rec.Code != http.StatusOK {
		t.Fatalf("pin set 状态码 = %d, body=%s", rec.Code, rec.Body.String())
	}
	cfg := h.store.Get()
	if cfg.Agents.Profiles[0].Pin != "deepseek/model-b" {
		t.Errorf("Agent pin 未生效: %+v", cfg.Agents.Profiles[0])
	}

	rec = h.request(t, http.MethodPut, "/admin/pin", "admin-token",
		map[string]any{"scope": "global", "model": "deepseek/model-a"})
	if rec.Code != http.StatusOK {
		t.Fatalf("global pin 状态码 = %d", rec.Code)
	}
	if cfg := h.store.Get(); cfg.Routing.Pin.Model != "deepseek/model-a" {
		t.Errorf("全局 pin 未生效: %q", cfg.Routing.Pin.Model)
	}

	rec = h.request(t, http.MethodGet, "/admin/pin", "admin-token", nil)
	var pins map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &pins)
	if pins["global"] != "deepseek/model-a" {
		t.Errorf("pin 列表 global = %v", pins["global"])
	}

	// 不存在的模型必须 400。
	rec = h.request(t, http.MethodPut, "/admin/pin", "admin-token",
		map[string]any{"scope": "global", "model": "deepseek/nope"})
	if rec.Code != http.StatusBadRequest {
		t.Errorf("非法 pin 状态码 = %d，期望 400", rec.Code)
	}

	rec = h.request(t, http.MethodDelete, "/admin/pin?scope=global", "admin-token", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("pin delete 状态码 = %d", rec.Code)
	}
	if cfg := h.store.Get(); cfg.Routing.Pin.Model != "" {
		t.Errorf("取消 pin 后仍为 %q", cfg.Routing.Pin.Model)
	}
}

func TestAdminDecisionsTail(t *testing.T) {
	h := newHarness(t)
	lines := `{"agent":"codex","request_id":"r1","status":"ok","decision":{"model":"model-a"}}
{"agent":"claude-code","request_id":"r2","status":"ok","decision":{"model":"model-b"}}
{"agent":"codex","request_id":"r3","status":"error","decision":{"model":"model-a"}}
`
	if err := os.WriteFile(h.decisionLog, []byte(lines), 0o644); err != nil {
		t.Fatal(err)
	}

	rec := h.request(t, http.MethodGet, "/admin/decisions?tail=2&agent=codex", "admin-token", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d", rec.Code)
	}
	var resp struct {
		Decisions []map[string]any `json:"decisions"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if len(resp.Decisions) != 2 {
		t.Fatalf("返回 %d 条，期望 2", len(resp.Decisions))
	}
	if resp.Decisions[0]["request_id"] != "r1" || resp.Decisions[1]["request_id"] != "r3" {
		t.Errorf("返回顺序/过滤错误（应按时间正序）: %+v", resp.Decisions)
	}
}

func TestAdminQuotaStatusAndManualSet(t *testing.T) {
	h := newHarness(t)

	rec := h.request(t, http.MethodGet, "/admin/quota", "admin-token", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d", rec.Code)
	}
	var q struct {
		Available bool   `json:"available"`
		Mode      string `json:"mode"`
		Plans     []struct {
			Plan string `json:"plan"`
		} `json:"plans"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &q); err != nil {
		t.Fatal(err)
	}
	if !q.Available || q.Mode != "memory" || len(q.Plans) != 1 || q.Plans[0].Plan != "plan" {
		t.Fatalf("额度状态错误: %+v", q)
	}

	rec = h.request(t, http.MethodPut, "/admin/quota", "admin-token",
		map[string]any{"pct_remaining": 42})
	if rec.Code != http.StatusOK {
		t.Fatalf("手动校准状态码 = %d, body=%s", rec.Code, rec.Body.String())
	}
	rec = h.request(t, http.MethodGet, "/admin/quota", "admin-token", nil)
	var after struct {
		Plans []struct {
			Snapshot *struct {
				PctRemaining float64 `json:"pct_remaining"`
			} `json:"snapshot"`
		} `json:"plans"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &after)
	if len(after.Plans) != 1 || after.Plans[0].Snapshot == nil || after.Plans[0].Snapshot.PctRemaining != 42 {
		t.Errorf("手动校准未生效: %+v", after)
	}

	rec = h.request(t, http.MethodPost, "/admin/quota/cooldown/clear", "admin-token", map[string]any{})
	if rec.Code != http.StatusOK {
		t.Errorf("冷却清除状态码 = %d", rec.Code)
	}
}

func TestAdminConfigSetBaseAndDiff(t *testing.T) {
	h := newHarness(t)

	// overrides 与基线的差异应出现在 diff 中。
	rec := h.request(t, http.MethodPut, "/admin/config", "admin-token",
		map[string]any{"path": "routing.alpha", "value": 0.77})
	if rec.Code != http.StatusOK {
		t.Fatalf("override 状态码 = %d", rec.Code)
	}
	rec = h.request(t, http.MethodGet, "/admin/config/diff", "admin-token", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("diff 状态码 = %d", rec.Code)
	}
	var diff struct {
		Changes []struct {
			Path string `json:"path"`
		} `json:"changes"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &diff)
	found := false
	for _, ch := range diff.Changes {
		if ch.Path == "routing.alpha" {
			found = true
		}
	}
	if !found {
		t.Errorf("diff 未包含 routing.alpha: %+v", diff.Changes)
	}

	// 基线原地修改（保留注释）并热加载。
	rec = h.request(t, http.MethodPut, "/admin/config", "admin-token",
		map[string]any{"path": "routing.min_quality.c1", "value": 0.71, "persist": "base"})
	if rec.Code != http.StatusOK {
		t.Fatalf("persist base 状态码 = %d, body=%s", rec.Code, rec.Body.String())
	}
	if got := h.store.Get().Routing.MinQuality.C1; got != 0.71 {
		t.Errorf("基线修改后 min_quality.c1 = %v", got)
	}
	baseData, _ := os.ReadFile(h.basePath)
	if !strings.Contains(string(baseData), "c1: 0.71") {
		t.Errorf("基线文件未更新: %s", baseData)
	}

	// 非法基线修改必须回滚。
	rec = h.request(t, http.MethodPut, "/admin/config", "admin-token",
		map[string]any{"path": "routing.mode", "value": "cheapest", "persist": "base"})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("非法基线状态码 = %d，期望 400", rec.Code)
	}
	if got := h.store.Get().Routing.Mode; got != "strong_only" {
		t.Errorf("非法修改后路由模式 = %q", got)
	}
	baseData, _ = os.ReadFile(h.basePath)
	if strings.Contains(string(baseData), "cheapest") {
		t.Errorf("非法修改未回滚: %s", baseData)
	}
}

func TestAdminAuditOnSuccess(t *testing.T) {
	h := newHarness(t)
	h.request(t, http.MethodPut, "/admin/config", "admin-token",
		map[string]any{"path": "routing.alpha", "value": 0.5})
	data, err := os.ReadFile(h.auditPath)
	if err != nil || !strings.Contains(string(data), "config set") {
		t.Errorf("成功变更应写审计日志: err=%v data=%s", err, data)
	}
}

func TestUsagePeriod(t *testing.T) {
	h := newHarness(t)
	now := time.Now()
	records := []telemetry.DecisionRecord{
		{
			TS: now, RequestID: "period-today", Client: "claude-code", Agent: "claude-code",
			Protocol: "messages", Status: "ok",
			InputTokens: 100, OutputTokens: 20, CacheRead: 10, TotalTokens: 120,
			Cost: 0.001, TTFTMs: 100, DurationMs: 800,
			Decision: router.Decision{Model: "model-a", Provider: "deepseek", Tier: "strong"},
		},
		{
			TS: now.AddDate(0, 0, -6), RequestID: "period-6d-ago", Client: "codex", Agent: "codex",
			Protocol: "responses", Status: "error",
			InputTokens: 50, OutputTokens: 0, TotalTokens: 50,
			Cost: 0.0005, DurationMs: 300,
			Decision: router.Decision{Model: "model-b", Provider: "deepseek", Tier: "strong"},
		},
	}
	for _, rec := range records {
		h.usage.Record(rec)
	}
	if !h.usage.WaitIdle(5 * time.Second) {
		t.Fatalf("用量写入未完成，dropped=%d", h.usage.Dropped())
	}

	type periodResp struct {
		Available bool              `json:"available"`
		Since     time.Time         `json:"since"`
		Period    string            `json:"period"`
		GroupBy   string            `json:"group_by"`
		Rows      []usage.PeriodRow `json:"rows"`
		Total     usage.SummaryRow  `json:"total"`
	}
	get := func(path string) periodResp {
		t.Helper()
		rec := h.request(t, http.MethodGet, path, "admin-token", nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s 状态码 = %d: %s", path, rec.Code, rec.Body.String())
		}
		var out periodResp
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		return out
	}

	// 按天：两条记录落在两个不同的日子，周期倒序。
	day := get("/admin/usage/period?by=day&group_by=model")
	if !day.Available || day.Period != "day" || day.GroupBy != "model" {
		t.Fatalf("day = %+v", day)
	}
	if len(day.Rows) != 2 || day.Rows[0].Period != now.Format("2006-01-02") || day.Rows[1].Period != now.AddDate(0, 0, -6).Format("2006-01-02") {
		t.Errorf("按天结果 = %+v", day.Rows)
	}
	if day.Total.Calls != 2 || day.Total.OK != 1 || day.Total.Errors != 1 || day.Total.TotalTokens != 170 {
		t.Errorf("按天合计 = %+v", day.Total)
	}
	// 默认起点：含今天共 30 天，对齐到零点。
	wantSince := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location()).AddDate(0, 0, -29)
	if !day.Since.Equal(wantSince) {
		t.Errorf("按天默认起点 = %s，期望 %s", day.Since, wantSince)
	}

	// 按周：周期起点必须是周一。
	week := get("/admin/usage/period?by=week")
	if week.Period != "week" || len(week.Rows) == 0 || len(week.Rows) > 2 {
		t.Fatalf("week = %+v", week)
	}
	var weekCalls int64
	for _, row := range week.Rows {
		start, err := time.ParseInLocation("2006-01-02", row.Period, now.Location())
		if err != nil {
			t.Fatalf("周周期 %q 无法解析: %v", row.Period, err)
		}
		if start.Weekday() != time.Monday {
			t.Errorf("周周期 %s 不是周一", row.Period)
		}
		weekCalls += row.Calls
	}
	if weekCalls != 2 {
		t.Errorf("按周调用数 = %d", weekCalls)
	}

	// 按月：默认回看 12 个月，起点是 11 个月前的 1 号零点。
	month := get("/admin/usage/period?by=month")
	wantMonthSince := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, now.Location()).AddDate(0, -11, 0)
	if month.Period != "month" || !month.Since.Equal(wantMonthSince) {
		t.Errorf("按月 = period %s, since %s，期望起点 %s", month.Period, month.Since, wantMonthSince)
	}
	var monthCalls int64
	for _, row := range month.Rows {
		if _, err := time.ParseInLocation("2006-01", row.Period, now.Location()); err != nil {
			t.Errorf("月周期 %q 无法解析: %v", row.Period, err)
		}
		monthCalls += row.Calls
	}
	if monthCalls != 2 {
		t.Errorf("按月调用数 = %d", monthCalls)
	}

	// since 是绝对日期时对齐到所在周期的起点；起点之后的所有周期都会返回（没有 until 上界）。
	fixed := get("/admin/usage/period?by=month&since=2026-06-15")
	wantFixed := time.Date(2026, 6, 1, 0, 0, 0, 0, now.Location())
	if !fixed.Since.Equal(wantFixed) {
		t.Errorf("since=2026-06-15 的起点 = %s，期望 %s", fixed.Since, wantFixed)
	}
	if fixed.Total.Calls != 2 || len(fixed.Rows) != 2 || fixed.Rows[0].Period != now.Format("2006-01") {
		t.Errorf("since=2026-06-15 的结果 = %+v", fixed.Rows)
	}

	for _, bad := range []string{
		"/admin/usage/period?by=quarter",
		"/admin/usage/period?by=day&group_by=status",
		"/admin/usage/period?by=day&since=abc",
		"/admin/usage/period?by=day&since=2099-01-01",
		"/admin/usage/period?by=day&since=1990-01-01",
	} {
		if rec := h.request(t, http.MethodGet, bad, "admin-token", nil); rec.Code != http.StatusBadRequest {
			t.Errorf("%s 状态码 = %d，期望 400", bad, rec.Code)
		}
	}
}

// fakeDroppingUsage 只实现 Dropped；status 不调用 UsageQuerier 的查询方法。
type fakeDroppingUsage struct {
	UsageQuerier
	dropped int64
}

func (f fakeDroppingUsage) Dropped() int64 { return f.dropped }

// 用量明细被丢弃是「数据在悄悄变少」，必须在 status 里能看到，
// 否则看板上的数字只是变小，没人会发现少了记录。
func TestAdminStatusSurfacesUsageDropped(t *testing.T) {
	h := newHarness(t)
	srv, err := New(Deps{
		Config:    h.store,
		Version:   "test",
		Health:    health.New(),
		Usage:     fakeDroppingUsage{dropped: 7},
		Token:     "admin-token",
		AdminAddr: "127.0.0.1:10008",
		AuditPath: filepath.Join(t.TempDir(), "audit.jsonl"),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = srv.Close() })

	req := httptest.NewRequest(http.MethodGet, "/admin/status", nil)
	req.RemoteAddr = "127.0.0.1:34567"
	req.Header.Set("Authorization", "Bearer admin-token")
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d", rec.Code)
	}
	var st struct {
		UsageDropped int64 `json:"usage_dropped"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &st); err != nil {
		t.Fatal(err)
	}
	if st.UsageDropped != 7 {
		t.Errorf("usage_dropped = %d，期望 7", st.UsageDropped)
	}
}

// 停用模型 / 设 pin 写的是「补丁」（patches 段），只改指定的那一项，
// 配置文件里对同一数组的其它修改仍然生效。响应里要说明这一点。
func TestPatchNote(t *testing.T) {
	h := newHarness(t)

	rec := h.request(t, http.MethodPost, "/admin/models/deepseek/model-b", "admin-token",
		map[string]any{"enabled": false})
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d, body=%s", rec.Code, rec.Body.String())
	}
	var out struct {
		Note string `json:"note"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.Note, "patches.model_patches") {
		t.Errorf("停用模型应说明写入了补丁，实际: %q", out.Note)
	}

	rec = h.request(t, http.MethodPut, "/admin/pin", "admin-token",
		map[string]any{"scope": "client:generic", "model": "deepseek/model-b"})
	if rec.Code != http.StatusOK {
		t.Fatalf("pin 状态码 = %d, body=%s", rec.Code, rec.Body.String())
	}
	out.Note = ""
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.Note, "patches.key_patches") {
		t.Errorf("给虚拟 Key 设 pin 应说明写入了补丁，实际: %q", out.Note)
	}
}

// config diff 要标出哪些差异来自 overrides 文件。
func TestConfigDiffMarksOverridden(t *testing.T) {
	h := newHarness(t)

	// 先用 CLI 那条路径把整个 models 数组写进 overrides。
	rec := h.request(t, http.MethodPost, "/admin/models/deepseek/model-b", "admin-token",
		map[string]any{"enabled": false})
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d", rec.Code)
	}

	rec = h.request(t, http.MethodGet, "/admin/config/diff", "admin-token", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("diff 状态码 = %d", rec.Code)
	}
	var resp struct {
		Changes []struct {
			Path       string `json:"path"`
			Overridden bool   `json:"overridden"`
		} `json:"changes"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, c := range resp.Changes {
		if c.Path == "models" {
			found = true
			if !c.Overridden {
				t.Errorf("models 的差异应标记为被 overrides 覆盖")
			}
		}
	}
	if !found {
		t.Errorf("diff 里没有 models 的差异: %+v", resp.Changes)
	}
}
