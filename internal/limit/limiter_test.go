package limit

import (
	"context"
	"sync"
	"testing"
	"time"
)

func TestRPMWindow(t *testing.T) {
	l := New()
	now := time.Now()
	if !l.AllowRequests("k", 2, now) || !l.AllowRequests("k", 2, now) {
		t.Fatal("前两次应放行")
	}
	if l.AllowRequests("k", 2, now.Add(time.Second)) {
		t.Fatal("第三次应被拒绝")
	}
	if !l.AllowRequests("k", 2, now.Add(61*time.Second)) {
		t.Fatal("窗口滑过后应放行")
	}
	if !l.AllowRequests("other", 2, now) {
		t.Fatal("不同 key 不应互相影响")
	}
}

func TestTPMWindow(t *testing.T) {
	l := New()
	now := time.Now()
	if !l.AllowTokens("k", 100, 60, now) {
		t.Fatal("60 token 应放行")
	}
	if l.AllowTokens("k", 100, 50, now) {
		t.Fatal("累计 110 超过 100 应拒绝")
	}
	if !l.AllowTokens("k", 100, 40, now.Add(61*time.Second)) {
		t.Fatal("窗口滑过后应放行")
	}
}

func TestConcurrency(t *testing.T) {
	l := New()
	release, ok := l.Acquire("k", 1, 2)
	if !ok {
		t.Fatal("首次 acquire 应成功")
	}
	if _, ok := l.Acquire("k", 1, 2); ok {
		t.Fatal("同 key 超过 per-agent 并发应拒绝")
	}
	release2, ok := l.Acquire("other", 1, 2)
	if !ok {
		t.Fatal("不同 key 应能占用另一个槽位")
	}
	release()
	release()
	release2()
	if _, ok := l.Acquire("k", 1, 2); !ok {
		t.Fatal("释放后应能再次 acquire")
	}
}

func TestGlobalConcurrency(t *testing.T) {
	l := New()
	r1, ok := l.Acquire("a", 10, 1)
	if !ok {
		t.Fatal("首个应成功")
	}
	if _, ok := l.Acquire("b", 10, 1); ok {
		t.Fatal("全局并发已满应拒绝")
	}
	r1()
	if _, ok := l.Acquire("b", 10, 1); !ok {
		t.Fatal("释放后应成功")
	}
}

func TestConcurrentSafety(t *testing.T) {
	l := New()
	var wg sync.WaitGroup
	for i := 0; i < 100; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			release, ok := l.Acquire("k", 100, 100)
			if !ok {
				t.Error("并发上限内不应拒绝")
				return
			}
			l.AllowRequests("k", 1000, time.Now())
			l.AllowTokens("k", 1_000_000, 10, time.Now())
			release()
		}()
	}
	wg.Wait()
}

// 日/周 token 预算：预留 + 结算；超了拒；过零点/过周自动重置。
func TestReserveBudgetAndSettle(t *testing.T) {
	l := New()
	now := time.Date(2026, 12, 28, 10, 0, 0, 0, time.Local) // 周一
	lim := BudgetLimits{DailyTokens: 1000, WeeklyTokens: 800}

	if res := l.ReserveBudget("r1", "k", lim, 600, 0, now); !res.Allowed {
		t.Fatalf("首笔 600 应通过，实际被拒: %+v", res)
	}
	// 在途预留也算占用：600 + 500 > 1000，拒绝且不计入。
	if res := l.ReserveBudget("r2", "k", lim, 500, 0, now.Add(time.Minute)); res.Allowed || res.Period != "day" || res.Kind != "tokens" {
		t.Fatalf("在途 + 新请求超日预算应拒 day/tokens，实际 %+v", res)
	}
	// 结算用真实用量：r1 实际只用了 200，释放多余的 400。
	l.SettleBudget("r1", 200, 0)
	if st := l.BudgetUsed("k", now.Add(2*time.Minute)); st.DailyTokens != 200 {
		t.Fatalf("结算后日已用应为 200，实际 %d", st.DailyTokens)
	}
	// 日 400 + 500 = 900 未超日上限，但周 400 + 500 = 900 > 800 触发周预算。
	if res := l.ReserveBudget("r3", "k", lim, 200, 0, now.Add(2*time.Minute)); !res.Allowed {
		t.Fatalf("400 → 600 应通过，实际 %+v", res)
	}
	l.SettleBudget("r3", 200, 0)
	if res := l.ReserveBudget("r4", "k", lim, 500, 0, now.Add(3*time.Minute)); res.Allowed || res.Period != "week" {
		t.Fatalf("周累计 400+500 超周预算应拒 week，实际 %+v", res)
	}
	// 不同键互不影响。
	if res := l.ReserveBudget("r5", "k2", lim, 700, 0, now); !res.Allowed {
		t.Fatalf("不同键不应共用预算: %+v", res)
	}
	// 过零点日预算重置，周仍累加。
	next := time.Date(2026, 12, 29, 0, 0, 1, 0, time.Local)
	if st := l.BudgetUsed("k", next); st.DailyTokens != 0 || st.WeeklyTokens != 400 {
		t.Fatalf("过零点应只剩周 400，实际 %+v", st)
	}
	// 下周一零点周预算重置。
	nextWeek := time.Date(2027, 1, 4, 0, 0, 1, 0, time.Local)
	if st := l.BudgetUsed("k", nextWeek); st.DailyTokens != 0 || st.WeeklyTokens != 0 {
		t.Fatalf("过周一零点周预算应重置，实际 %+v", st)
	}
}

// 费用预算与 token 预算同时生效；被拒不计入。
func TestBudgetCostLimit(t *testing.T) {
	l := New()
	now := time.Date(2026, 12, 28, 10, 0, 0, 0, time.Local)
	lim := BudgetLimits{DailyCost: 1.5}
	if res := l.ReserveBudget("r1", "k", lim, 0, 0, now); !res.Allowed {
		t.Fatalf("空闲请求应通过: %+v", res)
	}
	l.SettleBudget("r1", 100, 1.2)
	res := l.ReserveBudget("r2", "k", lim, 0, 0.5, now.Add(time.Minute))
	if res.Allowed || res.Period != "day" || res.Kind != "cost" {
		t.Fatalf("费用 1.2+0.5 超 1.5 应拒 day/cost，实际 %+v", res)
	}
	if st := l.BudgetUsed("k", now.Add(time.Minute)); st.DailyCost != 1.2 {
		t.Fatalf("被拒请求不应计入费用，实际 %.2f", st.DailyCost)
	}
}

// 模型预算按 provider/model 汇总，检查不改变状态。
func TestModelBudget(t *testing.T) {
	l := New()
	now := time.Date(2026, 12, 28, 10, 0, 0, 0, time.Local)
	l.AddModelBudgetUsage("minimax/MiniMax-M4", 800, 0.8, now)
	lim := BudgetLimits{DailyTokens: 1000, DailyCost: 1.0}
	if res := l.CheckModelBudget("minimax/MiniMax-M4", lim, 100, now); !res.Allowed {
		t.Fatalf("800+100 <= 1000 应通过: %+v", res)
	}
	if res := l.CheckModelBudget("minimax/MiniMax-M4", lim, 300, now); res.Allowed || res.Period != "day" || res.Kind != "tokens" {
		t.Fatalf("800+300 > 1000 应拒: %+v", res)
	}
	if res := l.CheckModelBudget("minimax/MiniMax-M3.1-Flash", lim, 300, now); !res.Allowed {
		t.Fatalf("其他模型不应受影响: %+v", res)
	}
	// 检查不占用量。
	if st := l.ModelBudgetUsed("minimax/MiniMax-M4", now); st.DailyTokens != 800 {
		t.Fatalf("检查不应改变已用，实际 %d", st.DailyTokens)
	}
}

// 回填（重启恢复）：日/周分别记入，窗口切走后失效。
func TestSeedBudget(t *testing.T) {
	l := New()
	now := time.Date(2026, 12, 29, 10, 0, 0, 0, time.Local) // 周二
	l.SeedBudget("k", BudgetState{DailyTokens: 300, DailyCost: 0.3}, BudgetState{WeeklyTokens: 900, WeeklyCost: 0.9}, now)
	st := l.BudgetUsed("k", now)
	if st.DailyTokens != 300 || st.WeeklyTokens != 900 || st.DailyCost != 0.3 || st.WeeklyCost != 0.9 {
		t.Fatalf("回填后状态不对: %+v", st)
	}
	nextDay := time.Date(2026, 12, 30, 0, 0, 1, 0, time.Local)
	if st := l.BudgetUsed("k", nextDay); st.DailyTokens != 0 || st.WeeklyTokens != 900 {
		t.Fatalf("次日应只剩周用量: %+v", st)
	}
	l.SeedModelBudget("minimax/MiniMax-M4", BudgetState{DailyTokens: 500}, BudgetState{WeeklyTokens: 500}, now)
	if st := l.ModelBudgetUsed("minimax/MiniMax-M4", now); st.DailyTokens != 500 || st.WeeklyTokens != 500 {
		t.Fatalf("模型回填后状态不对: %+v", st)
	}
}

// 并发槽位满时排队等待：槽位释放后能拿到；等不到返回 false；ctx 取消立刻返回。
func TestAcquireWait(t *testing.T) {
	l := New()
	rel, ok := l.Acquire("k", 1, 0)
	if !ok {
		t.Fatal("首个槽位应能拿到")
	}
	if _, ok := l.AcquireWait(context.Background(), "k", 1, 0, 40*time.Millisecond); ok {
		t.Fatal("槽位未释放时等 40ms 应拿不到")
	}
	go func() { time.Sleep(30 * time.Millisecond); rel() }()
	if rel2, ok := l.AcquireWait(context.Background(), "k", 1, 0, time.Second); !ok {
		t.Fatal("槽位释放后排队应能拿到")
	} else {
		rel2()
	}
	held, _ := l.Acquire("k", 1, 0)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	start := time.Now()
	if _, ok := l.AcquireWait(ctx, "k", 1, 0, time.Second); ok {
		t.Fatal("ctx 取消应立刻放弃")
	}
	if time.Since(start) > 200*time.Millisecond {
		t.Fatal("ctx 取消应立刻返回，不应等满 wait")
	}
	held()
	rel()
}

// ModelTokensSince 只统计 since 之后（按发生时间）的模型用量。
func TestModelTokensSince(t *testing.T) {
	l := New()
	now := time.Date(2026, 12, 28, 15, 0, 0, 0, time.Local)
	l.AddModelBudgetUsage("minimax/MiniMax-M4", 100, 0, now.Add(-3*time.Hour))
	l.AddModelBudgetUsage("minimax/MiniMax-M4", 40, 0, now.Add(-10*time.Minute))
	since := now.Add(-time.Hour)
	if got := l.ModelTokensSince("minimax/MiniMax-M4", since, now); got != 40 {
		t.Errorf("时段内已用应为 40，实际 %d", got)
	}
	if got := l.ModelTokensSince("other/M4", since, now); got != 0 {
		t.Errorf("其他模型应为 0，实际 %d", got)
	}
}
