package server

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"net/http"
	"strings"
	"time"

	"github.com/myhfw003/large-model-routing-gateway/internal/identity"
)

type ctxKey int

const (
	ctxRequestID ctxKey = iota
	ctxClient
	// ctxDeferredReplay 标记由延迟队列回放的请求，避免再次入队。
	ctxDeferredReplay
)

func withRequestID(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := r.Header.Get("X-Request-Id")
		if id == "" || len(id) > 128 {
			id = newRequestID()
		}
		w.Header().Set("X-Request-Id", id)
		ctx := context.WithValue(r.Context(), ctxRequestID, id)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// authenticate 归一化认证头并校验虚拟 Key（§4.10）。
func (s *Server) authenticate(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cfg := s.cfg.Get()

		keys := s.keyring()
		// 匿名模式：没有配置任何可用 Key 且显式允许时放行。
		if keys.Empty() {
			next.ServeHTTP(w, r)
			return
		}

		found := identity.ExtractKeys(cfg.Agents.AuthHeaders, r.Header.Get)
		secret, present, conflict := identity.PrimaryKey(cfg.Agents.AuthHeaders, found)
		protocol := protocolForPath(r.URL.Path)
		if !present || conflict {
			writeAuthError(w, protocol, "缺少认证信息或认证头冲突")
			return
		}
		client, ok := keys.Lookup(secret)
		if !ok {
			writeAuthError(w, protocol, "虚拟 Key 无效")
			return
		}
		ctx := context.WithValue(r.Context(), ctxClient, client)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func writeAuthError(w http.ResponseWriter, protocol, msg string) {
	w.Header().Set("WWW-Authenticate", `Bearer realm="llmgw"`)
	writeErrorFor(w, protocol, http.StatusUnauthorized, "authentication_error", msg, "invalid_api_key")
}

// rateLimit 按 (clientID, agent) 做 RPM 与并发限制（§4.14）。
func (s *Server) rateLimit(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cfg := s.cfg.Get()
		agents := s.agentRegistry()
		agentName := agents.Identify(
			r.URL.Path,
			r.Header.Get(agents.IdentifyHeader()),
			r.UserAgent(),
			r.Header.Get("anthropic-beta"),
		)
		key := limitKey(clientName(r), agentName)
		per := cfg.Isolation.Limits.PerAgent

		release, ok := s.limiter.Acquire(key, per.Concurrent, cfg.Isolation.Limits.Global.Concurrent)
		if !ok {
			writeErrorFor(w, protocolForPath(r.URL.Path), http.StatusTooManyRequests,
				"rate_limit_exceeded", "并发请求数超过限制", "rate_limit_exceeded")
			return
		}
		defer release()

		if !s.limiter.AllowRequests(key, per.RPM, time.Now()) {
			w.Header().Set("Retry-After", "60")
			writeErrorFor(w, protocolForPath(r.URL.Path), http.StatusTooManyRequests,
				"rate_limit_exceeded", "请求速率超过每分钟限额", "rate_limit_exceeded")
			return
		}
		next.ServeHTTP(w, r)
	})
}

func limitKey(client, agent string) string { return client + "\x00" + agent }

// protocolForPath 在认证失败等早期阶段按路径推断入站协议。
func protocolForPath(path string) string {
	switch {
	case strings.Contains(path, "/v1/messages"):
		return "messages"
	case strings.Contains(path, "/v1/responses"):
		return "responses"
	default:
		return "chat"
	}
}

func requestID(r *http.Request) string {
	if v, ok := r.Context().Value(ctxRequestID).(string); ok {
		return v
	}
	return ""
}

func clientName(r *http.Request) string {
	if c, ok := r.Context().Value(ctxClient).(identity.Client); ok {
		return c.Name
	}
	return ""
}

func newRequestID() string {
	var b [12]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "req-unknown"
	}
	return "req-" + hex.EncodeToString(b[:])
}
