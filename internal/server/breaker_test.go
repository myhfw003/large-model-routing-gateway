package server

import (
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// failingUpstream 让指定模型持续失败，其余模型成功。
type failingUpstream struct {
	mu     sync.Mutex
	calls  map[string]int
	broken string
	server *httptest.Server
}

func newFailingUpstream(t *testing.T, broken string) *failingUpstream {
	u := &failingUpstream{calls: map[string]int{}, broken: broken}
	u.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Model string `json:"model"`
		}
		_ = json.NewDecoder(r.Body).Decode(&in)
		u.mu.Lock()
		u.calls[in.Model]++
		u.mu.Unlock()
		if in.Model == u.broken {
			w.WriteHeader(http.StatusInternalServerError)
			io.WriteString(w, `{"error":"boom"}`)
			return
		}
		io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"OK"},"finish_reason":"stop"}],
		  "usage":{"prompt_tokens":8,"completion_tokens":2,"total_tokens":10}}`)
	}))
	t.Cleanup(u.server.Close)
	return u
}

func (u *failingUpstream) count(model string) int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.calls[model]
}

func decisionModel(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	raw, err := base64.StdEncoding.DecodeString(rec.Header().Get("X-GW-Decision"))
	if err != nil {
		t.Fatalf("X-GW-Decision: %v", err)
	}
	var d struct {
		Model string `json:"model"`
	}
	if err := json.Unmarshal(raw, &d); err != nil {
		t.Fatalf("X-GW-Decision 不是 JSON: %v", err)
	}
	return d.Model
}

// TestBreakerOpensAndRoutesAround 验证连续失败后模型被硬过滤排除（§5.3 第 3 条），
// 后续请求直接选可用候选，不再对故障渠道发起调用。
func TestBreakerOpensAndRoutesAround(t *testing.T) {
	up := newFailingUpstream(t, "model-a")
	srv, _, _ := newServer(t, testConfig(up.server.URL))

	// 默认参数：连续 5 次失败熔断。每次失败都通过兜底链切到 model-b。
	for i := 0; i < 5; i++ {
		rec := postChat(t, srv.Handler(), basicBody, "sk-test", nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("第 %d 次请求状态码 = %d，body=%s", i+1, rec.Code, rec.Body.String())
		}
		if got := rec.Header().Get("X-GW-Attempt"); got != "2" {
			t.Fatalf("第 %d 次请求 X-GW-Attempt = %q，期望兜底 2 次", i+1, got)
		}
	}
	if got := up.count("model-a"); got != 5 {
		t.Fatalf("model-a 调用数 = %d，期望 5", got)
	}
	if srv.health.Healthy("model-a", nowFunc()) {
		t.Fatal("连续 5 次失败后 model-a 应熔断")
	}

	// 熔断后：硬过滤直接排除 model-a，只调用 model-b 一次。
	// 落选原因属于完整决策，要客户端显式要求（X-GW-Trace）才看得到。
	rec := postChat(t, srv.Handler(), basicBody, "sk-test", map[string]string{"X-GW-Trace": "1"})
	if rec.Code != http.StatusOK {
		t.Fatalf("熔断后状态码 = %d，body=%s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("X-GW-Attempt"); got != "1" {
		t.Errorf("X-GW-Attempt = %q，期望 1（不再尝试故障模型）", got)
	}
	if got := decisionModel(t, rec); got != "model-b" {
		t.Errorf("决策模型 = %q，期望 model-b", got)
	}
	if got := up.count("model-a"); got != 5 {
		t.Errorf("熔断后不应再调用 model-a，实际 %d 次", got)
	}
	if got := up.count("model-b"); got != 6 {
		t.Errorf("model-b 调用数 = %d，期望 6", got)
	}

	// 决策里记录 model-a 的落选原因。
	raw, _ := base64.StdEncoding.DecodeString(rec.Header().Get("X-GW-Decision"))
	if !strings.Contains(string(raw), "熔断打开") {
		t.Errorf("决策未记录熔断原因: %s", raw)
	}
}

// TestBreakerStreamFailover 验证流式请求在首包前失败同样触发兜底与计数。
func TestBreakerStreamFailover(t *testing.T) {
	up := newFailingUpstream(t, "model-a")
	srv, _, _ := newServer(t, testConfig(up.server.URL))

	body := `{"model":"auto","stream":true,"messages":[{"role":"user","content":"你好"}]}`
	rec := postChat(t, srv.Handler(), body, "sk-test", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d，body=%s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("X-GW-Attempt"); got != "2" {
		t.Errorf("X-GW-Attempt = %q，期望 2", got)
	}
	if srv.health.Snapshot()["model-a"].ConsecutiveFailures != 1 {
		t.Errorf("model-a 连续失败 = %d，期望 1", srv.health.Snapshot()["model-a"].ConsecutiveFailures)
	}
}

// nowFunc 返回当前时间，供测试直接查询熔断状态。
func nowFunc() time.Time { return time.Now() }
