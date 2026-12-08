package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/myhfw003/large-model-routing-gateway/internal/config"
	"github.com/myhfw003/large-model-routing-gateway/internal/health"
	"github.com/myhfw003/large-model-routing-gateway/internal/identity"
	"github.com/myhfw003/large-model-routing-gateway/internal/protocol/responses"
	"github.com/myhfw003/large-model-routing-gateway/internal/provider"
	"github.com/myhfw003/large-model-routing-gateway/internal/tasks"
)

// deferredConfig 是分时段调度的测试配置：高峰时段覆盖整天，便于用 srv.now 控制峰谷。
func deferredConfig(upstreamURL string) *config.Config {
	cfg := testConfig(upstreamURL)
	cfg.Pricing.PeakHours = "daily 00:00-23:59 UTC"
	cfg.Scheduling = config.SchedulingConfig{
		Enabled:      true,
		Workers:      2,
		MaxQueue:     10,
		TaskTTL:      config.Duration(168 * time.Hour),
		PollInterval: config.Duration(time.Second),
		MaxTaskBytes: 1 << 20,
	}
	cfg.Server.APIKeys = append(cfg.Server.APIKeys, config.APIKey{Name: "other", Env: "GW_KEY_OTHER"})
	return cfg
}

func newDeferredServer(t *testing.T, cfg *config.Config) (*Server, *tasks.MemoryStore) {
	t.Helper()
	env := envFor(map[string]string{
		"GW_KEY": "sk-test", "GW_KEY_OTHER": "sk-other", "DS_KEY": "upstream-key",
	})
	kr, _, err := identity.NewKeyRing(cfg, env)
	if err != nil {
		t.Fatalf("NewKeyRing: %v", err)
	}
	reg, _ := provider.NewRegistry(cfg, env)
	store := tasks.NewMemoryStore()
	srv, err := New(Deps{
		Config:    config.NewStore(cfg),
		Keys:      kr,
		Providers: reg,
		Health:    health.New(),
		Responses: responses.NewMemoryStore(),
		TaskStore: store,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return srv, store
}

// dayTimes 返回今天的固定高峰与空闲时刻（UTC）。
func dayTimes() (peak, offPeak time.Time) {
	now := time.Now().UTC()
	peak = time.Date(now.Year(), now.Month(), now.Day(), 12, 0, 0, 0, time.UTC)
	offPeak = time.Date(now.Year(), now.Month(), now.Day(), 23, 59, 30, 0, time.UTC)
	return peak, offPeak
}

func doGet(t *testing.T, h http.Handler, path, key string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	req.Header.Set("Authorization", "Bearer "+key)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestDeferredEnqueuePollAndExecute(t *testing.T) {
	up := newShadowUpstream(t)
	srv, store := newDeferredServer(t, deferredConfig(up.server.URL))
	peak, offPeak := dayTimes()
	srv.now = func() time.Time { return peak }

	rec := postChat(t, srv.Handler(), basicBody, "sk-test", map[string]string{"X-GW-Deferrable": "true"})
	if rec.Code != http.StatusAccepted {
		t.Fatalf("状态码 = %d，期望 202；body=%s", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("X-GW-Deferred") != "true" {
		t.Errorf("X-GW-Deferred = %q", rec.Header().Get("X-GW-Deferred"))
	}
	var created deferredView
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatalf("202 响应不是 JSON: %v", err)
	}
	if created.ID == "" || created.Status != tasks.StatusQueued || created.PollURL != taskPollPath(created.ID) {
		t.Fatalf("202 响应 = %+v", created)
	}
	if got := rec.Header().Get("Location"); got != taskPollPath(created.ID) {
		t.Errorf("Location = %q", got)
	}
	if up.total() != 0 {
		t.Errorf("排队阶段不应调用上游，实际 %v", up.calls)
	}
	if store.QueueLen() != 1 {
		t.Errorf("队列长度 = %d", store.QueueLen())
	}

	// 排队中轮询返回 202。
	poll := doGet(t, srv.Handler(), taskPollPath(created.ID), "sk-test")
	if poll.Code != http.StatusAccepted {
		t.Fatalf("轮询状态码 = %d，期望 202；body=%s", poll.Code, poll.Body.String())
	}
	var pending deferredView
	_ = json.Unmarshal(poll.Body.Bytes(), &pending)
	if pending.Status != tasks.StatusQueued {
		t.Errorf("轮询状态 = %q", pending.Status)
	}

	// 高峰时段不执行。
	if n := srv.DrainDeferredOnce(context.Background()); n != 0 {
		t.Fatalf("高峰时段不应执行任务，实际启动 %d 个", n)
	}

	// 空闲时段执行。
	srv.now = func() time.Time { return offPeak }
	if n := srv.DrainDeferredOnce(context.Background()); n != 1 {
		t.Fatalf("空闲时段应执行 1 个任务，实际 %d", n)
	}
	if up.total() != 1 {
		t.Errorf("上游调用数 = %d，期望 1", up.total())
	}

	done := doGet(t, srv.Handler(), taskPollPath(created.ID), "sk-test")
	if done.Code != http.StatusOK {
		t.Fatalf("完成后轮询状态码 = %d，body=%s", done.Code, done.Body.String())
	}
	if !strings.Contains(done.Body.String(), `"content":"L"`) {
		t.Errorf("回放结果 = %s", done.Body.String())
	}
	if done.Header().Get("X-GW-Decision") == "" {
		t.Error("回放结果应带 X-GW-Decision")
	}
	if done.Header().Get("X-GW-Deferred") != "done" {
		t.Errorf("X-GW-Deferred = %q", done.Header().Get("X-GW-Deferred"))
	}

	// 队列已清空。
	if n := srv.DrainDeferredOnce(context.Background()); n != 0 {
		t.Errorf("队列已空，仍启动 %d 个任务", n)
	}
}

func TestDeferredClientIsolation(t *testing.T) {
	up := newShadowUpstream(t)
	srv, _ := newDeferredServer(t, deferredConfig(up.server.URL))
	peak, _ := dayTimes()
	srv.now = func() time.Time { return peak }

	rec := postChat(t, srv.Handler(), basicBody, "sk-test", map[string]string{"X-GW-Deferrable": "true"})
	if rec.Code != http.StatusAccepted {
		t.Fatalf("状态码 = %d", rec.Code)
	}
	var created deferredView
	_ = json.Unmarshal(rec.Body.Bytes(), &created)

	// 其他虚拟 Key 轮询同一任务必须 404，防止跨 client 读结果（§4.14）。
	poll := doGet(t, srv.Handler(), taskPollPath(created.ID), "sk-other")
	if poll.Code != http.StatusNotFound {
		t.Errorf("其他 client 轮询状态码 = %d，期望 404", poll.Code)
	}
	// 不存在的任务。
	poll = doGet(t, srv.Handler(), taskPollPath("task_missing"), "sk-test")
	if poll.Code != http.StatusNotFound {
		t.Errorf("不存在的任务状态码 = %d，期望 404", poll.Code)
	}
}

func TestDeferredQueueFull(t *testing.T) {
	up := newShadowUpstream(t)
	cfg := deferredConfig(up.server.URL)
	cfg.Scheduling.MaxQueue = 1
	srv, _ := newDeferredServer(t, cfg)
	peak, _ := dayTimes()
	srv.now = func() time.Time { return peak }

	if rec := postChat(t, srv.Handler(), basicBody, "sk-test",
		map[string]string{"X-GW-Deferrable": "true"}); rec.Code != http.StatusAccepted {
		t.Fatalf("首个请求状态码 = %d", rec.Code)
	}
	rec := postChat(t, srv.Handler(), basicBody, "sk-test", map[string]string{"X-GW-Deferrable": "true"})
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("队列满状态码 = %d，期望 503；body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "deferral_queue_full") {
		t.Errorf("错误码 = %s", rec.Body.String())
	}
	if up.total() != 0 {
		t.Error("队列满时不应调用上游")
	}
}

func TestDeferredBodyTooLargeExecutesNormally(t *testing.T) {
	up := newShadowUpstream(t)
	cfg := deferredConfig(up.server.URL)
	cfg.Scheduling.MaxTaskBytes = 10
	srv, _ := newDeferredServer(t, cfg)
	peak, _ := dayTimes()
	srv.now = func() time.Time { return peak }

	rec := postChat(t, srv.Handler(), basicBody, "sk-test", map[string]string{"X-GW-Deferrable": "true"})
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d，期望 200；body=%s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("X-GW-Deferred"); got != deferSkipBodyTooLarge {
		t.Errorf("X-GW-Deferred = %q，期望 %q", got, deferSkipBodyTooLarge)
	}
	if up.total() != 1 {
		t.Errorf("上游调用数 = %d，期望 1", up.total())
	}
}

func TestDeferredStreamExecutesNormally(t *testing.T) {
	up := newShadowUpstream(t)
	srv, _ := newDeferredServer(t, deferredConfig(up.server.URL))
	peak, _ := dayTimes()
	srv.now = func() time.Time { return peak }

	body := `{"model":"auto","stream":true,"messages":[{"role":"user","content":"只回复 OK"}]}`
	rec := postChat(t, srv.Handler(), body, "sk-test", map[string]string{"X-GW-Deferrable": "true"})
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d，期望 200；body=%s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("X-GW-Deferred"); got != deferSkipStream {
		t.Errorf("X-GW-Deferred = %q，期望 %q", got, deferSkipStream)
	}
	if !strings.Contains(rec.Body.String(), "data: [DONE]") {
		t.Errorf("流式响应不完整: %s", rec.Body.String())
	}
}

func TestDeferredOffPeakExecutesNormally(t *testing.T) {
	up := newShadowUpstream(t)
	srv, _ := newDeferredServer(t, deferredConfig(up.server.URL))
	_, offPeak := dayTimes()
	srv.now = func() time.Time { return offPeak }

	rec := postChat(t, srv.Handler(), basicBody, "sk-test", map[string]string{"X-GW-Deferrable": "true"})
	if rec.Code != http.StatusOK {
		t.Fatalf("空闲时段状态码 = %d，期望 200；body=%s", rec.Code, rec.Body.String())
	}
	if up.total() != 1 {
		t.Errorf("上游调用数 = %d，期望 1", up.total())
	}
}

func TestDeferredDisabled(t *testing.T) {
	up := newShadowUpstream(t)
	cfg := deferredConfig(up.server.URL)
	cfg.Scheduling.Enabled = false
	srv, _ := newDeferredServer(t, cfg)
	peak, _ := dayTimes()
	srv.now = func() time.Time { return peak }

	rec := postChat(t, srv.Handler(), basicBody, "sk-test", map[string]string{"X-GW-Deferrable": "true"})
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d，期望 200", rec.Code)
	}
	if up.total() != 1 {
		t.Errorf("上游调用数 = %d，期望 1", up.total())
	}
}

func TestDeferredMessagesProtocol(t *testing.T) {
	up := newShadowUpstream(t)
	srv, _ := newDeferredServer(t, deferredConfig(up.server.URL))
	cfg := srv.cfg.Get()
	cfg.Protocols.AnthropicMessages = config.MessagesSwitch{Enabled: true, Version: "2023-06-01"}
	peak, offPeak := dayTimes()
	srv.now = func() time.Time { return peak }

	body := `{"model":"auto","max_tokens":64,"messages":[{"role":"user","content":"只回复 OK"}]}`
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-api-key", "sk-test")
	req.Header.Set("anthropic-version", "2023-06-01")
	req.Header.Set("X-GW-Deferrable", "true")
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("状态码 = %d，期望 202；body=%s", rec.Code, rec.Body.String())
	}
	var created deferredView
	_ = json.Unmarshal(rec.Body.Bytes(), &created)

	srv.now = func() time.Time { return offPeak }
	if n := srv.DrainDeferredOnce(context.Background()); n != 1 {
		t.Fatalf("应执行 1 个任务，实际 %d", n)
	}

	done := doGet(t, srv.Handler(), taskPollPath(created.ID), "sk-test")
	if done.Code != http.StatusOK {
		t.Fatalf("轮询状态码 = %d，body=%s", done.Code, done.Body.String())
	}
	// 回放走 Anthropic 编码，结果是 message 对象而不是 OpenAI 的 choices。
	if !strings.Contains(done.Body.String(), `"type":"message"`) {
		t.Errorf("回放结果应为 Anthropic 形状: %s", done.Body.String())
	}
	if up.total() != 1 {
		t.Errorf("上游调用数 = %d，期望 1", up.total())
	}
}
