package quota

import (
	"context"
	"testing"
	"time"

	"github.com/myhfw003/large-model-routing-gateway/internal/config"
)

func testStore() *config.Store {
	cfg := &config.Config{
		Plans: map[string]config.PlanConfig{
			"plan": {
				Sync: config.SyncConfig{
					Enabled: true, URL: "https://example.invalid/remains", KeyEnv: "MM_KEY",
					Interval:   config.Duration(30 * time.Second),
					StaleAfter: config.Duration(2 * time.Minute),
				},
				Window: config.WindowConfig{
					Name: "general_5h", APIModelName: "general",
					SafetyPct: 3, StaleSafetyPct: 10, HardStopAfter: config.Duration(10 * time.Minute),
				},
				Consumption: map[string]float64{"m1": 1_000_000},
			},
		},
	}
	return config.NewStore(cfg)
}

func testManager(t *testing.T) (*Manager, *MemoryBackend) {
	t.Helper()
	backend := NewMemoryBackend()
	m := NewManager(testStore(), backend, "memory", func(string) string { return "key" }, nil)
	return m, backend
}

func seedSnapshot(t *testing.T, backend *MemoryBackend, pct float64, now time.Time) Snapshot {
	t.Helper()
	snap := Snapshot{
		PctRemaining: pct,
		WindowStart:  now.Truncate(5 * time.Hour),
		ResetAt:      now.Add(2 * time.Hour),
		SyncedAt:     now,
	}
	if err := backend.SetSnapshot(context.Background(), "plan", snap); err != nil {
		t.Fatal(err)
	}
	return snap
}

func testModel() config.ModelConfig {
	return config.ModelConfig{ID: "m1", Provider: "minimax", Plan: "plan"}
}

func TestParseRemains(t *testing.T) {
	now := time.Date(2026, 12, 7, 17, 0, 0, 0, time.UTC)
	plan := testStore().Get().Plans["plan"]
	body := []byte(`{
	  "model_remains": [
	    {"model_name": "video", "current_interval_remaining_percent": 99},
	    {"model_name": "general", "start_time": 1796626800000, "end_time": 1796644800000,
	     "remains_time": 11533694, "current_interval_remaining_percent": 34,
	     "weekly_start_time": 1796572800000, "weekly_end_time": 1797177600000,
	     "current_weekly_remaining_percent": 100}
	  ],
	  "base_resp": {"status_code": 0, "status_msg": "success"}
	}`)
	snap, err := ParseRemains(plan, body, now)
	if err != nil {
		t.Fatalf("ParseRemains() 报错: %v", err)
	}
	if snap.PctRemaining != 34 || !snap.SyncedAt.Equal(now) {
		t.Errorf("快照错误: %+v", snap)
	}
	if snap.WindowStart.UnixMilli() != 1796626800000 || snap.ResetAt.UnixMilli() != 1796644800000 {
		t.Errorf("窗口边界错误: %+v", snap)
	}
}

func TestParseRemainsRejects(t *testing.T) {
	plan := testStore().Get().Plans["plan"]
	for _, body := range []string{
		`{"base_resp":{"status_code":1,"status_msg":"no plan"}}`,
		`{"model_remains":[],"base_resp":{"status_code":0}}`,
		`{"model_remains":[{"model_name":"general"}],"base_resp":{"status_code":0}}`,
		`not-json`,
	} {
		if _, err := ParseRemains(plan, []byte(body), time.Now()); err == nil {
			t.Errorf("ParseRemains(%s) 应当报错", body)
		}
	}
}

func TestGateAndReserve(t *testing.T) {
	m, backend := testManager(t)
	now := time.Now()
	seedSnapshot(t, backend, 50, now)
	ctx := context.Background()

	// 1% 窗口 = 10k token；本次 10k 应放行。
	if ok, reason := m.Allowed(testModel(), 10_000, now); !ok {
		t.Fatalf("应放行: %s", reason)
	}

	// 预扣 30% 两次：50 - 3 安全余量只够一次。
	token1, reason, ok := m.Reserve(ctx, testModel(), 300_000, now)
	if !ok {
		t.Fatalf("首次预扣失败: %s", reason)
	}
	if _, reason, ok := m.Reserve(ctx, testModel(), 300_000, now); ok {
		t.Fatalf("第二次预扣应失败（在途不足），实际放行: %s", reason)
	}

	m.Release(ctx, "plan", token1)
	if _, _, ok := m.Reserve(ctx, testModel(), 300_000, now); !ok {
		t.Fatal("回滚后应能再次预扣")
	}
}

func TestSettleAndGate(t *testing.T) {
	m, backend := testManager(t)
	now := time.Now()
	seedSnapshot(t, backend, 50, now)
	ctx := context.Background()

	token, _, ok := m.Reserve(ctx, testModel(), 100_000, now)
	if !ok {
		t.Fatal("预扣失败")
	}
	m.Settle(ctx, "plan", "m1", token, 100_000) // 实际 10%

	inflight, err := backend.InflightPct(ctx, "plan", now)
	if err != nil || inflight < 9.99 || inflight > 10.01 {
		t.Errorf("结算后在途 = %v, err=%v，期望 10", inflight, err)
	}
	// 剩余 50 - 在途 10 - 安全 3 = 37，本次要 40% → 拒绝。
	if ok, reason := m.Allowed(testModel(), 400_000, now); ok {
		t.Fatalf("应拒绝，实际放行（%s）", reason)
	}
}

func TestStaleSnapshotAndCooldown(t *testing.T) {
	m, backend := testManager(t)
	now := time.Now()
	seedSnapshot(t, backend, 50, now)
	if ok, reason := m.Allowed(testModel(), 450_000, now); !ok {
		t.Fatalf("新鲜快照下 45%% 应放行（50-3）: %s", reason)
	}

	// 过期 5 分钟：安全余量提高到 10，50-10=40 < 45，拒绝。
	seedSnapshot(t, backend, 50, now.Add(-5*time.Minute))
	if ok, reason := m.Allowed(testModel(), 450_000, now); ok {
		t.Fatalf("过期快照下 45%% 应被拒绝: %s", reason)
	}

	seedSnapshot(t, backend, 50, now.Add(-11*time.Minute))
	if ok, reason := m.Allowed(testModel(), 1, now); ok || reason == "" {
		t.Fatal("超过 hard_stop_after 应拒绝订阅模型")
	}

	seedSnapshot(t, backend, 90, now)
	m.MarkExhausted(context.Background(), "plan", now)
	if ok, reason := m.Allowed(testModel(), 1_000, now); ok {
		t.Fatalf("冷却期内应拒绝: %s", reason)
	}
	if err := m.ClearCooldown(context.Background(), "plan"); err != nil {
		t.Fatal(err)
	}
	if ok, reason := m.Allowed(testModel(), 1_000, now); !ok {
		t.Fatalf("清除冷却后应放行: %s", reason)
	}
}

func TestOnlineCalibration(t *testing.T) {
	m, backend := testManager(t)
	now := time.Now()
	prev := seedSnapshot(t, backend, 50, now)
	m.ApplySnapshot(context.Background(), "plan", prev)

	token, _, ok := m.Reserve(context.Background(), testModel(), 100_000, now)
	if !ok {
		t.Fatal("预扣失败")
	}
	m.Settle(context.Background(), "plan", "m1", token, 50_000)

	next := Snapshot{
		PctRemaining: 40, WindowStart: prev.WindowStart,
		ResetAt: prev.ResetAt, SyncedAt: now.Add(time.Minute),
	}
	m.ApplySnapshot(context.Background(), "plan", next)

	got, ok, err := backend.GetConsumption(context.Background(), "plan", "m1")
	if err != nil || !ok {
		t.Fatalf("校准值未写入: ok=%v err=%v", ok, err)
	}
	// 5 万 token 对应 10 个百分点 → 观测窗口 50 万；EWMA 0.3*50万 + 0.7*100万 = 85 万。
	if got < 840_000 || got > 860_000 {
		t.Errorf("校准值 = %.0f，期望约 85 万", got)
	}
}

func TestUnavailableBackendDeniesSubscription(t *testing.T) {
	m := NewManager(testStore(), nil, "unavailable", nil, nil)
	if ok, reason := m.Allowed(testModel(), 100, time.Now()); ok || reason == "" {
		t.Fatal("后端不可用时应拒绝订阅模型")
	}
}

func TestManualSetAndStatus(t *testing.T) {
	m, backend := testManager(t)
	now := time.Now()
	seedSnapshot(t, backend, 50, now)

	if err := m.ManualSet(context.Background(), "plan", 72, now); err != nil {
		t.Fatal(err)
	}
	snap, _, _ := backend.GetSnapshot(context.Background(), "plan")
	if snap.PctRemaining != 72 {
		t.Errorf("手动校准后百分比 = %v", snap.PctRemaining)
	}

	statuses := m.Statuses(context.Background())
	if len(statuses) != 1 || statuses[0].Plan != "plan" || statuses[0].Snapshot == nil {
		t.Fatalf("状态汇总错误: %+v", statuses)
	}
	if statuses[0].Consumption["m1"] != 1_000_000 {
		t.Errorf("状态中校准值错误: %+v", statuses[0].Consumption)
	}
}
