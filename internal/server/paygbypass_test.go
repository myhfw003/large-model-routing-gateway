package server

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/myhfw003/large-model-routing-gateway/internal/config"
	"github.com/myhfw003/large-model-routing-gateway/internal/quota"
)

// TestPaygBypassLifecycle 验证临时按量兜底开关的状态机。
func TestPaygBypassLifecycle(t *testing.T) {
	p := newPaygBypass()
	if p.Active() {
		t.Fatal("初始状态应为关闭")
	}
	p.Enable(0)
	if !p.Active() {
		t.Fatal("Enable 后应为打开")
	}
	on, until, remaining := p.Status()
	if !on || until.IsZero() || remaining <= 0 {
		t.Errorf("状态 = on=%v until=%v remaining=%v", on, until, remaining)
	}
	p.Disable()
	if p.Active() {
		t.Fatal("Disable 后应为关闭")
	}
}

// TestPaygBypassExpires 验证到期自动失效。
func TestPaygBypassExpires(t *testing.T) {
	p := newPaygBypass()
	now := time.Now()
	p.now = func() time.Time { return now }
	p.Enable(30 * time.Minute)
	if !p.Active() {
		t.Fatal("刚打开时应生效")
	}
	now = now.Add(31 * time.Minute)
	if p.Active() {
		t.Fatal("到期后应自动失效")
	}
}

// TestPaygBypassDefaultTTL 验证默认时长是 2 小时。
func TestPaygBypassDefaultTTL(t *testing.T) {
	p := newPaygBypass()
	now := time.Now()
	p.now = func() time.Time { return now }
	p.Enable(0)
	_, until, remaining := p.Status()
	if remaining != DefaultPaygTTL {
		t.Errorf("默认剩余时长 = %v，期望 %v", remaining, DefaultPaygTTL)
	}
	if until.Sub(now) != DefaultPaygTTL {
		t.Errorf("到期时间 = %v，期望 %v", until.Sub(now), DefaultPaygTTL)
	}
}

// TestPaygBypassAutoClosesWhenSubscriptionRecovers 验证额度恢复后临时开关自动关闭。
//
// 用户开这个开关是为了「额度用尽时别中断」，额度一恢复就没理由继续放行按量，
// 网关应当自己把开关关掉。
func TestPaygBypassAutoClosesWhenSubscriptionRecovers(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"OK"},"finish_reason":"stop"}],
		  "usage":{"prompt_tokens":8,"completion_tokens":2,"total_tokens":10}}`)
	}))
	defer up.Close()

	srv, _ := newPaygServer(t, paygConfig(up.URL, config.SubscriptionExhaustedRoute))
	srv.payg.Enable(0)
	if !srv.payg.Active() {
		t.Fatal("开关应已打开")
	}

	// 给套餐写入一份充足的余量快照：订阅模型重新可用。
	srv.quota.ApplySnapshot(context.Background(), "minimax_tokenplan_max", quota.Snapshot{
		PctRemaining: 80, WeeklyPct: 100, SyncedAt: time.Now(),
	})

	rec := postChat(t, srv.Handler(), basicBody, "sk-test", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d，期望 200；body=%s", rec.Code, rec.Body.String())
	}
	if srv.payg.Active() {
		t.Error("订阅额度恢复后，临时按量开关应自动关闭")
	}
}
