package health

import (
	"fmt"
	"sync"
	"testing"
	"time"
)

// base 是测试的基准时刻。用例里所有「熔断发生时刻」都取自它，
// 观察时刻由 SnapshotAt / 注入时钟显式给出，避免依赖真实系统时间。
var base = time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)

// newTestRegistry 创建一个时钟固定在 base 的注册表。
//
// 熔断状态机依赖时间：冷却期一过，模型就进入半开。
// 若让 Snapshot 读真实时间，断言会随日历漂移（曾出现过「写死的基准日期
// 一过，测试必失败」的问题），因此统一把时钟钉在 base。
func newTestRegistry() *Registry {
	r := NewWith(testConfig())
	r.SetClock(func() time.Time { return base })
	return r
}

func testConfig() Config {
	return Config{
		FailureThreshold:      3,
		Cooldown:              time.Minute,
		ProbeTimeout:          10 * time.Second,
		TimeoutThreshold:      2,
		FailureRateWindow:     4,
		FailureRateMinSamples: 4,
		FailureRateThreshold:  0, // 默认关闭失败率信号，按需在用例里打开
		LatencyWindow:         5,
	}
}

func TestDefaultConfig(t *testing.T) {
	r := New()
	if r.cfg.FailureThreshold != 5 || r.cfg.Cooldown != 30*time.Second || r.cfg.TimeoutThreshold != 3 {
		t.Errorf("默认参数 = %+v", r.cfg)
	}
	// 失败率信号默认关闭，避免新增的熔断信号悄悄改变路由行为。
	if r.cfg.FailureRateThreshold != 0 || r.cfg.FailureRateMinSamples != 20 {
		t.Errorf("失败率默认参数 = %+v", r.cfg)
	}
}

func TestZeroConfigFallsBackToDefaults(t *testing.T) {
	r := NewWith(Config{})
	if r.cfg != DefaultConfig() {
		t.Errorf("零值配置应回落默认: %+v", r.cfg)
	}
}

func TestUnknownModelIsHealthy(t *testing.T) {
	r := newTestRegistry()
	if !r.Healthy("never-seen", base) || !r.Admit("never-seen", base) {
		t.Error("没有记录的模型应视为健康")
	}
}

func TestConsecutiveFailuresOpen(t *testing.T) {
	r := newTestRegistry()
	r.RecordFailure("m", base)
	r.RecordFailure("m", base)
	if !r.Healthy("m", base) {
		t.Fatal("未达阈值前应保持可选")
	}
	r.RecordFailure("m", base)
	if r.Healthy("m", base) {
		t.Fatal("达到阈值后应熔断")
	}
	if r.Admit("m", base) {
		t.Error("熔断期间不应放行")
	}
	st := r.Snapshot()["m"]
	if st.ConsecutiveFailures != 3 || st.OpenUntil.IsZero() {
		t.Errorf("快照 = %+v", st)
	}
	if st.LatencyP95 != 0 || st.Samples != 0 {
		t.Errorf("没有延迟样本时 P95 应为 0: %+v", st)
	}
}

func TestSuccessResetsCounters(t *testing.T) {
	r := newTestRegistry()
	r.RecordFailure("m", base)
	r.RecordFailure("m", base)
	r.RecordSuccess("m", time.Second)
	r.RecordFailure("m", base)
	r.RecordFailure("m", base)
	if !r.Healthy("m", base) {
		t.Error("成功应清零连续失败计数")
	}
	st := r.Snapshot()["m"]
	if st.ConsecutiveFailures != 2 {
		t.Errorf("连续失败 = %d，期望 2", st.ConsecutiveFailures)
	}
}

func TestCooldownThenHalfOpenSingleProbe(t *testing.T) {
	r := newTestRegistry()
	for i := 0; i < 3; i++ {
		r.RecordFailure("m", base)
	}
	openUntil := r.Snapshot()["m"].OpenUntil
	if openUntil != base.Add(time.Minute) {
		t.Fatalf("熔断到期时间 = %v", openUntil)
	}

	// 冷却期内：不可选、不放行。
	if r.Healthy("m", base.Add(30*time.Second)) || r.Admit("m", base.Add(30*time.Second)) {
		t.Fatal("冷却期内应保持熔断")
	}

	// 到期后进入半开：可选，且只放行一个探测。
	after := base.Add(time.Minute)
	if !r.Healthy("m", after) {
		t.Fatal("半开且无探测在途时应可选")
	}
	if !r.Admit("m", after) {
		t.Fatal("第一个探测应放行")
	}
	if r.Admit("m", after) {
		t.Error("探测在途时不应放行第二个请求")
	}
	if r.Healthy("m", after) {
		t.Error("探测在途时路由不应再选它")
	}

	// 探测成功：关闭。
	r.RecordSuccess("m", time.Second)
	if !r.Healthy("m", after) || !r.Admit("m", after) {
		t.Error("探测成功后应恢复")
	}
	st := r.SnapshotAt(after)["m"]
	if st.ConsecutiveFailures != 0 || st.HalfOpen || !st.OpenUntil.IsZero() {
		t.Errorf("恢复后快照 = %+v", st)
	}
}

func TestHalfOpenProbeFailureReopensImmediately(t *testing.T) {
	r := newTestRegistry()
	for i := 0; i < 3; i++ {
		r.RecordFailure("m", base)
	}
	after := base.Add(time.Minute)
	if !r.Admit("m", after) {
		t.Fatal("探测应放行")
	}
	// 探测失败：即使失败计数早已超过阈值，也应重新熔断并重新计时。
	r.RecordFailure("m", after)
	if r.Healthy("m", after.Add(time.Second)) {
		t.Error("探测失败后应立即重新熔断")
	}
	if !r.Healthy("m", after.Add(time.Minute)) {
		t.Error("重新熔断后应从新的冷却时间起算")
	}
}

func TestHalfOpenProbeTimeoutReleasesSlot(t *testing.T) {
	r := newTestRegistry()
	for i := 0; i < 3; i++ {
		r.RecordFailure("m", base)
	}
	after := base.Add(time.Minute)
	if !r.Admit("m", after) {
		t.Fatal("探测应放行")
	}
	// 探测请求没有归还结果（进程内泄漏）：超过 ProbeTimeout 后名额自动释放。
	later := after.Add(11 * time.Second)
	if !r.Healthy("m", later) {
		t.Error("探测超时后应重新可选")
	}
	if !r.Admit("m", later) {
		t.Error("探测超时后应允许新的探测")
	}
}

func TestReleaseDoesNotCountAsFailure(t *testing.T) {
	r := newTestRegistry()
	for i := 0; i < 3; i++ {
		r.RecordFailure("m", base)
	}
	after := base.Add(time.Minute)
	if !r.Admit("m", after) {
		t.Fatal("探测应放行")
	}
	r.Release("m") // 客户端取消：不是渠道故障
	if !r.Admit("m", after) {
		t.Error("归还后应允许新的探测")
	}
	// 在半开时刻观察：Release 只归还探测名额，不计失败、也不关闭熔断。
	st := r.SnapshotAt(after)["m"]
	if st.ConsecutiveFailures != 3 {
		t.Errorf("Release 不应计入失败: %+v", st)
	}
	if st.OpenUntil != base.Add(time.Minute) {
		t.Errorf("Release 不应关闭熔断，OpenUntil = %v", st.OpenUntil)
	}
}

func TestConsecutiveTimeoutsOpen(t *testing.T) {
	r := newTestRegistry() // 失败阈值 3，超时阈值 2
	r.RecordTimeout("m", base)
	if !r.Healthy("m", base) {
		t.Fatal("一次超时不应熔断")
	}
	r.RecordTimeout("m", base)
	if r.Healthy("m", base) {
		t.Error("连续两次首包超时即应熔断（阈值 2 < 失败阈值 3）")
	}
	st := r.Snapshot()["m"]
	if st.ConsecutiveTimeouts != 2 || st.ConsecutiveFailures != 2 {
		t.Errorf("快照 = %+v", st)
	}

	// 成功清零超时计数。
	r2 := newTestRegistry()
	r2.RecordTimeout("m", base)
	r2.RecordSuccess("m", time.Second)
	r2.RecordTimeout("m", base)
	if !r2.Healthy("m", base) {
		t.Error("成功应清零连续超时计数")
	}
}

func TestFailureRateOpens(t *testing.T) {
	cfg := testConfig()
	cfg.FailureThreshold = 100 // 隔离出失败率信号
	cfg.TimeoutThreshold = 100
	cfg.FailureRateThreshold = 0.5
	r := NewWith(cfg)

	// 样本不足时不判定：2 败 1 胜，失败率 67% 但只有 3 个样本。
	r.RecordFailure("m", base)
	r.RecordFailure("m", base)
	r.RecordSuccess("m", time.Second)
	if !r.Healthy("m", base) {
		t.Fatal("样本不足时不应按失败率熔断")
	}
	// 第 4 个样本失败：3 败 1 胜，失败率 75% 达到阈值 50%。
	r.RecordFailure("m", base)
	if r.Healthy("m", base) {
		t.Error("窗口失败率达到阈值应熔断")
	}

	// 熔断时清空窗口，恢复后从干净状态统计。
	st := r.Snapshot()["m"]
	if st.RateSamples != 0 || st.FailureRate != 0 {
		t.Errorf("熔断后窗口应清空: %+v", st)
	}
}

func TestFailureRateBelowThreshold(t *testing.T) {
	cfg := testConfig()
	cfg.FailureThreshold = 100
	cfg.TimeoutThreshold = 100
	cfg.FailureRateThreshold = 0.75
	r := NewWith(cfg)

	r.RecordFailure("m", base)
	r.RecordFailure("m", base)
	r.RecordSuccess("m", time.Second)
	r.RecordSuccess("m", time.Second)
	if !r.Healthy("m", base) {
		t.Error("失败率 50% 低于阈值 75%，不应熔断")
	}
	if got := r.Snapshot()["m"].FailureRate; got != 0.5 {
		t.Errorf("失败率 = %v，期望 0.5", got)
	}
}

func TestFailureRateDisabled(t *testing.T) {
	cfg := testConfig()
	cfg.FailureThreshold = 100
	cfg.TimeoutThreshold = 100
	cfg.FailureRateThreshold = 0
	r := NewWith(cfg)
	for i := 0; i < 10; i++ {
		r.RecordFailure("m", base)
	}
	if !r.Healthy("m", base) {
		t.Error("失败率信号关闭时不应因此熔断")
	}
}

func TestWindowSlides(t *testing.T) {
	cfg := testConfig()
	cfg.FailureThreshold = 100
	cfg.TimeoutThreshold = 100
	cfg.FailureRateThreshold = 0.5
	r := NewWith(cfg)

	// 样本不足最小样本数时，即使全是失败也不按失败率熔断。
	r.RecordFailure("m", base)
	r.RecordFailure("m", base)
	r.RecordFailure("m", base)
	if !r.Healthy("m", base) {
		t.Fatal("3 败 0 胜、样本数 3 不足 4，不应熔断")
	}
	// 第 4 个样本是成功：窗口内 3 败 1 胜，但失败率只在记录失败时判定，
	// 一次成功不应触发熔断。
	r.RecordSuccess("m", time.Second)
	if !r.Healthy("m", base) {
		t.Fatal("失败率只在记录失败时判定，成功不应触发熔断")
	}
	// 继续成功：最旧的失败被滑出窗口，失败率随之下降。
	for i := 0; i < 3; i++ {
		r.RecordSuccess("m", time.Second)
	}
	st := r.Snapshot()["m"]
	if st.RateSamples != 4 {
		t.Errorf("窗口样本数 = %d，期望 4（滑动窗口不丢弃最近样本）", st.RateSamples)
	}
	if st.FailureRate != 0 {
		t.Errorf("失败率 = %v，期望 0（最旧的失败已滑出）", st.FailureRate)
	}
}

func TestWindowShrinkKeepsRecent(t *testing.T) {
	cfg := testConfig()
	cfg.FailureThreshold = 100
	cfg.TimeoutThreshold = 100
	r := NewWith(cfg)
	r.RecordFailure("m", base)
	r.RecordSuccess("m", time.Second)
	r.RecordSuccess("m", time.Second)
	r.RecordSuccess("m", time.Second) // 1 败 3 胜

	cfg.FailureRateWindow = 2 // 热变更：窗口缩到 2
	r.SetConfig(cfg)
	r.RecordFailure("m", base) // 触发 push：保留最近 2 个（胜、胜）再写入败
	st := r.Snapshot()["m"]
	if st.RateSamples != 2 || st.FailureRate != 0.5 {
		t.Errorf("缩窗后 = 样本 %d 失败率 %v，期望 2 / 0.5", st.RateSamples, st.FailureRate)
	}
}

func TestLatencyP95AndWindow(t *testing.T) {
	r := newTestRegistry() // 延迟窗口 5
	for i := 1; i <= 5; i++ {
		r.RecordSuccess("m", time.Duration(i)*time.Millisecond)
	}
	if got := r.LatencyP95("m"); got != 5*time.Millisecond {
		t.Errorf("P95 = %v，期望 5ms", got)
	}
	if got := r.Snapshot()["m"].Samples; got != 5 {
		t.Errorf("样本数 = %d，期望 5", got)
	}
	if got := r.LatencyP95("unknown"); got != 0 {
		t.Errorf("无样本时 P95 = %v，期望 0", got)
	}
}

func TestSetConfigKeepsState(t *testing.T) {
	r := newTestRegistry()
	r.RecordFailure("m", base)
	r.RecordFailure("m", base)

	cfg := testConfig()
	cfg.FailureThreshold = 2
	r.SetConfig(cfg)
	if !r.Healthy("m", base) {
		t.Error("热更新参数后已有状态应保留，并按新阈值判定")
	}
	r.RecordFailure("m", base)
	if r.Healthy("m", base) {
		t.Error("按新阈值应熔断")
	}
}

func TestModelsAreIndependent(t *testing.T) {
	r := newTestRegistry()
	for i := 0; i < 3; i++ {
		r.RecordFailure("a", base)
	}
	if !r.Healthy("b", base) {
		t.Error("模型 a 熔断不应影响模型 b")
	}
}

func TestConcurrentAccess(t *testing.T) {
	r := New()
	var wg sync.WaitGroup
	for i := 0; i < 100; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			model := fmt.Sprintf("m%d", i%4)
			now := base.Add(time.Duration(i) * time.Second)
			if r.Admit(model, now) {
				if i%3 == 0 {
					r.RecordFailure(model, now)
				} else {
					r.RecordSuccess(model, time.Second)
				}
			}
			r.Healthy(model, now)
			r.LatencyP95(model)
			r.Snapshot()
		}(i)
	}
	wg.Wait()
}
