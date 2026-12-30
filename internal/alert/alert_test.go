package alert

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/myhfw003/large-model-routing-gateway/internal/config"
)

func TestNotifyDisabledWithoutWebhook(t *testing.T) {
	n := New(func() config.AlertsConfig { return config.AlertsConfig{} })
	if n.Notify(Event{Event: "quota_exhausted", Plan: "p"}) {
		t.Fatal("未配置 webhook_url 时不应发送")
	}
}

func TestNotifyDeduplicatesWithinMinInterval(t *testing.T) {
	var mu sync.Mutex
	var got []Event
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var ev Event
		if err := json.NewDecoder(r.Body).Decode(&ev); err != nil {
			t.Errorf("解码告警失败: %v", err)
		}
		mu.Lock()
		got = append(got, ev)
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	n := New(func() config.AlertsConfig {
		return config.AlertsConfig{WebhookURL: srv.URL, MinInterval: config.Duration(time.Minute)}
	})
	n.now = func() time.Time { return now }
	ev := Event{Event: "quota_low", Plan: "opencode_go", Message: "剩余 10%"}
	if !n.Notify(ev) {
		t.Fatal("首次告警应发送")
	}
	if n.Notify(ev) {
		t.Fatal("min_interval 内的重复告警应被去重")
	}
	now = now.Add(61 * time.Second)
	if !n.Notify(ev) {
		t.Fatal("超过 min_interval 后应再次发送")
	}
	n.Wait()
	mu.Lock()
	defer mu.Unlock()
	if len(got) != 2 {
		t.Fatalf("应收到 2 条告警，实际 %d", len(got))
	}
	if got[0].Text == "" || got[0].Time == "" || got[0].Severity == "" {
		t.Errorf("告警缺少默认字段: %+v", got[0])
	}
}
