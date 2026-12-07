package limit

import (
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
