package quota

import (
	"context"
	"io"
	"net/http"
	"strings"
	"sync"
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
	if !snap.WeeklyAvailable || snap.WeeklyPct != 100 {
		t.Errorf("周限额应可用且 100%%，实际 available=%v pct=%.0f", snap.WeeklyAvailable, snap.WeeklyPct)
	}
	if snap.WeeklyResetAt.UnixMilli() != 1797177600000 {
		t.Errorf("周限额重置时间错误: %v", snap.WeeklyResetAt)
	}
	if snap.MonthlyAvailable {
		t.Error("MiniMax remains 没有月限额，不应标记月限额可用")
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
	m.Settle(ctx, "plan", "m1", token, 100_000) // 实际消耗 10%

	// 结算后释放在途占用：官方快照会把这 10% 算进剩余百分比，
	// 本地再留一份就会被重复扣减（2026-12-09 上午的误伤根因）。
	inflight, err := backend.InflightPct(ctx, "plan", now)
	if err != nil || inflight != 0 {
		t.Errorf("结算后在途 = %v, err=%v，期望 0", inflight, err)
	}
	// 剩余 50 - 在途 0 - 安全 3 = 47，本次要 40% → 放行。
	if ok, reason := m.Allowed(testModel(), 400_000, now); !ok {
		t.Fatalf("结算后不应被已结算消耗挡住: %s", reason)
	}
}

// 回归用例：结算后的消耗不得在在途里重复扣减。
//
// 场景取自 2026-12-09 上午的真实故障：官方剩余 26%，本地在途 23%（近 10 分钟
// 已结算消耗），闸门把可用额度算成 3%，订阅模型被大面积误拒。
func TestSettleDoesNotDoubleCount(t *testing.T) {
	m, backend := testManager(t)
	now := time.Now()
	seedSnapshot(t, backend, 26, now)
	ctx := context.Background()

	// 连续 10 次请求，每次预扣 2.5%，结算后立即放行下一个。
	for i := 0; i < 10; i++ {
		token, _, ok := m.Reserve(ctx, testModel(), 25_000, now)
		if !ok {
			t.Fatalf("第 %d 次预扣被拒，额度本应充足", i+1)
		}
		m.Settle(ctx, "plan", "m1", token, 25_000)
	}
	inflight, err := backend.InflightPct(ctx, "plan", now)
	if err != nil {
		t.Fatal(err)
	}
	if inflight != 0 {
		t.Fatalf("10 次结算后在途 = %v，期望 0", inflight)
	}
	// 剩余 26 - 安全 3 = 23，本次要 20% → 应放行。
	if ok, reason := m.Allowed(testModel(), 200_000, now); !ok {
		t.Fatalf("可用额度被已结算消耗误伤: %s", reason)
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

// TestOnlineCalibrationUsesAccumulatedDrop 验证校准用的除数是累计跌幅。
//
// 官方百分比是整数，跌幅往往一次不到 1 个点。待结算 token 跨多个周期累计，
// 除数也必须用同一区间的累计跌幅：只用最后一个周期的跌幅会把窗口规模算大，
// 网关就会高估额度、多放行，最后撞上上游的额度耗尽。
func TestOnlineCalibrationUsesAccumulatedDrop(t *testing.T) {
	m, backend := testManager(t)
	now := time.Now()
	prev := seedSnapshot(t, backend, 50, now)
	m.ApplySnapshot(context.Background(), "plan", prev)

	// 第一次：结算 5 万 token，官方掉 0.6 个点，不够取样阈值。
	token, _, ok := m.Reserve(context.Background(), testModel(), 100_000, now)
	if !ok {
		t.Fatal("预扣失败")
	}
	m.Settle(context.Background(), "plan", "m1", token, 50_000)
	m.ApplySnapshot(context.Background(), "plan", Snapshot{
		PctRemaining: 49.4, WindowStart: prev.WindowStart,
		ResetAt: prev.ResetAt, SyncedAt: now.Add(time.Minute),
	})
	if _, ok, _ := backend.GetConsumption(context.Background(), "plan", "m1"); ok {
		t.Fatal("累计跌幅不足 1 个点时不应取样")
	}

	// 第二次：再结算 5 万 token，累计跌幅 1.2 个点。
	token2, _, ok := m.Reserve(context.Background(), testModel(), 100_000, now.Add(time.Minute))
	if !ok {
		t.Fatal("预扣失败")
	}
	m.Settle(context.Background(), "plan", "m1", token2, 50_000)
	m.ApplySnapshot(context.Background(), "plan", Snapshot{
		PctRemaining: 48.8, WindowStart: prev.WindowStart,
		ResetAt: prev.ResetAt, SyncedAt: now.Add(2 * time.Minute),
	})

	got, ok, err := backend.GetConsumption(context.Background(), "plan", "m1")
	if err != nil || !ok {
		t.Fatalf("校准值未写入: ok=%v err=%v", ok, err)
	}
	// 10 万 token 对应累计 1.2 个点 → 观测窗口 833 万；EWMA 0.3*833万 + 0.7*100万 = 320 万。
	if got < 3_100_000 || got > 3_300_000 {
		t.Errorf("校准值 = %.0f，期望约 320 万", got)
	}
}

// TestReserveHonorsCooldown 验证冷却期内不再预扣。
func TestReserveHonorsCooldown(t *testing.T) {
	m, backend := testManager(t)
	now := time.Now()
	seedSnapshot(t, backend, 50, now)
	m.MarkExhausted(context.Background(), "plan", now)
	if _, _, ok := m.Reserve(context.Background(), testModel(), 100, now); ok {
		t.Fatal("冷却期内不应预扣成功")
	}
}

// TestMarkThrottledShortCooldown 验证短冷却不会把整个窗口封到重置。
func TestMarkThrottledShortCooldown(t *testing.T) {
	m, backend := testManager(t)
	now := time.Now()
	seedSnapshot(t, backend, 50, now)
	m.MarkThrottled(context.Background(), "plan", now, 30*time.Second)
	until, ok, err := backend.GetCooldown(context.Background(), "plan")
	if err != nil || !ok {
		t.Fatalf("短冷却应写入: ok=%v err=%v", ok, err)
	}
	if until.After(now.Add(time.Minute)) {
		t.Errorf("冷却时间 = %v，应在 1 分钟内", until)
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

// countingDoer 记录被请求的次数与最近一次请求的 URL。
type countingDoer struct {
	mu    sync.Mutex
	calls int
	urls  []string
}

func (d *countingDoer) Do(req *http.Request) (*http.Response, error) {
	d.mu.Lock()
	d.calls++
	d.urls = append(d.urls, req.URL.String())
	d.mu.Unlock()
	body := `{"model_remains":[{"model_name":"general","remain_percentage":50,"start_time":0,"end_time":1}]}`
	return &http.Response{
		StatusCode: 200,
		Body:       io.NopCloser(strings.NewReader(body)),
		Header:     http.Header{},
	}, nil
}

func (d *countingDoer) count() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.calls
}

// 热加载后新增的套餐必须开始同步：之前的实现只在启动时按当时的 Plans 起循环，
// 新加的套餐永远不同步，额度闸门拿不到余量快照会直接拒绝该套餐的模型。
func TestRunSyncRestartsOnConfigChange(t *testing.T) {
	cfg := &config.Config{Plans: map[string]config.PlanConfig{
		"p1": {Sync: config.SyncConfig{Enabled: true, URL: "https://example.invalid/p1", KeyEnv: "K", Interval: config.Duration(time.Hour)}},
	}}
	store := config.NewStore(cfg)
	doer := &countingDoer{}
	m := NewManager(store, NewMemoryBackend(), "memory", func(string) string { return "k" }, doer)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	m.RunSync(ctx)
	waitFor(t, func() bool { return doer.count() >= 1 }, "首次同步未发生")

	// 热加载：新增一个套餐。
	next := &config.Config{Plans: map[string]config.PlanConfig{
		"p1": cfg.Plans["p1"],
		"p2": {Sync: config.SyncConfig{Enabled: true, URL: "https://example.invalid/p2", KeyEnv: "K", Interval: config.Duration(time.Hour)}},
	}}
	store.Set(next)
	m.RunSync(ctx)

	waitFor(t, func() bool { return doer.count() >= 2 }, "新增套餐的同步未发生")

	doer.mu.Lock()
	urls := append([]string(nil), doer.urls...)
	doer.mu.Unlock()
	found := false
	for _, u := range urls {
		if strings.Contains(u, "/p2") {
			found = true
		}
	}
	if !found {
		t.Errorf("新增套餐没有被同步，请求过的 URL: %v", urls)
	}
}

func waitFor(t *testing.T, cond func() bool, msg string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal(msg)
}

// 官方把额度重置/补回后，按「额度耗尽」设的冷却应自动解除，不能一直封到窗口结束。
// 2026-12-28：手动重置 MiniMax 额度后看板 100%，网关却仍报「额度冷却至 15:00」。
func TestApplySnapshotClearsCooldownOnRecovery(t *testing.T) {
	m, backend := testManager(t)
	now := time.Now()
	prev := seedSnapshot(t, backend, 3, now)
	m.ApplySnapshot(context.Background(), "plan", prev)
	m.MarkExhausted(context.Background(), "plan", now)
	if ok, _ := m.Allowed(testModel(), 100, now); ok {
		t.Fatal("冷却期内应拒绝")
	}

	// 官方重置额度：剩余从 3% 回到 100%，同一窗口。
	next := Snapshot{
		PctRemaining: 100, WindowStart: prev.WindowStart,
		ResetAt: prev.ResetAt, SyncedAt: now.Add(30 * time.Second),
	}
	m.ApplySnapshot(context.Background(), "plan", next)
	if ok, reason := m.Allowed(testModel(), 100, now.Add(30*time.Second)); !ok {
		t.Fatalf("额度恢复后应解除冷却并放行: %s", reason)
	}
}

// 正常消耗（剩余比例下降）不能清掉冷却。
func TestApplySnapshotKeepsCooldownWhileDraining(t *testing.T) {
	m, backend := testManager(t)
	now := time.Now()
	prev := seedSnapshot(t, backend, 3, now)
	m.ApplySnapshot(context.Background(), "plan", prev)
	m.MarkExhausted(context.Background(), "plan", now)

	next := Snapshot{
		PctRemaining: 2, WindowStart: prev.WindowStart,
		ResetAt: prev.ResetAt, SyncedAt: now.Add(30 * time.Second),
	}
	m.ApplySnapshot(context.Background(), "plan", next)
	if ok, _ := m.Allowed(testModel(), 100, now.Add(30*time.Second)); ok {
		t.Fatal("冷却期内且额度未恢复，不应放行")
	}
}

// 同一窗口内剩余下降时记录消耗速度（百分点/小时），供耗尽预测用。
func TestApplySnapshotRecordsBurnRate(t *testing.T) {
	m, backend := testManager(t)
	now := time.Now()
	first := Snapshot{PctRemaining: 80, WindowStart: now.Add(-time.Minute), ResetAt: now.Add(4 * time.Hour), SyncedAt: now}
	m.ApplySnapshot(context.Background(), "plan", first)
	second := Snapshot{PctRemaining: 70, WindowStart: first.WindowStart, ResetAt: first.ResetAt, SyncedAt: now.Add(30 * time.Minute)}
	m.ApplySnapshot(context.Background(), "plan", second)
	st := m.Statuses(context.Background())
	if len(st) == 0 || st[0].BurnPctPerHour < 19 || st[0].BurnPctPerHour > 21 {
		t.Fatalf("30 分钟掉 10%% 应约 20%%/小时，实际 %+v", st)
	}
	_ = backend
}

// OpenCode Go 的用量接口：percent 是「已用」，换算成剩余；rolling 是 5 小时窗口。
func TestParseOpenCodeUsage(t *testing.T) {
	now := time.Date(2026, 12, 28, 20, 0, 0, 0, time.UTC)
	plan := config.PlanConfig{Sync: config.SyncConfig{Format: "opencode_usage"}}
	body := []byte(`{"usage":{
		"rolling":{"status":"ok","percent":30,"resetsAt":"2026-12-28T23:30:00.000Z"},
		"weekly":{"status":"ok","percent":100,"resetsAt":"2027-01-04T00:00:00.000Z"},
		"monthly":{"status":"ok","percent":50,"resetsAt":"2027-01-15T00:00:00.000Z"}}}`)
	snap, err := ParseSnapshot(plan, body, now)
	if err != nil {
		t.Fatalf("解析失败: %v", err)
	}
	if snap.PctRemaining != 70 || snap.WeeklyPct != 0 {
		t.Errorf("剩余应为 70/0，实际 %.0f/%.0f", snap.PctRemaining, snap.WeeklyPct)
	}
	if snap.IntervalStatus != 1 {
		t.Errorf("rolling 状态应为 ok(1)，实际 %d", snap.IntervalStatus)
	}
	if !snap.ResetAt.Equal(time.Date(2026, 12, 28, 23, 30, 0, 0, time.UTC)) {
		t.Errorf("ResetAt 解析错误: %v", snap.ResetAt)
	}
	if !snap.WindowStart.Equal(snap.ResetAt.Add(-5 * time.Hour)) {
		t.Errorf("WindowStart 应为重置前 5 小时: %v", snap.WindowStart)
	}
	if !snap.WeeklyAvailable || snap.WeeklyPct != 0 || snap.WeeklyStatus != 1 {
		t.Errorf("周限额应可用且剩余 0%%，实际 available=%v pct=%.0f status=%d",
			snap.WeeklyAvailable, snap.WeeklyPct, snap.WeeklyStatus)
	}
	if !snap.WeeklyResetAt.Equal(time.Date(2027, 1, 4, 0, 0, 0, 0, time.UTC)) {
		t.Errorf("WeeklyResetAt 解析错误: %v", snap.WeeklyResetAt)
	}
	if !snap.MonthlyAvailable || snap.MonthlyPct != 50 || snap.MonthlyStatus != 1 {
		t.Errorf("月限额应可用且剩余 50%%，实际 available=%v pct=%.0f status=%d",
			snap.MonthlyAvailable, snap.MonthlyPct, snap.MonthlyStatus)
	}
	if !snap.MonthlyResetAt.Equal(time.Date(2027, 1, 15, 0, 0, 0, 0, time.UTC)) {
		t.Errorf("MonthlyResetAt 解析错误: %v", snap.MonthlyResetAt)
	}

	// 窗口还没开始（已用 0%）：resetsAt 是现在 + 5 小时，WindowStart 取 now。
	fresh := []byte(`{"usage":{
		"rolling":{"status":"ok","percent":0,"resetsAt":"2026-12-29T01:00:00.000Z"},
		"weekly":{"status":"rate-limited","percent":0,"resetsAt":"2027-01-04T00:00:00.000Z"}}}`)
	snap, err = ParseSnapshot(plan, fresh, now)
	if err != nil {
		t.Fatalf("解析失败: %v", err)
	}
	if snap.PctRemaining != 100 || !snap.WindowStart.Equal(now) {
		t.Errorf("未开始时剩余应 100 且 WindowStart=now，实际 %.0f/%v", snap.PctRemaining, snap.WindowStart)
	}
	if snap.WeeklyStatus != 2 {
		t.Errorf("rate-limited 应记状态 2，实际 %d", snap.WeeklyStatus)
	}
	if snap.MonthlyAvailable {
		t.Error("响应没有 monthly 时不应标记月限额可用")
	}
	if _, err := ParseSnapshot(plan, []byte(`{"usage":{}}`), now); err == nil {
		t.Error("缺 rolling 应报错")
	}
}

// 周/月窗口到限同样要让该套餐的模型被硬过滤掉（此前只看 5 小时窗口）。
func TestWeekMonthQuotaGate(t *testing.T) {
	m, backend := testManager(t)
	now := time.Now()
	base := Snapshot{
		PctRemaining:    80,
		WindowStart:     now.Add(-time.Hour),
		ResetAt:         now.Add(time.Hour),
		SyncedAt:        now,
		WeeklyAvailable: true, WeeklyPct: 60, WeeklyStatus: 1, WeeklyResetAt: now.Add(24 * time.Hour),
		MonthlyAvailable: true, MonthlyPct: 50, MonthlyStatus: 1, MonthlyResetAt: now.Add(72 * time.Hour),
	}
	set := func(mod func(*Snapshot)) (bool, string) {
		snap := base
		mod(&snap)
		if err := backend.SetSnapshot(context.Background(), "plan", snap); err != nil {
			t.Fatal(err)
		}
		return m.Allowed(testModel(), 1000, now)
	}

	if ok, reason := set(func(*Snapshot) {}); !ok {
		t.Fatalf("周/月都充足时应放行，实际拒绝：%s", reason)
	}
	if ok, reason := set(func(s *Snapshot) { s.WeeklyPct = 1 }); ok || !strings.Contains(reason, "周限额") {
		t.Errorf("周限额到限应拒绝，实际 ok=%v reason=%q", ok, reason)
	}
	if ok, reason := set(func(s *Snapshot) { s.WeeklyStatus = 2 }); ok || !strings.Contains(reason, "周限额") {
		t.Errorf("周状态异常应拒绝，实际 ok=%v reason=%q", ok, reason)
	}
	if ok, reason := set(func(s *Snapshot) { s.MonthlyPct = 0 }); ok || !strings.Contains(reason, "月限额") {
		t.Errorf("月限额到限应拒绝，实际 ok=%v reason=%q", ok, reason)
	}
	if ok, reason := set(func(s *Snapshot) { s.MonthlyStatus = 2 }); ok || !strings.Contains(reason, "月限额") {
		t.Errorf("月状态异常应拒绝，实际 ok=%v reason=%q", ok, reason)
	}

	// Exhausted 也要把周/月窗口算进去（上游报额度错误时的即时判断）。
	snap := base
	snap.WeeklyPct = 0
	if err := backend.SetSnapshot(context.Background(), "plan", snap); err != nil {
		t.Fatal(err)
	}
	if ex, err := m.Exhausted(context.Background(), "plan"); err != nil || !ex {
		t.Errorf("周限额见底时 Exhausted 应返回 true，实际 %v err=%v", ex, err)
	}
}
