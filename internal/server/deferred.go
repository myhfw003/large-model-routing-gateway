package server

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/myhfw003/large-model-routing-gateway/internal/config"
	"github.com/myhfw003/large-model-routing-gateway/internal/identity"
	"github.com/myhfw003/large-model-routing-gateway/internal/protocol/ir"
	"github.com/myhfw003/large-model-routing-gateway/internal/tasks"
)

// 分时段调度（DESIGN §7.2）：高峰期收到的 X-GW-Deferrable 请求入队并返回 202，
// 空闲时段由后台 worker 取出执行，客户端轮询 GET /v1/tasks/{id} 取结果。
//
// 约束：
//   - 只延迟非流式请求；流式请求立即执行，否则无法用一次轮询交付结果。
//   - 请求体超过 scheduling.max_task_bytes 时不延迟，直接执行（打 X-GW-Deferred: skipped）。
//   - 队列满时返回 503，不静默按高峰价执行。
//   - 认证头不入队，只保存 client 名称；回放时注入身份，不经过认证与限流中间件。
//   - 提交时已过认证与 RPM/并发限流；回放不再消耗 TPM 预检额度。

const taskExecTimeout = 10 * time.Minute

// 延迟判定结果。
const (
	deferSkipDisabled     = "disabled"
	deferSkipStream       = "stream"
	deferSkipReplay       = "replay"
	deferSkipBodyTooLarge = "body_too_large"
	deferSkipNoOffPeak    = "no_off_peak"
)

// deferDecision 是「本次请求是否延迟」的判定结果。
type deferDecision struct {
	deferIt bool
	skip    string
	eta     time.Time
}

// deferredView 是 202 响应与轮询返回的任务视图。
type deferredView struct {
	ID        string `json:"id"`
	Object    string `json:"object"`
	Status    string `json:"status"`
	CreatedAt string `json:"created_at"`
	ETA       string `json:"eta,omitempty"`
	PollURL   string `json:"poll_url"`
}

// replayHeaders 是回放时需要重建的请求头白名单。
// 认证头（Authorization / x-api-key / Cookie）一律不入队（§12）。
var replayHeaders = []string{
	"Content-Type", "Anthropic-Version", "Anthropic-Beta", "User-Agent",
	"X-GW-Agent", "X-GW-Quality", "X-GW-Max-Cost", "X-GW-Model",
	"X-GW-Pin", "X-GW-Cache", "X-GW-Shadow",
}

// resultHeaders 是执行结果回放给客户端时保留的响应头。
var resultHeaders = []string{
	"Content-Type", "X-GW-Decision", "X-GW-Attempt", "X-GW-Cache", "X-Request-Id",
}

// decideDefer 判断请求是否应入队延迟。
func (s *Server) decideDefer(r *http.Request, req *ir.Request, body []byte, cfg *config.Config) deferDecision {
	if s.taskStore == nil || !cfg.Scheduling.Enabled {
		return deferDecision{skip: deferSkipDisabled}
	}
	if !req.Hints.Deferrable {
		return deferDecision{skip: deferSkipDisabled}
	}
	if req.Stream {
		return deferDecision{skip: deferSkipStream}
	}
	if r.Context().Value(ctxDeferredReplay) != nil {
		return deferDecision{skip: deferSkipReplay}
	}
	if int64(len(body)) > cfg.Scheduling.MaxTaskBytes {
		return deferDecision{skip: deferSkipBodyTooLarge}
	}
	now := s.now()
	eta, ok := s.engine.Schedule(cfg).NextOffPeak(now, cfg.Pricing.Holidays)
	if !ok {
		// 全天都是高峰（或配置异常）：不延迟，避免任务永远无法执行。
		return deferDecision{skip: deferSkipNoOffPeak}
	}
	if !eta.After(now.Add(30 * time.Second)) {
		// 已经接近或处于空闲时段，延迟没有收益。
		return deferDecision{skip: deferSkipDisabled}
	}
	return deferDecision{deferIt: true, eta: eta}
}

// enqueueDeferred 把请求入队并写回 202。返回 false 表示已写出错误响应。
func (s *Server) enqueueDeferred(w http.ResponseWriter, r *http.Request, req *ir.Request,
	body []byte, cfg *config.Config, dec deferDecision) bool {

	now := s.now()
	t := tasks.Task{
		ID:        newTaskID(),
		Client:    clientName(r),
		Agent:     req.AgentProfile,
		Protocol:  req.Protocol,
		Path:      r.URL.Path,
		Body:      append([]byte(nil), body...),
		Headers:   captureRequestHeaders(r),
		RequestID: req.RequestID,
		CreatedAt: now,
		ExpiresAt: now.Add(cfg.Scheduling.TaskTTL.Std()),
		Status:    tasks.StatusQueued,
	}
	queued, err := s.taskStore.Enqueue(r.Context(), t, cfg.Scheduling.MaxQueue)
	if err != nil {
		log.Printf("延迟任务入队失败: %v", err)
		writeErrorFor(w, req.Protocol, http.StatusServiceUnavailable, "service_unavailable",
			"延迟任务队列不可用，请稍后重试或去掉 X-GW-Deferrable", "deferral_unavailable")
		return false
	}
	if !queued {
		w.Header().Set("Retry-After", "60")
		writeErrorFor(w, req.Protocol, http.StatusServiceUnavailable, "service_unavailable",
			fmt.Sprintf("延迟任务队列已满（上限 %d），请稍后重试或去掉 X-GW-Deferrable", cfg.Scheduling.MaxQueue),
			"deferral_queue_full")
		return false
	}

	retryAfter := int(time.Until(dec.eta).Seconds())
	if retryAfter < 1 {
		retryAfter = 1
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Location", taskPollPath(t.ID))
	w.Header().Set("Retry-After", fmt.Sprint(retryAfter))
	w.Header().Set("X-GW-Deferred", "true")
	w.WriteHeader(http.StatusAccepted)
	_ = json.NewEncoder(w).Encode(deferredView{
		ID:        t.ID,
		Object:    "gateway.deferred_task",
		Status:    tasks.StatusQueued,
		CreatedAt: t.CreatedAt.Format(time.RFC3339),
		ETA:       dec.eta.Format(time.RFC3339),
		PollURL:   taskPollPath(t.ID),
	})
	return true
}

// handleTask 轮询延迟任务：排队中返回 202，完成或失败时回放执行结果。
func (s *Server) handleTask(w http.ResponseWriter, r *http.Request) {
	cfg := s.cfg.Get()
	if s.taskStore == nil || !cfg.Scheduling.Enabled {
		writeErrorJSON(w, http.StatusNotFound, "not_found_error", "分时段调度未启用", "scheduling_disabled")
		return
	}
	id := chi.URLParam(r, "id")
	t, ok, err := s.taskStore.Get(r.Context(), clientName(r), id)
	if err != nil {
		writeErrorJSON(w, http.StatusServiceUnavailable, "service_unavailable", "读取延迟任务失败", "task_unavailable")
		return
	}
	if !ok {
		writeErrorJSON(w, http.StatusNotFound, "not_found_error", "任务不存在或已过期", "task_not_found")
		return
	}

	switch t.Status {
	case tasks.StatusQueued, tasks.StatusRunning:
		view := deferredView{
			ID: t.ID, Object: "gateway.deferred_task", Status: t.Status,
			CreatedAt: t.CreatedAt.Format(time.RFC3339), PollURL: taskPollPath(t.ID),
		}
		if t.Status == tasks.StatusQueued {
			if eta, ok := s.engine.Schedule(cfg).NextOffPeak(s.now(), cfg.Pricing.Holidays); ok {
				view.ETA = eta.Format(time.RFC3339)
			}
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Retry-After", fmt.Sprint(int(cfg.Scheduling.PollInterval.Std().Seconds())))
		w.WriteHeader(http.StatusAccepted)
		_ = json.NewEncoder(w).Encode(view)

	case tasks.StatusDone:
		for k, v := range t.RespHeaders {
			w.Header().Set(k, v)
		}
		w.Header().Set("X-GW-Deferred", "done")
		status := t.HTTPStatus
		if status == 0 {
			status = http.StatusOK
		}
		w.WriteHeader(status)
		_, _ = w.Write(t.RespBody)

	default:
		status := t.HTTPStatus
		if status == 0 {
			status = http.StatusBadGateway
		}
		if len(t.RespBody) > 0 {
			for k, v := range t.RespHeaders {
				w.Header().Set(k, v)
			}
			w.Header().Set("X-GW-Deferred", "error")
			w.WriteHeader(status)
			_, _ = w.Write(t.RespBody)
			return
		}
		writeErrorJSON(w, status, "upstream_error", "延迟任务执行失败", "deferred_task_failed")
	}
}

// RunDeferred 是分时段调度的后台循环：启动时先尝试执行一次，之后按 poll_interval 检查。
func (s *Server) RunDeferred(ctx context.Context) {
	s.deferredWG.Add(1)
	defer s.deferredWG.Done()
	s.drainDeferredOnce(ctx)
	for {
		interval := s.cfg.Get().Scheduling.PollInterval.Std()
		if interval <= 0 {
			interval = 30 * time.Second
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(interval):
			s.drainDeferredOnce(ctx)
		}
	}
}

// WaitDeferred 等延迟任务 worker 收尾。关停时调用：它可能正在执行任务，
// 那些任务还要写用量明细与决策日志，依赖被提前关掉就会丢数据。
func (s *Server) WaitDeferred(timeout time.Duration) {
	done := make(chan struct{})
	go func() {
		s.deferredWG.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(timeout):
		log.Printf("延迟任务 worker 未在 %s 内收尾，放弃等待", timeout)
	}
}

// drainDeferredOnce 在空闲时段执行积压任务，返回本轮启动的任务数。
// 同时最多运行 scheduling.workers 个任务，单轮最多取 workers*10 个。
func (s *Server) DrainDeferredOnce(ctx context.Context) int { return s.drainDeferredOnce(ctx) }

func (s *Server) drainDeferredOnce(ctx context.Context) int {
	cfg := s.cfg.Get()
	if s.taskStore == nil || !cfg.Scheduling.Enabled {
		return 0
	}
	if s.engine.Schedule(cfg).IsPeak(s.now(), cfg.Pricing.Holidays) {
		return 0
	}
	workers := cfg.Scheduling.Workers
	if workers < 1 {
		workers = 1
	}
	budget := workers * 10

	sem := make(chan struct{}, workers)
	var wg sync.WaitGroup
	started := 0
	for started < budget {
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
			wg.Wait()
			return started
		}
		batch, err := s.taskStore.Dequeue(ctx, 1)
		if err != nil {
			<-sem
			log.Printf("延迟任务出队失败: %v", err)
			break
		}
		if len(batch) == 0 {
			<-sem
			break
		}
		started++
		wg.Add(1)
		go func(t tasks.Task) {
			defer wg.Done()
			defer func() { <-sem }()
			s.executeTask(ctx, t)
		}(batch[0])
	}
	wg.Wait()
	return started
}

// executeTask 回放一个延迟任务：按原协议重新解码，走与在线请求相同的生命周期。
func (s *Server) executeTask(ctx context.Context, t tasks.Task) {
	taskCtx, cancel := context.WithTimeout(ctx, taskExecTimeout)
	defer cancel()

	now := time.Now()
	t.Status = tasks.StatusRunning
	t.StartedAt = &now
	s.saveTask(taskCtx, t)

	rec := &captureWriter{}
	defer func() {
		if p := recover(); p != nil {
			log.Printf("延迟任务 %s 执行 panic: %v", t.ID, p)
			t.Status = tasks.StatusError
			t.Error = fmt.Sprintf("内部错误: %v", p)
			s.saveTask(context.Background(), t)
			s.metrics.DeferredTask("error")
		}
	}()

	r, err := buildReplayRequest(taskCtx, t)
	if err != nil {
		t.Status = tasks.StatusError
		t.Error = err.Error()
		s.saveTask(context.Background(), t)
		s.metrics.DeferredTask("error")
		return
	}

	switch t.Protocol {
	case "messages":
		s.handleMessages(rec, r)
	case "responses":
		s.handleResponses(rec, r)
	default:
		s.handleChat(rec, r)
	}

	finished := time.Now()
	t.FinishedAt = &finished
	t.HTTPStatus = rec.statusOrOK()
	t.RespHeaders = pickHeaders(rec.header, resultHeaders)
	t.RespBody = rec.body.Bytes()
	t.Status = tasks.StatusDone
	if taskCtx.Err() != nil {
		t.Status = tasks.StatusError
		t.Error = "执行超时或服务关闭"
	}
	s.saveTask(context.Background(), t)
	if t.Status == tasks.StatusDone {
		s.metrics.DeferredTask("executed")
	} else {
		s.metrics.DeferredTask("error")
	}
}

// saveTask 写回任务；错误只记日志，不影响主流程。
func (s *Server) saveTask(ctx context.Context, t tasks.Task) {
	if s.taskStore == nil {
		return
	}
	saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := s.taskStore.Save(saveCtx, t); err != nil {
		log.Printf("写回延迟任务 %s 失败: %v", t.ID, err)
	}
}

// buildReplayRequest 用保存的请求体与头重建一个内部请求，并注入身份与回放标记。
func buildReplayRequest(ctx context.Context, t tasks.Task) (*http.Request, error) {
	ctx = context.WithValue(ctx, ctxClient, identity.Client{Name: t.Client})
	ctx = context.WithValue(ctx, ctxRequestID, t.RequestID)
	ctx = context.WithValue(ctx, ctxDeferredReplay, true)

	path := t.Path
	if path == "" {
		return nil, fmt.Errorf("任务 %s 缺少请求路径", t.ID)
	}
	r, err := http.NewRequestWithContext(ctx, http.MethodPost, path, bytes.NewReader(t.Body))
	if err != nil {
		return nil, fmt.Errorf("重建请求: %w", err)
	}
	for k, v := range t.Headers {
		r.Header.Set(k, v)
	}
	return r, nil
}

// captureRequestHeaders 保存回放所需的请求头白名单。
func captureRequestHeaders(r *http.Request) map[string]string {
	out := make(map[string]string, len(replayHeaders))
	for _, name := range replayHeaders {
		if v := r.Header.Get(name); v != "" {
			out[name] = v
		}
	}
	return out
}

func pickHeaders(h http.Header, names []string) map[string]string {
	out := make(map[string]string, len(names))
	for _, name := range names {
		if v := h.Get(name); v != "" {
			out[name] = v
		}
	}
	return out
}

// captureWriter 把 handler 的输出缓冲到内存，供轮询时回放。
type captureWriter struct {
	header http.Header
	status int
	body   bytes.Buffer
}

func (c *captureWriter) Header() http.Header {
	if c.header == nil {
		c.header = make(http.Header)
	}
	return c.header
}

func (c *captureWriter) WriteHeader(code int) {
	if c.status == 0 {
		c.status = code
	}
}

func (c *captureWriter) Write(p []byte) (int, error) {
	if c.status == 0 {
		c.status = http.StatusOK
	}
	return c.body.Write(p)
}

// Flush 是空操作：延迟任务只接受非流式请求，这里只为满足 http.Flusher。
func (c *captureWriter) Flush() {}

func (c *captureWriter) statusOrOK() int {
	if c.status == 0 {
		return http.StatusOK
	}
	return c.status
}

func taskPollPath(id string) string { return "/v1/tasks/" + id }

func newTaskID() string {
	var b [12]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("task_%d", time.Now().UnixNano())
	}
	return "task_" + hex.EncodeToString(b[:])
}
