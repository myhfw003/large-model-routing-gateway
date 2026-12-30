// Package server 是网关的业务监听面：协议解码 → 准入 → 路由 → 上游执行 → 编码回写。
package server

import (
	"context"
	"log"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/myhfw003/large-model-routing-gateway/internal/agent"
	"github.com/myhfw003/large-model-routing-gateway/internal/alert"
	"github.com/myhfw003/large-model-routing-gateway/internal/cache"
	"github.com/myhfw003/large-model-routing-gateway/internal/config"
	"github.com/myhfw003/large-model-routing-gateway/internal/health"
	"github.com/myhfw003/large-model-routing-gateway/internal/identity"
	"github.com/myhfw003/large-model-routing-gateway/internal/limit"
	"github.com/myhfw003/large-model-routing-gateway/internal/metrics"
	"github.com/myhfw003/large-model-routing-gateway/internal/protocol/responses"
	"github.com/myhfw003/large-model-routing-gateway/internal/provider"
	"github.com/myhfw003/large-model-routing-gateway/internal/quota"
	"github.com/myhfw003/large-model-routing-gateway/internal/router"
	"github.com/myhfw003/large-model-routing-gateway/internal/tasks"
	"github.com/myhfw003/large-model-routing-gateway/internal/telemetry"
)

// UsageRecorder 是用量明细落库的最小接口；nil 表示不落库（§3.3）。
type UsageRecorder interface {
	Record(telemetry.DecisionRecord)
}

// Deps 是 Server 的依赖集合。
type Deps struct {
	Config    *config.Store
	Keys      *identity.KeyRing
	Providers *provider.Registry
	Health    *health.Registry
	Decisions *telemetry.DecisionLogger
	Shadow    *telemetry.ShadowLogger
	Responses responses.Store
	Quota     *quota.Manager
	Cache     cache.Cache
	Metrics   *metrics.Metrics
	// TaskStore 是分时段调度的延迟任务队列；nil 表示不支持延迟（关闭或未配置）。
	TaskStore tasks.Store
	// Usage 是用量明细落库；nil 表示未配置 telemetry.usage_db。
	Usage UsageRecorder
}

// Server 持有进程内共享依赖，每个请求独立处理（§4.14）。
type Server struct {
	cfg       *config.Store
	keys      atomic.Pointer[identity.KeyRing]
	providers *provider.Registry
	health    *health.Registry
	decisions *telemetry.DecisionLogger
	shadow    *telemetry.ShadowLogger
	responses responses.Store
	quota     *quota.Manager
	cache     cache.Cache
	metrics   *metrics.Metrics
	engine    *router.Engine
	agents    atomic.Pointer[agent.Registry]
	limiter   *limit.Limiter
	taskStore tasks.Store
	usage     UsageRecorder
	prefix    *cache.Tracker
	// sticky 记住每个会话上一轮实际调用的模型（§7）。
	sticky *stickyTracker
	// cached 记住每个会话上一轮被上游缓存命中的 token 数，
	// TPM 闸门按「新增 token」计时要用它抵扣（§4.14）。
	cached *cachedTokens
	// payg 是临时按量兜底开关：额度用尽时临时放行按量模型（§6.5）。
	payg *paygBypass
	// intentCache 缓存意图分类器对任务文本的判档结果（§5.2）。
	intentCache intentCache
	// pauseSchedules 缓存解析好的模型暂停时段（key 是 pause_hours 表达式）。
	pauseSchedules sync.Map
	// alerts 是 webhook 告警器（alerts.webhook_url 为空时不发送）。
	alerts *alert.Notifier
	// authFails 按 IP 限制认证失败频率，防虚拟 Key 暴力枚举。
	authFails *authFailLimiter

	shadowStats    shadowCounters
	shadowInflight atomic.Int64
	shadowWG       sync.WaitGroup
	// deferredWG 跟踪延迟任务 worker：关停时要等它收尾，
	// 否则它还在写用量与决策日志时，依赖已经被关闭。
	deferredWG sync.WaitGroup

	// now 是判断峰谷与计算 ETA 的时钟；测试可替换。
	now func() time.Time

	handler http.Handler
}

// New 组装路由与中间件。
func New(d Deps) (*Server, error) {
	s := &Server{
		cfg:       d.Config,
		providers: d.Providers,
		health:    d.Health,
		decisions: d.Decisions,
		shadow:    d.Shadow,
		responses: d.Responses,
		quota:     d.Quota,
		cache:     d.Cache,
		metrics:   d.Metrics,
		engine:    router.NewEngine(),
		limiter:   limit.New(),
		taskStore: d.TaskStore,
		usage:     d.Usage,
		prefix:    cache.NewTracker(),
		sticky:    newStickyTracker(256, 0),
		cached:    newCachedTokens(256, 0),
		payg:      newPaygBypass(),
		now:       time.Now,
	}
	s.keys.Store(d.Keys)
	s.agents.Store(agent.New(d.Config.Get()))
	s.authFails = newAuthFailLimiter()
	s.alerts = alert.New(func() config.AlertsConfig {
		if d.Config == nil || d.Config.Get() == nil {
			return config.AlertsConfig{}
		}
		return d.Config.Get().Alerts
	})
	s.handler = s.routes()
	return s, nil
}

// Reload 热替换配置快照、虚拟 Key 与 Agent Profile。keys 可以为 nil（沿用旧密钥环）。
//
// 需重启才生效的设置（§10.4）不从新快照采纳，避免「监听地址/协议开关悄悄变化」。
func (s *Server) Reload(cfg *config.Config, keys *identity.KeyRing) {
	old := s.cfg.Get()
	cfg.Server.Addr = old.Server.Addr
	cfg.Admin = old.Admin
	cfg.Redis = old.Redis
	cfg.Protocols = old.Protocols

	s.cfg.Set(cfg)
	if keys != nil {
		s.keys.Store(keys)
	}
	s.providers.SetConfig(cfg)
	s.agents.Store(agent.New(cfg))
}

// PaygBypass 暴露临时按量兜底开关给管理面（llmgw payg on/off）。
func (s *Server) PaygBypass() *paygBypass { return s.payg }

func (s *Server) keyring() *identity.KeyRing { return s.keys.Load() }

func (s *Server) agentRegistry() *agent.Registry { return s.agents.Load() }

// Handler 返回 HTTP handler，便于测试与外部包装。
func (s *Server) Handler() http.Handler { return s.handler }

func (s *Server) routes() http.Handler {
	r := chi.NewRouter()
	// 放在最外层：认证、限流、解码里任何一处 panic 都要被兜住。
	r.Use(recoverPanic)
	r.Use(withRequestID)

	r.Get("/healthz", s.handleHealthz)
	r.Get("/readyz", s.handleReadyz)
	r.Head("/api/hello", func(w http.ResponseWriter, _ *http.Request) {
		// Claude Code 的连接预热探测：不参与认证与限流（§4.2）。
		w.WriteHeader(http.StatusOK)
	})

	r.Group(func(r chi.Router) {
		r.Use(s.authenticate)
		r.Use(s.rateLimit)
		// /chat/completions 是裸 origin 客户端的并列别名，不做路径重写（§4.2）。
		r.Post("/v1/chat/completions", s.handleChat)
		r.Post("/chat/completions", s.handleChat)
		r.Post("/v1/messages", s.handleMessages)
		r.Post("/v1/messages/count_tokens", s.handleCountTokens)
		r.Post("/v1/responses", s.handleResponses)
		r.Get("/v1/models", s.handleModels)
		r.Get("/v1/tasks/{id}", s.handleTask)
	})
	return r
}

// ListenAndServe 在配置地址上服务，ctx 取消时优雅关闭。
func (s *Server) ListenAndServe(ctx context.Context) error {
	cfg := s.cfg.Get()
	ln, err := net.Listen("tcp", cfg.Server.Addr)
	if err != nil {
		return err
	}
	log.Printf("llmgw 业务面监听 %s", ln.Addr())

	srv := &http.Server{
		Handler:      s.handler,
		ReadTimeout:  cfg.Server.ReadTimeout.Std(),
		WriteTimeout: 0, // SSE 长连接，不设全局写超时（§9）
		IdleTimeout:  120 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() { errCh <- srv.Serve(ln) }()

	select {
	case <-ctx.Done():
		// 等待在途请求（含长 SSE）结束的上限来自配置；热加载后的值也生效。
		wait := 60 * time.Second
		if cur := s.cfg.Get(); cur != nil && cur.Server.ShutdownTimeout.Std() > 0 {
			wait = cur.Server.ShutdownTimeout.Std()
		}
		shutdownCtx, cancel := context.WithTimeout(context.Background(), wait)
		defer cancel()
		if err := srv.Shutdown(shutdownCtx); err != nil {
			return err
		}
		return nil
	case err := <-errCh:
		return err
	}
}
