package server

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"net/http"

	"github.com/yourorg/large-model-routing-gateway/internal/identity"
)

type ctxKey int

const (
	ctxRequestID ctxKey = iota
	ctxClient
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
		if !present || conflict {
			writeAuthError(w, "缺少认证信息或认证头冲突")
			return
		}
		client, ok := keys.Lookup(secret)
		if !ok {
			writeAuthError(w, "虚拟 Key 无效")
			return
		}
		ctx := context.WithValue(r.Context(), ctxClient, client)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func writeAuthError(w http.ResponseWriter, msg string) {
	if w.Header().Get("X-Request-Id") != "" {
		w.Header().Set("WWW-Authenticate", `Bearer realm="llmgw"`)
	}
	writeErrorJSON(w, http.StatusUnauthorized, "authentication_error", msg, "invalid_api_key")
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
