package quota

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"time"

	"github.com/myhfw003/large-model-routing-gateway/internal/config"
)

type remainsResponse struct {
	ModelRemains []struct {
		ModelName       string  `json:"model_name"`
		StartTime       int64   `json:"start_time"`
		EndTime         int64   `json:"end_time"`
		RemainsTime     int64   `json:"remains_time"`
		IntervalPercent float64 `json:"current_interval_remaining_percent"`
		IntervalTotal   int64   `json:"current_interval_total_count"`
		IntervalUsage   int64   `json:"current_interval_usage_count"`
		WeeklyStartTime int64   `json:"weekly_start_time"`
		WeeklyEndTime   int64   `json:"weekly_end_time"`
		WeeklyPercent   float64 `json:"current_weekly_remaining_percent"`
		WeeklyTotal     int64   `json:"current_weekly_total_count"`
		WeeklyUsage     int64   `json:"current_weekly_usage_count"`
		IntervalStatus  int     `json:"current_interval_status"`
		WeeklyStatus    int     `json:"current_weekly_status"`
	} `json:"model_remains"`
	BaseResp struct {
		StatusCode int    `json:"status_code"`
		StatusMsg  string `json:"status_msg"`
	} `json:"base_resp"`
}

// ParseRemains 解析官方余量响应，取「通用」窗口的百分比与边界（§6.1）。
func ParseRemains(plan config.PlanConfig, body []byte, now time.Time) (Snapshot, error) {
	var in remainsResponse
	if err := json.Unmarshal(body, &in); err != nil {
		return Snapshot{}, fmt.Errorf("解析 remains 响应: %w", err)
	}
	if in.BaseResp.StatusCode != 0 {
		return Snapshot{}, fmt.Errorf("remains 接口返回 %d: %s", in.BaseResp.StatusCode, in.BaseResp.StatusMsg)
	}
	want := plan.Window.APIModelName
	if want == "" {
		want = "general"
	}
	for _, entry := range in.ModelRemains {
		if entry.ModelName != want {
			continue
		}
		if entry.StartTime == 0 || entry.EndTime == 0 {
			return Snapshot{}, fmt.Errorf("remains 条目 %q 缺少窗口边界", want)
		}
		pct := entry.IntervalPercent
		if pct < 0 {
			pct = 0
		}
		if pct > 100 {
			pct = 100
		}
		return Snapshot{
			PctRemaining:   pct,
			WeeklyPct:      entry.WeeklyPercent,
			IntervalStatus: entry.IntervalStatus,
			WeeklyStatus:   entry.WeeklyStatus,
			WindowStart:    time.UnixMilli(entry.StartTime),
			ResetAt:        time.UnixMilli(entry.EndTime),
			SyncedAt:       now,
		}, nil
	}
	return Snapshot{}, fmt.Errorf("remains 响应中没有 model_name=%q 的条目", want)
}

// RunSync 为每个启用同步的套餐启动后台 goroutine。
//
// 重复调用会先停掉已有的循环再按当前配置重建：热加载（SIGHUP 或 config set）
// 改了套餐、URL、间隔或密钥环境变量后，旧的循环还在按启动时的值跑，
// 新加的套餐则永远不会同步（闸门拿不到余量快照，会直接拒绝该套餐的模型）。
func (m *Manager) RunSync(ctx context.Context) {
	if m.backend == nil {
		return
	}
	m.stopSyncLoops()

	m.syncMu.Lock()
	defer m.syncMu.Unlock()
	if m.syncCancel == nil {
		m.syncCancel = make(map[string]context.CancelFunc)
	}
	for name, plan := range m.cfg.Get().Plans {
		if !plan.Sync.Enabled {
			continue
		}
		// 每个循环用独立 ctx：停掉某一个不影响其它套餐。
		loopCtx, cancel := context.WithCancel(ctx)
		m.syncCancel[name] = cancel
		go m.syncLoop(loopCtx, name, plan)
	}
}

// stopSyncLoops 停掉所有正在跑的同步循环。
func (m *Manager) stopSyncLoops() {
	m.syncMu.Lock()
	defer m.syncMu.Unlock()
	for name, cancel := range m.syncCancel {
		cancel()
		delete(m.syncCancel, name)
	}
}

func (m *Manager) syncLoop(ctx context.Context, name string, plan config.PlanConfig) {
	key := m.getenv(plan.Sync.KeyEnv)
	if key == "" {
		m.noteSyncError(name, fmt.Errorf("环境变量 %s 未设置", plan.Sync.KeyEnv))
		log.Printf("额度同步 %s: 环境变量 %s 未设置，订阅模型将不放行", name, plan.Sync.KeyEnv)
		return
	}
	interval := plan.Sync.Interval.Std()
	if interval <= 0 {
		interval = 30 * time.Second
	}

	tick := func() {
		if err := m.syncOnce(ctx, name, plan, key); err != nil {
			m.noteSyncError(name, err)
			log.Printf("额度同步 %s 失败: %v", name, err)
		}
	}
	tick()

	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			tick()
		}
	}
}

func (m *Manager) syncOnce(ctx context.Context, name string, plan config.PlanConfig, key string) error {
	client := m.http
	if client == nil {
		client = &http.Client{Timeout: 15 * time.Second}
	}
	reqCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, plan.Sync.URL, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Accept", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
		return fmt.Errorf("remains 接口返回 %d: %s", resp.StatusCode, string(body))
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return err
	}
	snap, err := ParseRemains(plan, body, time.Now())
	if err != nil {
		return err
	}
	m.ApplySnapshot(ctx, name, snap)
	return nil
}
