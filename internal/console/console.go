package console

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"
)

const sessionCookie = "llmgw_console_session"

const uiVersionPlaceholder = "__UI_VERSION__"

// Deps 是管理端页面的依赖。
type Deps struct {
	// AdminAddr 是本机管理 API 地址（默认 127.0.0.1:10008），管理操作全部代理给它。
	AdminAddr string
	// AdminToken 是管理 API 的 Bearer 令牌，只在服务端注入，不下发浏览器。
	AdminToken  string
	Version     string
	Credentials *CredentialStore
	SessionTTL  time.Duration
	SessionFile string
	Start       time.Time
	HTTPClient  *http.Client
}

// loopbackDialAddr 把监听地址转成回环地址，管理端页面与管理 API 同进程、
// 同端口（挂在 /console/ 下），自代理必须连回环。
func loopbackDialAddr(addr string) (string, error) {
	host, port, err := net.SplitHostPort(strings.TrimSpace(addr))
	if err != nil {
		return "", fmt.Errorf("管理端缺少合法的管理 API 地址 %q", addr)
	}
	if port == "" {
		return "", errors.New("管理 API 地址缺少端口")
	}
	switch strings.ToLower(host) {
	case "", "0.0.0.0", "::", "[::]":
		host = "127.0.0.1"
	}
	return net.JoinHostPort(host, port), nil
}

// Server 是管理端页面的 listener。
type Server struct {
	deps     Deps
	mux      http.Handler
	sessions *sessionStore
	login    *loginGuard
	start    time.Time
	client   *http.Client
}

// New 组装管理端路由。
func New(d Deps) (*Server, error) {
	if d.Credentials == nil {
		return nil, errors.New("管理端缺少管理员凭据")
	}
	if d.AdminToken == "" {
		return nil, errors.New("管理端缺少管理 API 令牌")
	}
	adminAddr, err := loopbackDialAddr(d.AdminAddr)
	if err != nil {
		return nil, err
	}
	d.AdminAddr = adminAddr
	if d.SessionTTL <= 0 {
		d.SessionTTL = 12 * time.Hour
	}
	if d.Start.IsZero() {
		d.Start = time.Now()
	}
	client := d.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 120 * time.Second}
	}
	s := &Server{
		deps:     d,
		sessions: newSessionStore(d.SessionTTL, d.SessionFile),
		login:    newLoginGuard(10, 5*time.Minute),
		start:    d.Start,
		client:   client,
	}

	r := chi.NewRouter()
	r.Use(securityHeaders)
	r.Get("/", s.handleIndex)
	r.Get("/favicon.ico", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	r.Get("/app.css", func(w http.ResponseWriter, r *http.Request) {
		serveAsset(w, r, "app.css", "text/css; charset=utf-8")
	})
	r.Get("/app.js", func(w http.ResponseWriter, r *http.Request) {
		serveAsset(w, r, "app.js", "text/javascript; charset=utf-8")
	})
	r.Post("/api/login", s.handleLogin)
	r.Post("/api/logout", s.handleLogout)
	r.Get("/api/session", s.handleSession)
	r.Group(func(r chi.Router) {
		r.Use(s.requireSession)
		r.Post("/api/password", s.handlePassword)
		r.Handle("/api/admin/*", http.HandlerFunc(s.handleAdminProxy))
	})
	s.mux = r
	return s, nil
}

// Handler 返回管理端 handler，便于测试与挂载到管理面端口。
func (s *Server) Handler() http.Handler { return s.mux }

func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("Content-Security-Policy",
			"default-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data:; frame-ancestors 'none'")
		next.ServeHTTP(w, r)
	})
}

/* ---------- 静态资源 ---------- */

func (s *Server) handleIndex(w http.ResponseWriter, r *http.Request) {
	data, err := fs.ReadFile(assetFS, "assets/index.html")
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "管理端页面缺失"})
		return
	}
	page := strings.ReplaceAll(string(data), uiVersionPlaceholder, uiVersion())
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(page))
}

var (
	assetETags    = map[string]string{}
	assetETagOnce sync.Once
)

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

func uiVersion() string {
	computeAssetETags()
	return assetETags["app.js"]
}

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

/* ---------- 登录会话 ---------- */

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	ip := clientIP(r)
	if !s.login.allow(ip) {
		writeJSON(w, http.StatusTooManyRequests, map[string]any{"error": "尝试过于频繁，请稍后再试"})
		return
	}
	var body struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "请求格式错误"})
		return
	}
	if !s.deps.Credentials.Verify(body.Username, body.Password) {
		log.Printf("管理端登录失败，来源 %s，用户名 %q", ip, body.Username)
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "用户名或密码错误"})
		return
	}
	sid := s.sessions.create()
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookie,
		Value:    sid,
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
		Secure:   isHTTPS(r),
		MaxAge:   int(s.deps.SessionTTL.Seconds()),
	})
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "username": s.deps.Credentials.Username(),
		"expires_in": int(s.deps.SessionTTL.Seconds()),
	})
}

func isHTTPS(r *http.Request) bool {
	return r.TLS != nil || strings.EqualFold(strings.TrimSpace(r.Header.Get("X-Forwarded-Proto")), "https")
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(sessionCookie); err == nil {
		s.sessions.drop(c.Value)
	}
	http.SetCookie(w, &http.Cookie{
		Name: sessionCookie, Value: "", Path: "/", HttpOnly: true,
		SameSite: http.SameSiteStrictMode, Secure: isHTTPS(r), MaxAge: -1,
	})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleSession(w http.ResponseWriter, r *http.Request) {
	if !s.sessionValid(r) {
		writeJSON(w, http.StatusOK, map[string]any{"authenticated": false})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"authenticated": true,
		"username":      s.deps.Credentials.Username(),
		"version":       s.deps.Version,
	})
}

func (s *Server) sessionValid(r *http.Request) bool {
	c, err := r.Cookie(sessionCookie)
	if err != nil || c.Value == "" {
		return false
	}
	_, ok := s.sessions.valid(c.Value)
	return ok
}

func (s *Server) requireSession(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !s.sessionValid(r) {
			writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "未登录或会话已过期"})
			return
		}
		next.ServeHTTP(w, r)
	})
}

// handlePassword 修改管理员密码（需登录 + 校验原密码）。
func (s *Server) handlePassword(w http.ResponseWriter, r *http.Request) {
	var body struct {
		OldPassword string `json:"old_password"`
		NewPassword string `json:"new_password"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8192)).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "请求格式错误"})
		return
	}
	err := s.deps.Credentials.ChangePassword(s.deps.Credentials.Username(), body.OldPassword, body.NewPassword)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	log.Printf("管理端密码已修改（来源 %s）", clientIP(r))
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

/* ---------- 管理 API 代理 ---------- */

// handleAdminProxy 把 /api/admin/<path> 转发到本机管理 API 的 /admin/<path>，
// 由服务端注入 Bearer 令牌。浏览器永远拿不到管理令牌。
func (s *Server) handleAdminProxy(w http.ResponseWriter, r *http.Request) {
	wildcard := strings.TrimPrefix(chi.URLParam(r, "*"), "/")
	if wildcard == "" || strings.Contains(wildcard, "..") {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "非法路径"})
		return
	}
	target := url.URL{
		Scheme:   "http",
		Host:     s.deps.AdminAddr,
		Path:     "/admin/" + wildcard,
		RawQuery: r.URL.RawQuery,
	}
	var body io.Reader
	if r.Body != nil && (r.Method == http.MethodPost || r.Method == http.MethodPut || r.Method == http.MethodPatch) {
		body = http.MaxBytesReader(w, r.Body, 4<<20)
	}
	req, err := http.NewRequestWithContext(r.Context(), r.Method, target.String(), body)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	if ct := r.Header.Get("Content-Type"); ct != "" {
		req.Header.Set("Content-Type", ct)
	}
	req.Header.Set("Authorization", "Bearer "+s.deps.AdminToken)
	if rid := r.Header.Get("X-Request-Id"); rid != "" {
		req.Header.Set("X-Request-Id", rid)
	}

	resp, err := s.client.Do(req)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": fmt.Sprintf("管理 API 不可达: %v", err)})
		return
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": fmt.Sprintf("读取管理 API 响应失败: %v", err)})
		return
	}
	if ct := resp.Header.Get("Content-Type"); ct != "" {
		w.Header().Set("Content-Type", ct)
	}
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(data)
}
