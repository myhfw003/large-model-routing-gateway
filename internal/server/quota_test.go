package server

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/myhfw003/large-model-routing-gateway/internal/config"
	"github.com/myhfw003/large-model-routing-gateway/internal/quota"
)

func quotaConfig(upstreamURL string) *config.Config {
	cfg := testConfig(upstreamURL)
	cfg.Plans = map[string]config.PlanConfig{
		"plan": {
			Sync: config.SyncConfig{
				Enabled: true, URL: "https://example.invalid/remains", KeyEnv: "MM_KEY",
				Interval: config.Duration(30 * time.Second), StaleAfter: config.Duration(2 * time.Minute),
			},
			Window: config.WindowConfig{
				Name: "general_5h", APIModelName: "general", SafetyPct: 3,
				StaleSafetyPct: 10, HardStopAfter: config.Duration(10 * time.Minute),
			},
			Consumption: map[string]float64{"model-a": 1_000_000},
		},
	}
	cfg.Models[0].Plan = "plan"
	return cfg
}

func quotaManager(t *testing.T, cfg *config.Config, pct float64) (*quota.Manager, *quota.MemoryBackend) {
	t.Helper()
	store := config.NewStore(cfg)
	backend := quota.NewMemoryBackend()
	now := time.Now()
	if err := backend.SetSnapshot(context.Background(), "plan", quota.Snapshot{
		PctRemaining: pct, WindowStart: now.Add(-time.Hour),
		ResetAt: now.Add(2 * time.Hour), SyncedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	m := quota.NewManager(store, backend, "memory", func(string) string { return "k" }, nil)
	return m, backend
}

func upstreamUsageBody(content string, input, output, cached int) string {
	return fmt.Sprintf(`{"choices":[{"message":{"role":"assistant","content":%q},"finish_reason":"stop"}],
	  "usage":{"prompt_tokens":%d,"completion_tokens":%d,"total_tokens":%d,"prompt_cache_hit_tokens":%d}}`,
		content, input, output, input+output, cached)
}

func TestQuotaReserveSettleOnSuccess(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, upstreamUsageBody("OK", 100, 20, 0))
	}))
	defer up.Close()

	cfg := quotaConfig(up.URL)
	qm, backend := quotaManager(t, cfg, 50)
	srv, _, _ := newServer(t, cfg)
	srv.quota = qm

	rec := postChat(t, srv.Handler(), basicBody, "sk-test", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d, body=%s", rec.Code, rec.Body.String())
	}
	decision := decodeDecisionHeader(t, rec)
	if decision["model"] != "model-a" {
		t.Errorf("应选择订阅模型 model-a，实际 %v", decision["model"])
	}
	inflight, err := backend.InflightPct(context.Background(), "plan", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	// 结算后释放在途占用：消耗由官方余量快照反映，本地不再重复计入。
	if inflight != 0 {
		t.Errorf("结算后在途 = %v，期望 0", inflight)
	}
}

func TestQuotaGateFallsBackToPayg(t *testing.T) {
	var models []string
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Model string `json:"model"`
		}
		json.NewDecoder(r.Body).Decode(&in)
		models = append(models, in.Model)
		io.WriteString(w, upstreamUsageBody("OK", 10, 2, 0))
	}))
	defer up.Close()

	cfg := quotaConfig(up.URL)
	qm, _ := quotaManager(t, cfg, 1) // 剩余 1%，低于安全余量 3%
	srv, _, _ := newServer(t, cfg)
	srv.quota = qm

	rec := postChat(t, srv.Handler(), basicBody, "sk-test", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d, body=%s", rec.Code, rec.Body.String())
	}
	if len(models) == 0 || models[0] != "model-b" {
		t.Errorf("额度闸门应过滤 model-a，上游调用 = %v", models)
	}
	decision := decodeDecisionHeader(t, rec)
	if decision["model"] != "model-b" {
		t.Errorf("决策模型 = %v，期望 model-b", decision["model"])
	}
}

func TestQuotaExhaustedMarksCooldown(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Model string `json:"model"`
		}
		json.NewDecoder(r.Body).Decode(&in)
		if in.Model == "model-a" {
			w.WriteHeader(http.StatusTooManyRequests)
			io.WriteString(w, `{"error":{"code":"insufficient_quota","message":"no quota"}}`)
			return
		}
		io.WriteString(w, upstreamUsageBody("OK", 10, 2, 0))
	}))
	defer up.Close()

	cfg := quotaConfig(up.URL)
	qm, backend := quotaManager(t, cfg, 50)
	srv, _, _ := newServer(t, cfg)
	srv.quota = qm

	rec := postChat(t, srv.Handler(), basicBody, "sk-test", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("兜底后状态码 = %d, body=%s", rec.Code, rec.Body.String())
	}
	until, ok, err := backend.GetCooldown(context.Background(), "plan")
	if err != nil || !ok {
		t.Fatalf("额度耗尽应标记冷却: ok=%v err=%v", ok, err)
	}
	if !until.After(time.Now()) {
		t.Errorf("冷却时间 = %v，应晚于当前", until)
	}
}

func decodeDecisionHeader(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	raw := rec.Header().Get("X-GW-Decision")
	if raw == "" {
		t.Fatal("缺少 X-GW-Decision")
	}
	data, err := base64.StdEncoding.DecodeString(raw)
	if err != nil {
		t.Fatal(err)
	}
	var decision map[string]any
	if err := json.Unmarshal(data, &decision); err != nil {
		t.Fatal(err)
	}
	return decision
}

// ctxCheckingBackend 记录 Release/Settle 收到 ctx 时是否已被取消。
// Redis 后端在 ctx 取消后会直接失败，模拟它的行为。
type ctxCheckingBackend struct {
	quota.Backend
	mu            sync.Mutex
	releaseCtxErr error
}

func (b *ctxCheckingBackend) Release(ctx context.Context, plan, token string) error {
	b.mu.Lock()
	b.releaseCtxErr = ctx.Err()
	b.mu.Unlock()
	return b.Backend.Release(ctx, plan, token)
}

// 客户端断开后回滚预扣仍要能执行：请求 ctx 此时已取消，
// 拿它去发 Redis 命令会立刻失败，在途预扣要挂到 TTL 到期（10 分钟），
// 额度闸门因此被虚高的在途额度压死。
func TestQuotaReleaseSurvivesCanceledContext(t *testing.T) {
	cfg := quotaConfig("http://127.0.0.1:1")
	store := config.NewStore(cfg)
	backend := &ctxCheckingBackend{Backend: quota.NewMemoryBackend()}
	qm := quota.NewManager(store, backend, "memory", func(string) string { return "k" }, nil)
	srv, _, _ := newServer(t, cfg)
	srv.quota = qm

	ctx, cancel := context.WithCancel(context.Background())
	cancel() // 模拟客户端断开 / 首包超时

	srv.releaseReservation(ctx, &reservation{token: "tok", plan: "plan", model: "model-a"})

	backend.mu.Lock()
	err := backend.releaseCtxErr
	backend.mu.Unlock()
	if err != nil {
		t.Fatalf("回滚时 ctx 已被取消（%v）：在途预扣会挂到 TTL 到期", err)
	}
}
