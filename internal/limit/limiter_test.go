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

// 日/周 token 预算：都通过才计入；超了拒；过零点/过周自动重置。
func TestAllowBudgets(t *testing.T) {
	l := New()
	now := time.Date(2026, 12, 28, 10, 0, 0, 0, time.Local)
	if d, _, _ := l.AllowBudgets("k", 1000, 0, 600, now); d != "" {
		t.Fatalf("首笔 600 应通过，实际被拒: %s", d)
	}
	if d, used, _ := l.AllowBudgets("k", 1000, 0, 500, now.Add(time.Minute)); d != "day" {
		t.Fatalf("累计 1100 超日预算应拒，实际 %q（已用 %d）", d, used)
	}
	// 周预算也要同时判断，且未通过时不计入日预算。
	if d, _, w := l.AllowBudgets("k", 1000, 800, 300, now.Add(2*time.Minute)); d != "week" {
		t.Fatalf("累计日 900 通过但周 900>800 应拒周预算，实际 %q（周已用 %d）", d, w)
	}
	if d, used, _ := l.AllowBudgets("k", 1000, 0, 400, now.Add(3*time.Minute)); d != "" || used != 600 {
		t.Fatalf("被拒的请求不应计入日预算: denied=%q used=%d", d, used)
	}
	// 同一客户端+agent 的另一个 key 互不影响。
	if d, _, _ := l.AllowBudgets("k2", 1000, 0, 900, now); d != "" {
		t.Fatalf("不同键不应共用预算: %s", d)
	}
	// 第二天零点后日预算重置，但周预算仍然累加。
	next := time.Date(2026, 12, 29, 0, 0, 1, 0, time.Local)
	if d, used, _ := l.AllowBudgets("k", 1000, 0, 900, next); d != "" || used != 0 {
		t.Fatalf("过零点日预算应重置: denied=%q used=%d", d, used)
	}
	if d, _, w := l.AllowBudgets("k", 0, 1000, 200, next.Add(time.Minute)); d != "week" || w < 1000 {
		t.Fatalf("周预算应跨天累加: denied=%q weekUsed=%d", d, w)
	}
	// 下周一零点后周预算重置。
	nextWeek := time.Date(2027, 1, 4, 0, 0, 1, 0, time.Local)
	if d, _, w := l.AllowBudgets("k", 0, 1000, 200, nextWeek); d != "" || w != 0 {
		t.Fatalf("过周一零点周预算应重置: denied=%q weekUsed=%d", d, w)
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
