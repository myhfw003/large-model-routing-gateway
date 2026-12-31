// Package quota 实现订阅额度的三层管理：
// 官方余量百分比闸门 + 在途预扣 + 在线校准（§6）。
package quota

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"log"
	"net/http"
	"sync"
	"time"

	"github.com/myhfw003/large-model-routing-gateway/internal/config"
)

// Snapshot 是官方余量接口的一次快照。
type Snapshot struct {
	PctRemaining float64 `json:"pct_remaining"` // 0~100，官方整数百分比
	// WeeklyPct 是周额度剩余百分比。订阅套餐的周额度可能是无限的（返回 100），
	// 但余量接口同时给出它与两个状态码，留着才能判断官方到底在按哪条线判定。
	WeeklyPct float64 `json:"weekly_pct_remaining"`
	// WeeklyAvailable 表示上游接口确实给出了周额度；为 false 时 WeeklyPct 无意义。
	WeeklyAvailable bool      `json:"weekly_available,omitempty"`
	WeeklyResetAt   time.Time `json:"weekly_reset_at,omitempty"`
	// MonthlyPct 是月额度剩余百分比（0~100），仅部分平台提供（如 OpenCode Go）。
	MonthlyPct       float64   `json:"monthly_pct_remaining,omitempty"`
	MonthlyAvailable bool      `json:"monthly_available,omitempty"`
	MonthlyResetAt   time.Time `json:"monthly_reset_at,omitempty"`
	MonthlyStatus    int       `json:"monthly_status,omitempty"`
	// IntervalStatus 与 WeeklyStatus、MonthlyStatus 是官方给的状态码，语义未公开，
	// 原样保留供排查（曾经见过窗口已空而周额度仍为 100 的组合）。
	IntervalStatus int       `json:"interval_status"`
	WeeklyStatus   int       `json:"weekly_status"`
	WindowStart    time.Time `json:"window_start"`
	ResetAt        time.Time `json:"reset_at"`
	SyncedAt       time.Time `json:"synced_at"`
}

// Backend 是额度状态的存储后端：Redis（生产）或内存（单进程/测试）。
type Backend interface {
	GetSnapshot(ctx context.Context, plan string) (Snapshot, bool, error)
	SetSnapshot(ctx context.Context, plan string, s Snapshot) error

	InflightPct(ctx context.Context, plan string, now time.Time) (float64, error)
	Reserve(ctx context.Context, plan, token string, pct, estPct, safetyPct float64, ttl time.Duration, now time.Time) (bool, error)
	// Settle 结束一个已完成的预扣：释放它在途额度。
	//
	// 结算后的消耗由官方余量快照反映（快照每 30 秒同步一次），
	// 本地不再重复计入在途，否则同一笔消耗会被扣两次。
	Settle(ctx context.Context, plan, token string) error
	Release(ctx context.Context, plan, token string) error

	GetCooldown(ctx context.Context, plan string) (time.Time, bool, error)
	SetCooldown(ctx context.Context, plan string, until time.Time) error
	ClearCooldown(ctx context.Context, plan string) error

	GetConsumption(ctx context.Context, plan, model string) (float64, bool, error)
	SetConsumption(ctx context.Context, plan, model string, tokensPerWindow float64) error

	Close() error
}

// Manager 实现 router.QuotaGate，并负责同步、结算与在线校准。
type Manager struct {
	cfg     *config.Store
	backend Backend
	mode    string // redis | memory | unavailable
	getenv  func(string) string
	http    HTTPDoer

	mu       sync.Mutex
	lastSnap map[string]Snapshot
	pending  map[string]map[string]int64
	// pendingDrop 是 pending 同一区间内累计的百分比跌幅。
	//
	// 待结算 token 是跨多个同步周期累计的（只有跌幅够大才取样），
	// 除数必须用同一区间的累计跌幅；只除最后一个周期的跌幅会把窗口规模算大。
	pendingDrop map[string]float64
	syncErr     map[string]string
	lastSync    map[string]time.Time
	// burn 是最近估算的窗口消耗速度（百分点/小时），供额度耗尽预测用。
	burn map[string]float64

	// syncMu 保护同步循环的启停。
	// syncCancel 是每个套餐同步循环的取消函数，热加载时用它停掉旧循环。
	syncMu     sync.Mutex
	syncCancel map[string]context.CancelFunc
}

// HTTPDoer 便于测试替换 HTTP 客户端。
type HTTPDoer interface {
	Do(*http.Request) (*http.Response, error)
}

// NewManager 创建额度管理器。backend 为 nil 时视为「额度存储不可用」，
// 所有订阅模型都会被闸门拒绝（§15）。
func NewManager(cfg *config.Store, backend Backend, mode string, getenv func(string) string, client HTTPDoer) *Manager {
	if getenv == nil {
		getenv = func(string) string { return "" }
	}
	if mode == "" {
		if backend == nil {
			mode = "unavailable"
		} else {
			mode = "memory"
		}
	}
	return &Manager{
		cfg: cfg, backend: backend, mode: mode, getenv: getenv, http: client,
		lastSnap:    make(map[string]Snapshot),
		pending:     make(map[string]map[string]int64),
		pendingDrop: make(map[string]float64),
		syncErr:     make(map[string]string),
		lastSync:    make(map[string]time.Time),
		burn:        make(map[string]float64),
	}
}

// Mode 返回额度后端模式。
func (m *Manager) Mode() string { return m.mode }

// Allowed 是路由硬过滤使用的额度闸门（§6.2）。
func (m *Manager) Allowed(model config.ModelConfig, estTokens int, now time.Time) (bool, string) {
	if m == nil {
		// 没有额度子系统（未接线）：不做限制。
		// 额度存储不可用的情况由 backend == nil 分支拒绝，两者是不同的故障。
		return true, ""
	}
	if model.Plan == "" {
		return true, ""
	}
	plan, ok := m.planConfig(model.Plan)
	if !ok {
		return false, "套餐 " + model.Plan + " 未配置"
	}
	if !plan.Sync.Enabled {
		return false, "额度同步未启用"
	}
	if m.backend == nil {
		return false, "额度存储不可用（Redis）"
	}

	if until, ok, err := m.backend.GetCooldown(context.Background(), model.Plan); err != nil {
		return false, "读取额度冷却失败: " + err.Error()
	} else if ok && now.Before(until) {
		return false, fmt.Sprintf("额度冷却至 %s", until.Format(time.RFC3339))
	}

	snap, ok, err := m.backend.GetSnapshot(context.Background(), model.Plan)
	if err != nil {
		return false, "读取额度快照失败: " + err.Error()
	}
	if !ok {
		return false, "尚无官方余量快照"
	}
	// 周/月窗口同样参与闸门：任一窗口到限，该套餐的模型都不再放行，
	// 让路由器自动换到别的套餐或免费模型（不可能出现「周限额用完还能跑」）。
	if reason := weekMonthGate(snap); reason != "" {
		return false, reason
	}

	safety, hardStop := m.gateParams(plan, snap, now)
	if hardStop != "" {
		return false, hardStop
	}
	consumption, err := m.consumption(context.Background(), model.Plan, model.ID, plan)
	if err != nil {
		return false, err.Error()
	}
	estPct := estPctFor(estTokens, consumption)
	inflight, err := m.backend.InflightPct(context.Background(), model.Plan, now)
	if err != nil {
		return false, "读取在途额度失败: " + err.Error()
	}
	if snap.PctRemaining-inflight-safety < estPct {
		return false, fmt.Sprintf("剩余 %.0f%%，在途 %.2f%%，安全余量 %.0f%%，本次需要 %.2f%%",
			snap.PctRemaining, inflight, safety, estPct)
	}
	return true, ""
}

// Exhausted 报告官方快照里的窗口额度是否已经用尽。
//
// 官方百分比是整数，1 表示「不超过 1%」也算见底：上游已经在拒绝，
// 余下这点额度不足以支撑一次请求。
func (m *Manager) Exhausted(ctx context.Context, plan string) (bool, error) {
	if m.backend == nil {
		return false, fmt.Errorf("额度存储不可用")
	}
	snap, ok, err := m.backend.GetSnapshot(ctx, plan)
	if err != nil {
		return false, err
	}
	if !ok {
		return false, nil
	}
	if snap.PctRemaining <= 1 || weekMonthGate(snap) != "" {
		return true, nil
	}
	return false, nil
}

// weekMonthGate 判断可选的周/月窗口是否已到限或受限。返回空串表示放行。
// 与 5 小时窗口同口径：剩余 <= 1 视为见底；状态不是 ok（status 大于 1）也拒绝。
func weekMonthGate(snap Snapshot) string {
	if snap.WeeklyAvailable {
		switch {
		case snap.WeeklyStatus > 1:
			return "周限额受限（官方状态异常）"
		case snap.WeeklyPct <= 1:
			return fmt.Sprintf("周限额已到（剩余 %.0f%%%s）", snap.WeeklyPct, resetSuffix(snap.WeeklyResetAt))
		}
	}
	if snap.MonthlyAvailable {
		switch {
		case snap.MonthlyStatus > 1:
			return "月限额受限（官方状态异常）"
		case snap.MonthlyPct <= 1:
			return fmt.Sprintf("月限额已到（剩余 %.0f%%%s）", snap.MonthlyPct, resetSuffix(snap.MonthlyResetAt))
		}
	}
	return ""
}

func resetSuffix(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return "，" + t.Format("2006-01-02 15:04") + " 重置"
}

// SyncNow 立即同步一次指定套餐的余量，不等后台轮询。
//
// 上游报额度耗尽时用（§6.5）：官方快照每 30 秒才更新一次，
// 窗口见底的那几十秒里请求会继续照发并被上游拒绝。
// 先同步一次再决定冷却时长，判断依据才是最新的官方读数。
func (m *Manager) SyncNow(ctx context.Context, name string) error {
	if m.backend == nil {
		return fmt.Errorf("额度存储不可用")
	}
	plan, ok := m.planConfig(name)
	if !ok {
		return fmt.Errorf("套餐 %s 未配置", name)
	}
	if !plan.Sync.Enabled {
		return nil
	}
	key := m.getenv(plan.Sync.KeyEnv)
	if key == "" {
		return fmt.Errorf("环境变量 %s 未设置", plan.Sync.KeyEnv)
	}
	return m.syncOnce(ctx, name, plan, key)
}

// WindowPct 把一次实际用量折算成订阅窗口百分比，供影子对比等报表使用。
// 按量模型、缺少校准值或额度后端不可用时返回 0。
func (m *Manager) WindowPct(ctx context.Context, model config.ModelConfig, totalTokens int) float64 {
	if model.Plan == "" || totalTokens <= 0 {
		return 0
	}
	plan, ok := m.planConfig(model.Plan)
	if !ok {
		return 0
	}
	consumption, err := m.consumption(ctx, model.Plan, model.ID, plan)
	if err != nil || consumption <= 0 {
		return 0
	}
	return float64(totalTokens) / consumption * 100
}

// Reserve 原子检查并预扣在途额度。失败返回原因，调用方应顺延兜底链（§3.2 第 5 步）。
func (m *Manager) Reserve(ctx context.Context, model config.ModelConfig, estTokens int, now time.Time) (token, reason string, ok bool) {
	if m == nil {
		return "", "", true
	}
	if model.Plan == "" {
		return "", "", true
	}
	plan, found := m.planConfig(model.Plan)
	if !found {
		return "", "套餐 " + model.Plan + " 未配置", false
	}
	if m.backend == nil {
		return "", "额度存储不可用（Redis）", false
	}
	// 冷却期内不再放行：额度耗尽后同套餐的其它模型同样用不了，
	// 这里再放行只会继续撞上游（§6.5）。
	if until, ok, err := m.backend.GetCooldown(ctx, model.Plan); err != nil {
		return "", "读取额度冷却失败: " + err.Error(), false
	} else if ok && now.Before(until) {
		return "", fmt.Sprintf("额度冷却至 %s", until.Format(time.RFC3339)), false
	}
	snap, found, err := m.backend.GetSnapshot(ctx, model.Plan)
	if err != nil {
		return "", "读取额度快照失败: " + err.Error(), false
	}
	if !found {
		return "", "尚无官方余量快照", false
	}
	safety, hardStop := m.gateParams(plan, snap, now)
	if hardStop != "" {
		return "", hardStop, false
	}
	consumption, err := m.consumption(ctx, model.Plan, model.ID, plan)
	if err != nil {
		return "", err.Error(), false
	}
	estPct := estPctFor(estTokens, consumption)

	token = newToken()
	reserved, err := m.backend.Reserve(ctx, model.Plan, token, snap.PctRemaining, estPct, safety, reservationTTL, now)
	if err != nil {
		return "", "额度预扣失败: " + err.Error(), false
	}
	if !reserved {
		return "", "在途额度不足，闸门未通过", false
	}
	return token, "", true
}

// Settle 用真实用量结束预扣，并累积校准样本。
//
// 结算只做两件事：释放在途占用、记一笔校准样本。
//
// **不在途里保留已结算的消耗**：官方余量快照是权威，每 30 秒同步一次，
// 已经把这笔消耗算进剩余百分比。若本地再留一份，闸门判据
// 「剩余 - 在途 - 安全余量」会把同一笔消耗扣两次。
// 实测 2026-12-09 上午高峰期在途高达 23%，而官方剩余只有 26%，
// 可用额度被算成 3%，订阅模型大面积误拒，流量全落到按量计费。
//
// 代价：官方快照同步之前存在一个同步周期（约 30 秒）的超发窗口。
// 按当时 2.3%/分钟 的消耗速率，约 1.2% 的窗口额度，取舍可接受。
func (m *Manager) Settle(ctx context.Context, plan, modelID, token string, totalTokens int) {
	if m.backend == nil || token == "" || totalTokens <= 0 {
		return
	}
	if err := m.backend.Settle(ctx, plan, token); err != nil {
		// 结算失败意味着这条预扣不会消失（要等 TTL），在途额度会持续虚高。
		// 之前这里直接吞掉错误，现在打出来：额度闸门误拒时只有这里能看出原因。
		log.Printf("额度结算失败（套餐 %s，模型 %s，在途条目将等到 TTL 到期）: %v", plan, modelID, err)
		return
	}
	m.mu.Lock()
	if m.pending[plan] == nil {
		m.pending[plan] = make(map[string]int64)
	}
	m.pending[plan][modelID] += int64(totalTokens)
	m.mu.Unlock()
}

// Release 全额回滚在途预扣。
func (m *Manager) Release(ctx context.Context, plan, token string) {
	if m.backend == nil || token == "" {
		return
	}
	if err := m.backend.Release(ctx, plan, token); err != nil {
		// 回滚失败同样是静默的额度泄漏：这条预扣要挂到 TTL 到期。
		log.Printf("额度回滚失败（套餐 %s，在途条目将等到 TTL 到期）: %v", plan, err)
	}
}

// MarkExhausted 在上游返回额度耗尽类 429 时把窗口标记为冷却（§6.5）。
//
// 冷却到窗口重置为止：额度是套餐级的，同套餐的其它模型同样用不了，
// 冷却期内不再重复撞上游。
func (m *Manager) MarkExhausted(ctx context.Context, plan string, now time.Time) {
	m.markCooldown(ctx, plan, now, 0)
}

// MarkThrottled 标记一个短冷却。
//
// 用于「上游报了额度类 429，但官方快照显示额度仍然充足」的情况：
// 触发的是速率而不是总量，短冷却即可，不该把整个窗口封到重置。
func (m *Manager) MarkThrottled(ctx context.Context, plan string, now time.Time, d time.Duration) {
	m.markCooldown(ctx, plan, now, d)
}

// markCooldown 写冷却。max 大于 0 时冷却时长封顶为 max。
func (m *Manager) markCooldown(ctx context.Context, plan string, now time.Time, max time.Duration) {
	if m.backend == nil {
		return
	}
	until := now.Add(5 * time.Minute)
	if snap, ok, err := m.backend.GetSnapshot(ctx, plan); err == nil && ok && snap.ResetAt.After(now) {
		until = snap.ResetAt
	}
	if max > 0 && until.After(now.Add(max)) {
		until = now.Add(max)
	}
	_ = m.backend.SetCooldown(ctx, plan, until)
}

// ManualSet 手动校准剩余百分比（控制台读数），保留窗口边界。
func (m *Manager) ManualSet(ctx context.Context, plan string, pct float64, now time.Time) error {
	if m.backend == nil {
		return fmt.Errorf("额度存储不可用")
	}
	if pct < 0 || pct > 100 {
		return fmt.Errorf("pct 必须在 0 到 100 之间")
	}
	snap, ok, err := m.backend.GetSnapshot(ctx, plan)
	if err != nil {
		return err
	}
	if !ok {
		snap = Snapshot{WindowStart: now, ResetAt: now.Add(5 * time.Hour)}
	}
	snap.PctRemaining = pct
	snap.SyncedAt = now
	if err := m.backend.SetSnapshot(ctx, plan, snap); err != nil {
		return err
	}
	m.mu.Lock()
	m.lastSnap[plan] = snap
	m.mu.Unlock()
	return nil
}

// ClearCooldown 清除额度冷却。
func (m *Manager) ClearCooldown(ctx context.Context, plan string) error {
	if m.backend == nil {
		return fmt.Errorf("额度存储不可用")
	}
	return m.backend.ClearCooldown(ctx, plan)
}

// Status 返回全部套餐的额度状态，供 /admin/status 与 CLI 使用。
type Status struct {
	Plan        string             `json:"plan"`
	Mode        string             `json:"mode"`
	Snapshot    *Snapshot          `json:"snapshot,omitempty"`
	InflightPct float64            `json:"inflight_pct"`
	Cooldown    *time.Time         `json:"cooldown_until,omitempty"`
	SyncError   string             `json:"sync_error,omitempty"`
	LastSync    *time.Time         `json:"last_sync,omitempty"`
	Consumption map[string]float64 `json:"consumption,omitempty"`
	// BurnPctPerHour 是窗口消耗速度（百分点/小时），用来估算耗尽时间。
	BurnPctPerHour float64 `json:"burn_pct_per_hour,omitempty"`
}

// Statuses 汇总各套餐状态。
func (m *Manager) Statuses(ctx context.Context) []Status {
	cfg := m.cfg.Get()
	out := make([]Status, 0, len(cfg.Plans))
	for name, plan := range cfg.Plans {
		st := Status{Plan: name, Mode: m.mode, Consumption: map[string]float64{}}
		if m.backend != nil {
			if snap, ok, err := m.backend.GetSnapshot(ctx, name); err == nil && ok {
				st.Snapshot = &snap
			}
			if inflight, err := m.backend.InflightPct(ctx, name, time.Now()); err == nil {
				st.InflightPct = inflight
			}
			if until, ok, err := m.backend.GetCooldown(ctx, name); err == nil && ok {
				st.Cooldown = &until
			}
			for model, fallback := range plan.Consumption {
				v := fallback
				if got, ok, err := m.backend.GetConsumption(ctx, name, model); err == nil && ok && got > 0 {
					v = got
				}
				st.Consumption[model] = v
			}
		} else {
			for model, v := range plan.Consumption {
				st.Consumption[model] = v
			}
		}
		m.mu.Lock()
		st.BurnPctPerHour = m.burn[name]
		if t, ok := m.lastSync[name]; ok {
			tt := t
			st.LastSync = &tt
		}
		st.SyncError = m.syncErr[name]
		m.mu.Unlock()
		out = append(out, st)
	}
	return out
}

// ApplySnapshot 写入官方快照，并用两次快照之间的真实用量做 EWMA 校准（§6.2）。
func (m *Manager) ApplySnapshot(ctx context.Context, plan string, snap Snapshot) {
	if m.backend == nil {
		return
	}
	_ = m.backend.SetSnapshot(ctx, plan, snap)

	m.mu.Lock()
	prev, had := m.lastSnap[plan]
	pending := m.pending[plan]
	if !had || !prev.WindowStart.Equal(snap.WindowStart) {
		// 窗口换了：之前的累计量与跌幅都不再可比，全部丢弃。
		m.pending[plan] = make(map[string]int64)
		m.pendingDrop[plan] = 0
	} else {
		if delta := prev.PctRemaining - snap.PctRemaining; delta > 0 {
			m.pendingDrop[plan] += delta
		}
		drop := m.pendingDrop[plan]
		if drop >= 1 {
			// 除数用累计跌幅：pending 里的 token 与这个跌幅覆盖同一区间。
			for model, tokens := range pending {
				observed := float64(tokens) / drop * 100
				current := m.configuredConsumption(plan, model)
				if current > 0 {
					observed = 0.3*observed + 0.7*current
				}
				_ = m.backend.SetConsumption(ctx, plan, model, observed)
			}
			m.pending[plan] = make(map[string]int64)
			m.pendingDrop[plan] = 0
		}
	}
	// 消耗速度（百分点/小时）用于预计耗尽时间：只在同一个窗口内、剩余下降时更新。
	if had && prev.WindowStart.Equal(snap.WindowStart) && snap.PctRemaining < prev.PctRemaining {
		if hours := snap.SyncedAt.Sub(prev.SyncedAt).Hours(); hours > 0 {
			rate := (prev.PctRemaining - snap.PctRemaining) / hours
			if old, ok := m.burn[plan]; ok && old > 0 {
				rate = 0.3*rate + 0.7*old
			}
			m.burn[plan] = rate
		}
	}
	m.lastSnap[plan] = snap
	m.lastSync[plan] = snap.SyncedAt
	m.syncErr[plan] = ""
	m.mu.Unlock()

	// 额度恢复后解除冷却：官方把窗口额度重置/补回时，快照的剩余比例会明显回升，
	// 但之前按「额度耗尽」设的冷却还封到窗口结束时间，请求会继续被拒。
	// 2026-12-28：用户手动重置了 MiniMax 额度，看板已经 100%，网关却仍报
	// 「额度冷却至 15:00」。
	m.clearCooldownIfRecovered(ctx, plan, prev, had, snap)
}

// cooldownRecoveryPct 是判定「额度恢复」的剩余比例回升幅度（百分点）。
const cooldownRecoveryPct = 5.0

// clearCooldownIfRecovered 在快照显示额度明显回升（或换了新窗口且有余量）时解除冷却。
//
// 正常使用中剩余比例只会下降，回升 5 个百分点以上只可能是官方重置/补回额度；
// 短冷却（MarkThrottled）期间不会出现这种回升，不会被误清。
func (m *Manager) clearCooldownIfRecovered(ctx context.Context, plan string, prev Snapshot, hadPrev bool, snap Snapshot) {
	until, ok, err := m.backend.GetCooldown(ctx, plan)
	if err != nil || !ok || !until.After(snap.SyncedAt) {
		return
	}
	recovered := hadPrev && !prev.WindowStart.Equal(snap.WindowStart) && snap.PctRemaining > 0
	if hadPrev && snap.PctRemaining-prev.PctRemaining >= cooldownRecoveryPct {
		recovered = true
	}
	if recovered {
		_ = m.backend.ClearCooldown(ctx, plan)
	}
}

func (m *Manager) noteSyncError(plan string, err error) {
	m.mu.Lock()
	m.syncErr[plan] = err.Error()
	m.mu.Unlock()
}

func (m *Manager) planConfig(name string) (config.PlanConfig, bool) {
	p, ok := m.cfg.Get().Plans[name]
	return p, ok
}

func (m *Manager) consumption(ctx context.Context, plan, model string, pcfg config.PlanConfig) (float64, error) {
	if m.backend != nil {
		if v, ok, err := m.backend.GetConsumption(ctx, plan, model); err != nil {
			return 0, fmt.Errorf("读取额度校准值失败: %w", err)
		} else if ok && v > 0 {
			return v, nil
		}
	}
	if v := pcfg.Consumption[model]; v > 0 {
		return v, nil
	}
	return 0, fmt.Errorf("模型 %s 缺少 tokens_per_window 校准值", model)
}

func (m *Manager) configuredConsumption(plan, model string) float64 {
	p, ok := m.planConfig(plan)
	if !ok {
		return 0
	}
	if v := p.Consumption[model]; v > 0 {
		return v
	}
	return 0
}

// gateParams 返回安全余量与硬停止原因。
func (m *Manager) gateParams(plan config.PlanConfig, snap Snapshot, now time.Time) (safety float64, hardStop string) {
	stale := now.Sub(snap.SyncedAt)
	safety = plan.Window.SafetyPct
	if stale > plan.Sync.StaleAfter.Std() {
		safety = plan.Window.StaleSafetyPct
	}
	if plan.Window.HardStopAfter.Std() > 0 && stale > plan.Window.HardStopAfter.Std() {
		return safety, fmt.Sprintf("额度快照超过 %s 未同步", plan.Window.HardStopAfter.Std())
	}
	return safety, ""
}

func estPctFor(estTokens int, tokensPerWindow float64) float64 {
	if estTokens <= 0 || tokensPerWindow <= 0 {
		return 0.01
	}
	pct := float64(estTokens) / tokensPerWindow * 100
	if pct < 0.01 {
		pct = 0.01
	}
	return pct
}

const reservationTTL = 10 * time.Minute

func newToken() string {
	var b [12]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("res_%d", time.Now().UnixNano())
	}
	return "res_" + hex.EncodeToString(b[:])
}

// RemainingWindowPct 返回某套餐 5 小时窗口的剩余百分比；没有快照或快照过期
// （超过 10 分钟未同步）时返回 ok=false。供路由的额度压力降档使用。
func (m *Manager) RemainingWindowPct(plan string) (float64, bool) {
	if m.backend == nil || plan == "" {
		return 0, false
	}
	snap, ok, err := m.backend.GetSnapshot(context.Background(), plan)
	if err != nil || !ok {
		return 0, false
	}
	if time.Since(snap.SyncedAt) > 10*time.Minute {
		return 0, false
	}
	return snap.PctRemaining, true
}

// WindowReset 返回某套餐窗口的重置时间、剩余百分比与是否可用；
// 没有快照或快照超过 10 分钟未同步时 ok=false。供路由的快续期优先使用。
func (m *Manager) WindowReset(plan string) (time.Time, float64, bool) {
	if m.backend == nil || plan == "" {
		return time.Time{}, 0, false
	}
	snap, ok, err := m.backend.GetSnapshot(context.Background(), plan)
	if err != nil || !ok {
		return time.Time{}, 0, false
	}
	if time.Since(snap.SyncedAt) > 10*time.Minute {
		return time.Time{}, 0, false
	}
	return snap.ResetAt, snap.PctRemaining, true
}

// Readiness 检查网关是否已经可以对外服务：所有启用同步的套餐都必须有
// 未过期的官方余量快照。返回 ready 与未就绪原因列表（供 /readyz 使用）。
//
// 没有配置任何同步套餐，或没有额度子系统时视为就绪。
func (m *Manager) Readiness(ctx context.Context) (bool, []string) {
	if m == nil {
		return true, nil
	}
	cfg := m.cfg.Get()
	if cfg == nil {
		return false, []string{"配置尚未加载"}
	}
	var issues []string
	syncPlans := 0
	for name, p := range cfg.Plans {
		if !p.Sync.Enabled {
			continue
		}
		syncPlans++
		if m.backend == nil {
			issues = append(issues, fmt.Sprintf("套餐 %s: 额度存储不可用", name))
			continue
		}
		snap, ok, err := m.backend.GetSnapshot(ctx, name)
		if err != nil {
			issues = append(issues, fmt.Sprintf("套餐 %s: 读取额度快照失败: %v", name, err))
			continue
		}
		if !ok {
			issues = append(issues, fmt.Sprintf("套餐 %s: 尚无额度快照", name))
			continue
		}
		staleAfter := p.Sync.StaleAfter.Std()
		if staleAfter <= 0 {
			staleAfter = 2 * time.Minute
		}
		if age := time.Since(snap.SyncedAt); age > staleAfter {
			issues = append(issues, fmt.Sprintf("套餐 %s: 额度快照已过期 %s（阈值 %s）", name, age.Truncate(time.Second), staleAfter))
		}
	}
	if syncPlans == 0 {
		return true, nil
	}
	return len(issues) == 0, issues
}
