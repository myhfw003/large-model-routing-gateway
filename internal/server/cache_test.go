package server

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/myhfw003/large-model-routing-gateway/internal/cache"
	"github.com/myhfw003/large-model-routing-gateway/internal/config"
)

func cacheConfig(upstreamURL string) *config.Config {
	cfg := testConfig(upstreamURL)
	cfg.Cache.L1Exact = config.L1Config{Enabled: true, TTL: config.Duration(time.Hour)}
	return cfg
}

func TestL1CacheHitAndMiss(t *testing.T) {
	var calls atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"OK"},"finish_reason":"stop"}],
		  "usage":{"prompt_tokens":5,"completion_tokens":1,"total_tokens":6}}`)
	}))
	defer up.Close()

	cfg := cacheConfig(up.URL)
	srv, _, logPath := newServer(t, cfg)
	srv.cache = cache.NewMemory(0, 0)

	first := postChat(t, srv.Handler(), basicBody, "sk-test", nil)
	if first.Code != http.StatusOK {
		t.Fatalf("首个请求状态码 = %d", first.Code)
	}
	if got := first.Header().Get("X-GW-Cache"); got != "miss" {
		t.Errorf("首次 X-GW-Cache = %q，期望 miss", got)
	}

	second := postChat(t, srv.Handler(), basicBody, "sk-test", nil)
	if second.Code != http.StatusOK {
		t.Fatalf("第二个请求状态码 = %d", second.Code)
	}
	if got := second.Header().Get("X-GW-Cache"); got != "hit" {
		t.Errorf("第二次 X-GW-Cache = %q，期望 hit", got)
	}
	if second.Body.String() != first.Body.String() {
		t.Errorf("缓存响应体不一致")
	}
	if calls.Load() != 1 {
		t.Errorf("上游调用次数 = %d，期望 1", calls.Load())
	}
	if second.Header().Get("X-GW-Decision") == "" {
		t.Error("缓存命中应回放决策头")
	}

	// 不同请求体不得命中。
	other := postChat(t, srv.Handler(), `{"model":"auto","messages":[{"role":"user","content":"另一个问题"}]}`, "sk-test", nil)
	if other.Header().Get("X-GW-Cache") != "miss" {
		t.Errorf("不同请求 X-GW-Cache = %q，期望 miss", other.Header().Get("X-GW-Cache"))
	}

	// X-GW-Cache: off 绕过缓存。
	third := postChat(t, srv.Handler(), basicBody, "sk-test", map[string]string{"X-GW-Cache": "off"})
	if third.Header().Get("X-GW-Cache") != "" {
		t.Errorf("X-GW-Cache off 不应写缓存头，实际 %q", third.Header().Get("X-GW-Cache"))
	}
	if calls.Load() != 3 {
		t.Errorf("绕过缓存后上游调用次数 = %d，期望 3", calls.Load())
	}

	data, err := readFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `"cache_hit":true`) {
		t.Error("决策日志应记录缓存命中")
	}
	if !strings.Contains(string(data), `"prefix_hash"`) {
		t.Error("决策日志应记录 prefix_hash")
	}
}

func TestL1CacheSkipsStream(t *testing.T) {
	var calls atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"OK\"},\"finish_reason\":\"stop\"}]}\n\n")
		io.WriteString(w, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":1,\"completion_tokens\":1,\"total_tokens\":2}}\n\n")
		io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer up.Close()

	cfg := cacheConfig(up.URL)
	srv, _, _ := newServer(t, cfg)
	srv.cache = cache.NewMemory(0, 0)

	body := `{"model":"auto","stream":true,"messages":[{"role":"user","content":"你好"}]}`
	for i := 0; i < 2; i++ {
		rec := postChat(t, srv.Handler(), body, "sk-test", nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("流式请求状态码 = %d", rec.Code)
		}
		if rec.Header().Get("X-GW-Cache") == "hit" {
			t.Error("流式请求不应命中 L1 缓存")
		}
	}
	if calls.Load() != 2 {
		t.Errorf("上游调用次数 = %d，期望 2", calls.Load())
	}
}

func readFile(path string) ([]byte, error) {
	return os.ReadFile(path)
}
