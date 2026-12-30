// Package admin 提供 loopback 管理 API：状态、配置覆盖、模型启停、固定模型与决策查询（§10）。
//
// 管理 API 与业务端口分离，只接受回环来源和 admin token；所有写操作落审计日志。
package admin

import (
	"context"
	"crypto/subtle"
	"errors"
	"log"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/myhfw003/large-model-routing-gateway/internal/config"
	"github.com/myhfw003/large-model-routing-gateway/internal/health"
	"github.com/myhfw003/large-model-routing-gateway/internal/identity"
	"github.com/myhfw003/large-model-routing-gateway/internal/metrics"
	"github.com/myhfw003/large-model-routing-gateway/internal/quota"
	"github.com/myhfw003/large-model-routing-gateway/internal/telemetry"
)

// Deps 是管理 API 的依赖。
type Deps struct {
	Config   *config.Store
	BasePath string
	// UpstreamPaths 是上游厂商配置文件路径（--upstream）。
	// 上游段（providers / models / pricing / plans / model_aliases）的持久化写入落到这里，
	// 其余段仍写 BasePath。
	UpstreamPaths []string
	OverridesPath string
	Version       string
	Health        *health.Registry
	Keys          *identity.KeyRing
	// ManagedKeys 是看板/CLI 创建的托管虚拟 Key 存储；nil 表示托管 Key 未启用。
	ManagedKeys *identity.ManagedStore
	Quota         *quota.Manager
	Usage         UsageQuerier
	// Metrics 提供路由绕过计数；nil 表示指标未启用。
	Metrics          *metrics.Metrics
	DecisionsPath    string
	AdminAddr        string
	Token            string
	AllowNonLoopback bool
	AuditPath        string
	// AuditOptions 是审计日志的轮转与保留策略；零值表示只追加不轮转。
	AuditOptions telemetry.JSONLOptions
	// Reload 重新读取「基线 ⊕ overrides」并热替换业务面配置。
	Reload func() error
	// Payg 是业务面的临时按量兜底开关（§6.5）。
	// 管理面只管开关本身，不关心实现；为 nil 时相关接口返回不可用。
	Payg PaygBypass
}

// PaygBypass 是临时按量兜底开关的接口。
//
// 实现方是业务面（internal/server）。Enable 的 ttl 为 0 表示用默认时长；
// Status 返回是否打开、到期时间与剩余时长。
type PaygBypass interface {
	Enable(ttl time.Duration)
	Disable()
	Status() (on bool, until time.Time, remaining time.Duration)
}

// Server 是管理面 listener。
type Server struct {
	deps  Deps
	start time.Time
	mu    sync.Mutex // 串行化 overrides 写入（单写者，§10.3）
	audit *auditLogger
	mux   http.Handler
}

// New 组装管理路由。
func New(d Deps) (*Server, error) {
	if d.Token == "" {
		return nil, errors.New("admin token 为空，管理 API 不应启动")
	}
	audit, err := newAuditLoggerWithOptions(d.AuditPath, d.AuditOptions)
	if err != nil {
		return nil, err
	}
	s := &Server{deps: d, start: time.Now(), audit: audit}

	r := chi.NewRouter()
	r.Use(s.authMiddleware)
	r.Get("/admin/status", s.handleStatus)
	r.Get("/admin/config", s.handleConfigGet)
	r.Get("/admin/config/diff", s.handleConfigDiff)
	r.Get("/admin/config/history", s.handleConfigHistory)
	r.Get("/admin/config/history/{id}", s.handleConfigHistoryGet)
	r.Post("/admin/config/restore", s.handleConfigRestore)
	r.Put("/admin/config", s.handleConfigSet)
	r.Delete("/admin/config", s.handleConfigDelete)
	r.Post("/admin/config/reload", s.handleConfigReload)
	r.Get("/admin/models", s.handleModels)
	r.Post("/admin/models/{provider}/{id}", s.handleModelToggle)
	r.Get("/admin/pin", s.handlePinGet)
	r.Put("/admin/pin", s.handlePinSet)
	r.Delete("/admin/pin", s.handlePinDelete)
	r.Get("/admin/quota", s.handleQuota)
	r.Put("/admin/quota", s.handleQuotaSet)
	r.Post("/admin/quota/cooldown/clear", s.handleQuotaCooldownClear)
	r.Get("/admin/agents", s.handleAgents)
	r.Get("/admin/decisions", s.handleDecisions)
	r.Get("/admin/decisions/replay", s.handleDecisionReplay)
	r.Get("/admin/keys", s.handleKeys)
	r.Post("/admin/keys", s.handleKeyCreate)
	r.Delete("/admin/keys/{name}", s.handleKeyRevoke)
	r.Get("/admin/usage/summary", s.handleUsageSummary)
	r.Get("/admin/usage/series", s.handleUsageSeries)
	r.Get("/admin/usage/period", s.handleUsagePeriod)
	r.Get("/admin/payg", s.handlePaygStatus)
	r.Post("/admin/payg", s.handlePaygSet)
	s.mux = r
	return s, nil
}

// Handler 返回管理面 handler，便于测试。
func (s *Server) Handler() http.Handler { return s.mux }

// ListenAndServe 只监听配置中的管理地址。
func (s *Server) ListenAndServe(ctx context.Context) error {
	ln, err := net.Listen("tcp", s.deps.AdminAddr)
	if err != nil {
		return err
	}
	log.Printf("llmgw 管理面监听 %s（仅回环，需 Bearer token）", ln.Addr())

	srv := &http.Server{
		Handler:           s.mux,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
	errCh := make(chan error, 1)
	go func() { errCh <- srv.Serve(ln) }()

	select {
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		return srv.Shutdown(shutdownCtx)
	case err := <-errCh:
		return err
	}
}

// Close 关闭审计文件。
func (s *Server) Close() error { return s.audit.Close() }

func (s *Server) authMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !s.deps.AllowNonLoopback && !isLoopbackRemote(r.RemoteAddr) {
			s.audit.write(auditEntry{Remote: r.RemoteAddr, Command: "auth", Result: "拒非回环来源"})
			writeAdminError(w, http.StatusForbidden, "管理 API 只接受回环来源")
			return
		}
		auth := r.Header.Get("Authorization")
		token, ok := strings.CutPrefix(auth, "Bearer ")
		if !ok || subtle.ConstantTimeCompare([]byte(token), []byte(s.deps.Token)) != 1 {
			s.audit.write(auditEntry{Remote: r.RemoteAddr, Command: r.Method + " " + r.URL.Path, Result: "401"})
			w.Header().Set("WWW-Authenticate", `Bearer realm="llmgw-admin"`)
			writeAdminError(w, http.StatusUnauthorized, "未授权")
			return
		}
		next.ServeHTTP(w, r)
	})
}

func isLoopbackRemote(remoteAddr string) bool {
	host, _, err := net.SplitHostPort(remoteAddr)
	if err != nil {
		host = remoteAddr
	}
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
