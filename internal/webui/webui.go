// Package webui 提供面向人的只读看板：浏览器里看用量、额度、模型池与最近活动。
//
// 与管理 API（internal/admin）的分工：
//
//   - 管理 API 是 CLI 的后端，只绑回环、只认 Bearer token、面向脚本。
//   - 看板是给人看的，浏览器要能登录，所以用会话 cookie；默认只读，
//     不暴露配置写接口，避免一个网页就能改掉网关配置。
//
// 安全边界：看板监听地址可配成非回环（局域网可用），但登录必须通过管理令牌，
// 且管理令牌只在本机留存，不下发到前端。
package webui

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/myhfw003/large-model-routing-gateway/internal/config"
	"github.com/myhfw003/large-model-routing-gateway/internal/health"
	"github.com/myhfw003/large-model-routing-gateway/internal/identity"
	"github.com/myhfw003/large-model-routing-gateway/internal/quota"
	"github.com/myhfw003/large-model-routing-gateway/internal/usage"
)

// sessionCookie 是登录后下发会话的 cookie 名。
const sessionCookie = "llmgw_ui_session"

// uiVersionPlaceholder 在首页里占位，渲染时替换成资源版本号。
const uiVersionPlaceholder = "__UI_VERSION__"

// UsageQuerier 是看板需要的用量查询能力。
type UsageQuerier interface {
	Available() bool
	Summary(ctx context.Context, since time.Time, groupBy string, until ...time.Time) (usage.SummaryResult, error)
	Series(ctx context.Context, since time.Time, bucket time.Duration, groupBy string) (usage.SeriesResult, error)
	Recent(ctx context.Context, limit int) ([]usage.RecentRecord, error)
}

// Deps 是看板的依赖。
type Deps struct {
	Config  *config.Store
	Usage   UsageQuerier
	Quota   *quota.Manager
	Health  *health.Registry
	Token   string // 管理令牌，登录时校验
	// ManagedKeys 是看板创建/撤销的托管虚拟 Key 存储；nil 表示只读展示配置里的 Key。
	ManagedKeys *identity.ManagedStore
	Version     string
	Addr    string
	// SessionTTL 是登录会话有效期。
	SessionTTL time.Duration
	// SessionFile 是会话表落盘路径。非空时登录状态跨重启保留，
	// 升级或改配置重启后不用重新输令牌；写失败只记日志，不影响看板可用。
	SessionFile string
	// Start 是网关启动时间，用于计算运行时长。
	Start time.Time
}

// Server 是看板 listener。
type Server struct {
	deps     Deps
	mux      http.Handler
	sessions *sessionStore
	login    *loginGuard
	start    time.Time
}

// New 组装看板路由。
func New(d Deps) (*Server, error) {
	if d.Token == "" {
		return nil, errors.New("看板需要管理令牌，未设置时不应启动")
	}
	if d.SessionTTL <= 0 {
		d.SessionTTL = 12 * time.Hour
	}
	if d.Config == nil {
		return nil, errors.New("看板需要配置快照")
	}
	if d.Start.IsZero() {
		d.Start = time.Now()
	}

	s := &Server{
		deps:     d,
		sessions: newSessionStore(d.SessionTTL, d.SessionFile),
		login:    newLoginGuard(10, 5*time.Minute),
		start:    d.Start,
	}

	r := chi.NewRouter()
	r.Get("/", s.handleIndex)
	r.Get("/favicon.ico", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	r.Get("/ui/app.css", func(w http.ResponseWriter, r *http.Request) {
		serveAsset(w, r, "app.css", "text/css; charset=utf-8")
	})
	r.Get("/ui/app.js", func(w http.ResponseWriter, r *http.Request) {
		serveAsset(w, r, "app.js", "text/javascript; charset=utf-8")
	})

	r.Route("/ui/api", func(r chi.Router) {
		r.Post("/login", s.handleLogin)
		r.Post("/logout", s.handleLogout)
		r.Get("/session", s.handleSession)
		r.Group(func(r chi.Router) {
			r.Use(s.requireSession)
			r.Get("/dashboard", s.handleDashboard)
			r.Get("/keys", s.handleKeysList)
			r.Post("/keys", s.handleKeyCreate)
			r.Delete("/keys/{name}", s.handleKeyRevoke)
		})
	})
	s.mux = r
	return s, nil
}

// Handler 返回看板 handler，便于测试。
func (s *Server) Handler() http.Handler { return s.mux }

// ListenAndServe 只监听配置中的看板地址。
func (s *Server) ListenAndServe(ctx context.Context) error {
	ln, err := net.Listen("tcp", s.deps.Addr)
	if err != nil {
		return err
	}
	log.Printf("llmgw 看板监听 %s（需用管理令牌登录）", ln.Addr())

	srv := &http.Server{
		Handler:           s.mux,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      60 * time.Second,
		BaseContext:       func(net.Listener) context.Context { return ctx },
	}
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx)
	}()
	if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// handleIndex 返回看板首页。页面本身不含数据，未登录时前端会先要求登录。
func (s *Server) handleIndex(w http.ResponseWriter, r *http.Request) {
	data, err := fs.ReadFile(assetFS, "assets/index.html")
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "看板页面缺失"})
		return
	}
	// 把资源版本号写进页面，用户一眼能看出自己看的是不是新版。
	page := strings.ReplaceAll(string(data), uiVersionPlaceholder, uiVersion())
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(page))
}

// assetETags 缓存静态资源的 ETag，避免每次请求都算哈希。
var assetETags = map[string]string{}

// assetETagOnce 保证哈希只算一次。
var assetETagOnce sync.Once

// computeAssetETags 计算静态资源的内容哈希。
func computeAssetETags() {
	assetETagOnce.Do(func() {
		for _, n := range []string{"app.css", "app.js"} {
			data, err := fs.ReadFile(assetFS, "assets/"+n)
			if err != nil {
				continue
			}
			sum := sha256.Sum256(data)
			assetETags[n] = hex.EncodeToString(sum[:8])
		}
	})
}

// uiVersion 返回前端资源版本号，取自 app.js 的内容哈希。
func uiVersion() string {
	computeAssetETags()
	return assetETags["app.js"]
}

// serveAsset 输出静态资源，带 ETag 与强制校验缓存策略。
//
// 不用 no-store：那样每次都要重下全部资源。也不用无条件的强缓存：
// 浏览器会一直用旧文件，网关升级后用户看到的还是老界面。
// no-cache 的含义是「可以存，但每次都要回源校验」，命中 ETag 就回 304。
func serveAsset(w http.ResponseWriter, r *http.Request, name, contentType string) {
	computeAssetETags()
	etag := assetETags[name]
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Cache-Control", "no-cache")
	if etag != "" {
		w.Header().Set("ETag", `"`+etag+`"`)
		if match := r.Header.Get("If-None-Match"); match != "" && strings.Contains(match, etag) {
			w.WriteHeader(http.StatusNotModified)
			return
		}
	}
	data, err := fs.ReadFile(assetFS, "assets/"+name)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "资源不存在"})
		return
	}
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

// handleLogin 校验管理令牌并下发会话。
func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	if !s.login.allow(r.RemoteAddr) {
		writeJSON(w, http.StatusTooManyRequests, map[string]any{"error": "尝试过于频繁，请稍后再试"})
		return
	}
	var body struct {
		Token string `json:"token"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "请求格式错误"})
		return
	}
	if body.Token == "" || subtle.ConstantTimeCompare([]byte(body.Token), []byte(s.deps.Token)) != 1 {
		log.Printf("看板登录失败，来源 %s", r.RemoteAddr)
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "令牌不正确"})
		return
	}
	sid := s.sessions.create()
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookie,
		Value:    sid,
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
		MaxAge:   int(s.deps.SessionTTL.Seconds()),
	})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "expires_in": int(s.deps.SessionTTL.Seconds())})
}

// handleLogout 注销当前会话。
func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(sessionCookie); err == nil {
		s.sessions.drop(c.Value)
	}
	http.SetCookie(w, &http.Cookie{
		Name: sessionCookie, Value: "", Path: "/", HttpOnly: true,
		SameSite: http.SameSiteStrictMode, MaxAge: -1,
	})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// handleSession 报告当前浏览器是否已登录。
func (s *Server) handleSession(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"authenticated": s.checkSession(w, r)})
}

// requireSession 拦截未登录的接口请求。
func (s *Server) requireSession(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !s.checkSession(w, r) {
			writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "未登录"})
			return
		}
		next.ServeHTTP(w, r)
	})
}

// checkSession 判断请求是否带有效会话，并在会话续期时同步延长浏览器 cookie。
//
// 会话表在剩余时间不足一半时会自动续期，浏览器 cookie 的有效期要跟着往后推，
// 否则浏览器会先按旧的 MaxAge 把 cookie 丢掉。
func (s *Server) checkSession(w http.ResponseWriter, r *http.Request) bool {
	c, err := r.Cookie(sessionCookie)
	if err != nil || c.Value == "" {
		return false
	}
	if renewed, ok := s.sessions.valid(c.Value); ok {
		if renewed {
			http.SetCookie(w, &http.Cookie{
				Name:     sessionCookie,
				Value:    c.Value,
				Path:     "/",
				HttpOnly: true,
				SameSite: http.SameSiteStrictMode,
				MaxAge:   int(s.deps.SessionTTL.Seconds()),
			})
		}
		return true
	}
	return false
}

// windowSpec 是一个时间窗口的展示口径。
type windowSpec struct {
	Label string        `json:"label"`
	Since time.Time     `json:"since"`
	Until time.Time     `json:"until"`
	Span  time.Duration `json:"-"`
	// Calendar 为真表示这是自然日口径（日历边界），不是滚动窗口。
	Calendar bool `json:"calendar"`
}

// parseWindow 解析 since 参数。
//
// 默认口径是**自然日**（今天 00:00:00 至 23:59:59.999），
// 与 `llmgw usage` 不传 --since 时的口径一致（§10.2）：
// 看板说「今天花了多少」，就必须按今天算，滚动 24 小时会含昨天的量。
//
// 除自然日外支持 yesterday（昨天）与 1h、24h、7d 这类滚动窗口。
func parseWindow(raw string, now time.Time) (windowSpec, error) {
	raw = strings.TrimSpace(raw)
	switch raw {
	case "", "today", "day":
		start := usage.PeriodStart(usage.PeriodDay, now)
		end := endOfDay(start)
		return windowSpec{
			Label: "today", Since: start, Until: end, Span: end.Sub(start), Calendar: true,
		}, nil
	case "yesterday":
		start := usage.PeriodStart(usage.PeriodDay, now.AddDate(0, 0, -1))
		end := endOfDay(start)
		return windowSpec{
			Label: "yesterday", Since: start, Until: end, Span: end.Sub(start), Calendar: true,
		}, nil
	}

	d, err := usage.ParseWindow(raw)
	if err != nil {
		return windowSpec{}, err
	}
	if d < time.Minute || d > 365*24*time.Hour {
		return windowSpec{}, errors.New("时间窗口必须在 1m 到 365d 之间")
	}
	return windowSpec{Label: raw, Since: now.Add(-d), Until: now, Span: d}, nil
}

// endOfDay 返回当天最后一毫秒。
func endOfDay(dayStart time.Time) time.Time {
	return dayStart.AddDate(0, 0, 1).Add(-time.Millisecond)
}

// handleDashboard 汇总看板所需的全部数据。
func (s *Server) handleDashboard(w http.ResponseWriter, r *http.Request) {
	now := time.Now()
	raw := strings.TrimSpace(r.URL.Query().Get("since"))
	win, err := parseWindow(raw, now)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}

	cfg := s.deps.Config.Get()
	out := map[string]any{
		"generated_at": now,
		"window":       win,
		"status":       s.statusView(cfg),
		"quota":        s.quotaView(r.Context()),
		"models":       s.modelsView(cfg),
		"keys":         identity.ListKeyInfos(cfg, s.deps.ManagedKeys),
	}

	if s.deps.Usage == nil || !s.deps.Usage.Available() {
		out["usage"] = map[string]any{"available": false, "detail": "用量库不可用"}
		out["recent"] = []usage.RecentRecord{}
		writeJSON(w, http.StatusOK, out)
		return
	}

	summary, err := s.deps.Usage.Summary(r.Context(), win.Since, usage.GroupByModel, win.Until)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": fmt.Sprintf("汇总用量失败: %v", err)})
		return
	}
	// 看板只展示带厂商前缀的显示名（oc- / mm- / dp-），模型实际 ID 与调用不变。
	usage.RenameSummaryModels(summary.Rows, cfg.ModelDisplayName)
	// 按虚拟 Key（client）汇总：回答「哪台主机/哪个人用了多少」。
	byClient, err := s.deps.Usage.Summary(r.Context(), win.Since, usage.GroupByClient, win.Until)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": fmt.Sprintf("汇总客户端用量失败: %v", err)})
		return
	}
	series, err := s.deps.Usage.Series(r.Context(), win.Since, usage.DefaultBucket(win.Span), usage.GroupByModel)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": fmt.Sprintf("查询时间序列失败: %v", err)})
		return
	}
	// Series 只接受起点，没有上界。查「昨天」时要自己砍掉今天的数据，
	// 否则昨天的曲线会混进今天。
	if win.Until.Before(time.Now()) {
		cut := win.Until.UnixMilli()
		kept := series.Rows[:0]
		for _, row := range series.Rows {
			if row.Bucket <= cut {
				kept = append(kept, row)
			}
		}
		series.Rows = kept
	}
	usage.RenameSeriesModels(series.Rows, cfg.ModelDisplayName)
	recent, err := s.deps.Usage.Recent(r.Context(), 30)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": fmt.Sprintf("查询最近记录失败: %v", err)})
		return
	}

	out["usage"] = map[string]any{
		"available": true,
		"total":     summary.Total,
		"by_model":  summary.Rows,
		"by_client": byClient.Rows,
		"series":    series,
	}
	for i := range recent {
		if recent[i].Model != "" {
			recent[i].Model = cfg.ModelDisplayName(recent[i].Model)
		}
	}
	out["recent"] = recent
	writeJSON(w, http.StatusOK, out)
}

// statusView 汇总运行状态。
func (s *Server) statusView(cfg *config.Config) map[string]any {
	enabledStrong, enabledLight := 0, 0
	for _, m := range cfg.Models {
		if !m.IsEnabled() {
			continue
		}
		switch m.Tier {
		case config.TierStrong:
			enabledStrong++
		case config.TierLight:
			enabledLight++
		}
	}
	return map[string]any{
		"version":        s.deps.Version,
		"uptime_seconds": int(time.Since(s.start).Seconds()),
		"routing_mode":   cfg.Routing.Mode,
		"alpha":          cfg.Routing.Alpha,
		"models": map[string]any{
			"total": len(cfg.Models), "strong_enabled": enabledStrong, "light_enabled": enabledLight,
		},
		"server_addr": cfg.Server.Addr,
		"admin_addr":  cfg.Admin.Addr,
		"ui_addr":     s.deps.Addr,
	}
}

// quotaView 汇总各套餐额度状态。
func (s *Server) quotaView(ctx context.Context) []map[string]any {
	out := []map[string]any{}
	if s.deps.Quota == nil {
		return out
	}
	plans := s.deps.Config.Get().Plans
	for _, st := range s.deps.Quota.Statuses(ctx) {
		item := map[string]any{
			"plan":         st.Plan,
			"mode":         st.Mode,
			"inflight_pct": st.InflightPct,
			"sync_error":   st.SyncError,
		}
		// 周额度标称「无限制」的套餐（例如旧 Token Plan Max）不展示周剩余百分比，
		// 否则会把官方固定返回的 100% 误读成实测额度。
		if p, ok := plans[st.Plan]; ok && p.Week == "unlimited" {
			item["week_unlimited"] = true
		}
		if st.Snapshot != nil {
			snap := st.Snapshot
			item["pct_remaining"] = snap.PctRemaining
			item["window_start"] = snap.WindowStart
			item["reset_at"] = snap.ResetAt
			item["synced_at"] = snap.SyncedAt
			if snap.WeeklyAvailable {
				item["weekly_pct_remaining"] = snap.WeeklyPct
				item["weekly_status"] = snap.WeeklyStatus
				if !snap.WeeklyResetAt.IsZero() {
					item["weekly_reset_at"] = snap.WeeklyResetAt
				}
			}
			if snap.MonthlyAvailable {
				item["monthly_pct_remaining"] = snap.MonthlyPct
				item["monthly_status"] = snap.MonthlyStatus
				if !snap.MonthlyResetAt.IsZero() {
					item["monthly_reset_at"] = snap.MonthlyResetAt
				}
			}
		}
		if st.Cooldown != nil {
			item["cooldown_until"] = *st.Cooldown
		}
		if st.LastSync != nil {
			item["last_sync"] = *st.LastSync
		}
		out = append(out, item)
	}
	return out
}

// modelsView 汇总模型池状态，含熔断情况。
func (s *Server) modelsView(cfg *config.Config) []map[string]any {
	breakers := map[string]health.Status{}
	if s.deps.Health != nil {
		breakers = s.deps.Health.Snapshot()
	}
	out := make([]map[string]any, 0, len(cfg.Models))
	for _, m := range cfg.Models {
		item := map[string]any{
			"id":            cfg.ModelDisplayName(m.ID),
			"model_id":      m.ID,
			"provider":      m.Provider,
			"tier":          m.Tier,
			"plan":          m.Plan,
			"quality":       m.Quality,
			"enabled":       m.IsEnabled(),
			"capabilities":  m.Capabilities,
			"context_limit": m.ContextLimit,
		}
		if st, ok := breakers[m.ID]; ok {
			item["healthy"] = st.Healthy
			item["half_open"] = st.HalfOpen
			item["consecutive_failures"] = st.ConsecutiveFailures
			item["latency_p95_ms"] = st.LatencyP95.Milliseconds()
		}
		out = append(out, item)
	}
	return out
}

// writeJSON 输出 JSON 响应。
func writeJSON(w http.ResponseWriter, code int, body any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(body)
}

// sessionStore 是会话表。
//
// 会话值：v1.<过期时刻（Unix 纳秒）>.<签名>，
// 签名 = HMAC-SHA256(管理令牌, "v1.<过期时刻>")，取前 16 字节做 base64url。
//
// 签名让 cookie 自带过期时刻与不可伪造性，服务端只保留「哪些会话还有效」。
// 表落盘（ui.session_file）时，登录状态跨进程重启保留——升级、改配置、
// 崩溃恢复之后不用重新输令牌，这正是「看板老是弹令牌框」的主因。
//
// 安全性：cookie 是 HttpOnly + SameSite=Strict，前端拿不到管理令牌；
// 签名用管理令牌做密钥，猜不出来；管理令牌一换，所有旧会话立刻失效。
type sessionStore struct {
	mu     sync.Mutex
	ttl    time.Duration
	path   string
	tokens map[string]time.Time
}

// newSessionStore 创建会话表；path 非空时从该文件恢复上次留下的会话。
func newSessionStore(ttl time.Duration, path string) *sessionStore {
	s := &sessionStore{ttl: ttl, path: path, tokens: map[string]time.Time{}}
	s.load()
	return s
}

// load 从磁盘恢复会话表。文件不存在或读不出来都按「没有历史会话」处理，
// 不该因为存档损坏就让看板起不来。
func (s *sessionStore) load() {
	if s.path == "" {
		return
	}
	data, err := os.ReadFile(s.path)
	if err != nil {
		return
	}
	var raw map[string]int64
	if err := json.Unmarshal(data, &raw); err != nil {
		log.Printf("看板会话存档 %s 解析失败，按无历史会话处理: %v", s.path, err)
		return
	}
	now := time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	for sid, exp := range raw {
		t := time.Unix(0, exp)
		if now.Before(t) {
			s.tokens[sid] = t
		}
	}
	log.Printf("看板会话存档 %s 已恢复 %d 个会话", s.path, len(s.tokens))
}

// persist 把会话表写到磁盘（临时文件 + rename，原子替换）。
// 写失败只记日志：存档是锦上添花，不该让看板不可用。
func (s *sessionStore) persist() {
	if s.path == "" {
		return
	}
	raw := make(map[string]int64, len(s.tokens))
	for sid, exp := range s.tokens {
		raw[sid] = exp.UnixNano()
	}
	data, err := json.Marshal(raw)
	if err != nil {
		return
	}
	dir := filepath.Dir(s.path)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		log.Printf("看板会话存档目录 %s 不可写: %v", dir, err)
		return
	}
	tmp, err := os.CreateTemp(dir, ".ui-sessions-*.json")
	if err != nil {
		log.Printf("看板会话存档临时文件创建失败: %v", err)
		return
	}
	name := tmp.Name()
	defer os.Remove(name)
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return
	}
	if err := tmp.Close(); err != nil {
		return
	}
	if err := os.Chmod(name, 0o600); err != nil {
		return
	}
	if err := os.Rename(name, s.path); err != nil {
		log.Printf("看板会话存档写入失败: %v", err)
	}
}

// create 生成一个新会话。
func (s *sessionStore) create() string {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		// 随机源不可用时不该让看板起不来，退回时间戳派生值。
		return strconv.FormatInt(time.Now().UnixNano(), 16)
	}
	sid := hex.EncodeToString(raw)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.tokens[sid] = time.Now().Add(s.ttl)
	s.persist()
	return sid
}

// valid 判断会话是否有效；剩余时间不足一半时自动续期，
// 于是「一直在用」的会话不会过期。
//
// 返回值：renewed 表示本次做了续期，ok 表示会话有效。
func (s *sessionStore) valid(sid string) (renewed, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	exp, exist := s.tokens[sid]
	if !exist {
		return false, false
	}
	now := time.Now()
	if now.After(exp) {
		delete(s.tokens, sid)
		s.persist()
		return false, false
	}
	if exp.Sub(now) < s.ttl/2 {
		s.tokens[sid] = now.Add(s.ttl)
		s.persist()
		return true, true
	}
	return false, true
}

// drop 注销一个会话。
func (s *sessionStore) drop(sid string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.tokens[sid]; !ok {
		return
	}
	delete(s.tokens, sid)
	s.persist()
}

// loginGuard 限制同一来源的登录尝试次数，避免令牌被暴力猜解。
type loginGuard struct {
	mu      sync.Mutex
	limit   int
	window  time.Duration
	records map[string]*loginRecord
}

type loginRecord struct {
	count int
	reset time.Time
}

func newLoginGuard(limit int, window time.Duration) *loginGuard {
	return &loginGuard{limit: limit, window: window, records: map[string]*loginRecord{}}
}

// allow 判断该来源是否还能继续尝试。
func (g *loginGuard) allow(remote string) bool {
	host, _, err := net.SplitHostPort(remote)
	if err != nil {
		host = remote
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	now := time.Now()
	rec, ok := g.records[host]
	if !ok || now.After(rec.reset) {
		g.records[host] = &loginRecord{count: 1, reset: now.Add(g.window)}
		return true
	}
	if rec.count >= g.limit {
		return false
	}
	rec.count++
	return true
}

/* ---------- 虚拟 Key 管理 ---------- */

// handleKeysList 返回配置里的 Key 与托管 Key 的合并列表。
func (s *Server) handleKeysList(w http.ResponseWriter, r *http.Request) {
	cfg := s.deps.Config.Get()
	writeJSON(w, http.StatusOK, map[string]any{
		"keys":    identity.ListKeyInfos(cfg, s.deps.ManagedKeys),
		"managed": s.deps.ManagedKeys != nil,
	})
}

// handleKeyCreate 在看板上创建一把托管虚拟 Key，返回明文密钥供复制。
func (s *Server) handleKeyCreate(w http.ResponseWriter, r *http.Request) {
	if s.deps.ManagedKeys == nil {
		writeJSON(w, http.StatusNotImplemented, map[string]any{"error": "托管 Key 未启用（server.key_file 未配置）"})
		return
	}
	var body struct {
		Name      string `json:"name"`
		Note      string `json:"note"`
		ExpiresAt string `json:"expires_at"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8192)).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "请求格式错误"})
		return
	}
	cfg := s.deps.Config.Get()
	name := strings.TrimSpace(body.Name)
	for _, k := range cfg.Server.APIKeys {
		if k.Name == name {
			writeJSON(w, http.StatusBadRequest, map[string]any{
				"error": fmt.Sprintf("Key 名称 %q 已被配置文件 server.api_keys 占用，请换一个名称", name),
			})
			return
		}
	}
	key, err := s.deps.ManagedKeys.Create(body.Name, body.Note, body.ExpiresAt)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	log.Printf("看板创建虚拟 Key: %s（来源 %s）", key.Name, r.RemoteAddr)
	writeJSON(w, http.StatusCreated, map[string]any{
		"name":       key.Name,
		"secret":     key.Secret,
		"note":       key.Note,
		"created_at": key.CreatedAt,
		"expires_at": key.ExpiresAt,
	})
}

// handleKeyRevoke 撤销一把托管虚拟 Key（配置里的 Key 不可在此撤销）。
func (s *Server) handleKeyRevoke(w http.ResponseWriter, r *http.Request) {
	if s.deps.ManagedKeys == nil {
		writeJSON(w, http.StatusNotImplemented, map[string]any{"error": "托管 Key 未启用（server.key_file 未配置）"})
		return
	}
	name := chi.URLParam(r, "name")
	cfg := s.deps.Config.Get()
	for _, k := range cfg.Server.APIKeys {
		if k.Name == name {
			writeJSON(w, http.StatusBadRequest, map[string]any{
				"error": fmt.Sprintf("Key %q 由配置文件 server.api_keys 声明，请在配置中删除", name),
			})
			return
		}
	}
	if err := s.deps.ManagedKeys.Revoke(name); err != nil {
		if errors.Is(err, identity.ErrManagedKeyNotFound) {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": fmt.Sprintf("托管 Key %q 不存在", name)})
			return
		}
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	log.Printf("看板撤销虚拟 Key: %s（来源 %s）", name, r.RemoteAddr)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "name": name})
}
