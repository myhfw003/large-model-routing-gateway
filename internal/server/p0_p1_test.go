package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/myhfw003/large-model-routing-gateway/internal/config"
	"github.com/myhfw003/large-model-routing-gateway/internal/health"
	"github.com/myhfw003/large-model-routing-gateway/internal/identity"
	"github.com/myhfw003/large-model-routing-gateway/internal/provider"
	"github.com/myhfw003/large-model-routing-gateway/internal/quota"
	"github.com/myhfw003/large-model-routing-gateway/internal/telemetry"
)

func TestAuthFailureRateLimit(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer up.Close()
	cfg := testConfig(up.URL)
	cfg.Server.AuthFailLimit = 2
	cfg.Server.AuthFailWindow = config.Duration(time.Minute)
	srv, _, _ := newServer(t, cfg)
	h := srv.Handler()

	for i := 0; i < 2; i++ {
		rec := postChat(t, h, basicBody, "sk-wrong", nil)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("第 %d 次错误 Key 状态码 = %d，期望 401", i+1, rec.Code)
		}
	}
	rec := postChat(t, h, basicBody, "sk-wrong", nil)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("超过失败限额后状态码 = %d，期望 429", rec.Code)
	}
	if rec.Header().Get("Retry-After") == "" {
		t.Error("429 响应应带 Retry-After")
	}
	// 限流期间即使带正确 Key 也被挡住，且不触达业务。
	rec = postChat(t, h, basicBody, "sk-test", nil)
	if rec.Code != http.StatusTooManyRequests {
		t.Errorf("限流窗口内正确 Key 也应被挡，状态码 = %d", rec.Code)
	}
}

func TestReadinessChecksQuotaSnapshots(t *testing.T) {
	cfg := testConfig("http://127.0.0.1:1")
	cfg.Plans = map[string]config.PlanConfig{
		"demo": {
			Sync: config.SyncConfig{Enabled: true, Interval: config.Duration(time.Minute), StaleAfter: config.Duration(time.Minute)},
		},
	}
	store := config.NewStore(cfg)
	backend := quota.NewMemoryBackend()
	qm := quota.NewManager(store, backend, "memory", func(string) string { return "k" }, nil)
	env := envFor(map[string]string{"GW_KEY": "sk-test", "DS_KEY": "upstream-key"})
	kr, _, err := identity.NewKeyRing(cfg, env)
	if err != nil {
		t.Fatal(err)
	}
	reg, _ := provider.NewRegistry(cfg, env)
	logger, err := telemetry.NewDecisionLogger(t.TempDir() + "/d.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	defer logger.Close()
	srv, err := New(Deps{
		Config: store, Keys: kr, Providers: reg, Health: health.New(),
		Decisions: logger, Quota: qm,
	})
	if err != nil {
		t.Fatal(err)
	}
	get := func() (int, map[string]any) {
		req := httptest.NewRequest(http.MethodGet, "/readyz", nil)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		var body map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &body)
		return rec.Code, body
	}
	if code, body := get(); code != http.StatusServiceUnavailable {
		t.Fatalf("无快照时 /readyz = %d，期望 503；body=%v", code, body)
	}
	if err := backend.SetSnapshot(t.Context(), "demo", quota.Snapshot{
		PctRemaining: 80, SyncedAt: time.Now(), ResetAt: time.Now().Add(time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
	if code, body := get(); code != http.StatusOK || body["status"] != "ready" {
		t.Fatalf("快照新鲜时 /readyz = %d body=%v", code, body)
	}
}

func TestQuotaLowAlertWebhook(t *testing.T) {
	got := make(chan map[string]any, 1)
	hook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var ev map[string]any
		_ = json.NewDecoder(r.Body).Decode(&ev)
		select {
		case got <- ev:
		default:
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer hook.Close()

	cfg := testConfig("http://127.0.0.1:1")
	cfg.Plans = map[string]config.PlanConfig{
		"demo": {Sync: config.SyncConfig{Enabled: true, Interval: config.Duration(time.Minute), StaleAfter: config.Duration(time.Minute)}},
	}
	cfg.Alerts = config.AlertsConfig{WebhookURL: hook.URL, MinInterval: config.Duration(time.Minute), QuotaLowPct: 20, Timeout: config.Duration(time.Second)}
	store := config.NewStore(cfg)
	backend := quota.NewMemoryBackend()
	qm := quota.NewManager(store, backend, "memory", func(string) string { return "k" }, nil)
	if err := backend.SetSnapshot(context.Background(), "demo", quota.Snapshot{
		PctRemaining: 5, SyncedAt: time.Now(), ResetAt: time.Now().Add(time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
	env := envFor(map[string]string{"GW_KEY": "sk-test", "DS_KEY": "upstream-key"})
	kr, _, err := identity.NewKeyRing(cfg, env)
	if err != nil {
		t.Fatal(err)
	}
	reg, _ := provider.NewRegistry(cfg, env)
	logger, err := telemetry.NewDecisionLogger(t.TempDir() + "/d.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	defer logger.Close()
	srv, err := New(Deps{
		Config: store, Keys: kr, Providers: reg, Health: health.New(),
		Decisions: logger, Quota: qm,
	})
	if err != nil {
		t.Fatal(err)
	}
	srv.checkQuotaAlerts(context.Background())
	srv.WaitAlerts(time.Second)
	select {
	case ev := <-got:
		if ev["event"] != "quota_low" || ev["plan"] != "demo" {
			t.Errorf("告警内容不对: %v", ev)
		}
		if ev["text"] == "" || ev["message"] == "" {
			t.Errorf("告警缺少可读文案: %v", ev)
		}
	default:
		t.Fatal("未收到低额度告警")
	}
}
