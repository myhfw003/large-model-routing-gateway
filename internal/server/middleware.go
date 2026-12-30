package server

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"log"
	"net/http"
	"runtime/debug"
	"strconv"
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
	// ctxStickyKey 保存本次请求的会话键：裁剪上下文会改变消息列表，
	// 会话键必须在裁剪之前算好，后面才能按同一个键记粘性状态。
	ctxStickyKey
	// ctxHelperKind 保存识别出的辅助请求类型（如 agent_summary），
	// 写决策记录时落到 Kind 字段，分类器也不再为它调用模型。
	ctxHelperKind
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
		// 没有任何可用 Key：显式允许匿名时才放行；否则一律拒绝，提示先创建 Key。
		// 不能再按「空密钥环=匿名模式」放行——网关允许零 Key 启动后，那样会让业务面裸奔。
		if keys.Empty() {
			if cfg.Server.AllowAnonymous {
				next.ServeHTTP(w, r)
				return
			}
			writeAuthError(w, protocolForPath(r.URL.Path), "网关尚未创建任何虚拟 Key，请先在看板或执行 llmgw key create 创建")
			return
		}

		protocol := protocolForPath(r.URL.Path)
		ip := clientIP(r)
		now := time.Now()
		limit := cfg.Server.AuthFailLimit
		window := cfg.Server.AuthFailWindow.Std()
		if ok, wait := s.authFails.allow(ip, limit, window, now); !ok {
			secs := int(wait.Seconds())
			if secs < 1 {
				secs = 1
			}
			w.Header().Set("Retry-After", strconv.Itoa(secs))
			writeErrorFor(w, protocol, http.StatusTooManyRequests, "rate_limit_exceeded",
				"认证失败次数过多，请稍后再试", "rate_limit_exceeded")
			return
		}
		failAuth := func(msg string) {
			s.authFails.fail(ip, window, now)
			writeAuthError(w, protocol, msg)
		}

		found := identity.ExtractKeys(cfg.Agents.AuthHeaders, r.Header.Get)
		secret, present, conflict := identity.PrimaryKey(cfg.Agents.AuthHeaders, found)
		if !present || conflict {
			failAuth("缺少认证信息或认证头冲突")
			return
		}
		client, ok := keys.Lookup(secret)
		if !ok {
			failAuth("虚拟 Key 无效")
			return
		}
		s.authFails.succeed(ip)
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

		// 并发槽位满时按 queue_wait_ms 短暂排队（参考 magpie 的并发 lane），
		// 排队等不到再 429；queue_wait_ms=0 时立即拒绝（原行为）。
		var release func()
		var ok bool
		if wait := time.Duration(cfg.Isolation.Limits.QueueWaitMillis) * time.Millisecond; wait > 0 {
			release, ok = s.limiter.AcquireWait(r.Context(), key, per.Concurrent, cfg.Isolation.Limits.Global.Concurrent, wait)
		} else {
			release, ok = s.limiter.Acquire(key, per.Concurrent, cfg.Isolation.Limits.Global.Concurrent)
		}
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

// recoverPanic 兜住 handler 里的 panic。
//
// net/http 默认只打一行日志然后关连接，客户端看到的是「空响应 + 连接被重置」，
// 排查时无从下手。这里至少保证：panic 值、请求标识与调用栈进日志，
// 且响应头还没写出去时给客户端一个 500。
//
// 已经写出响应头（流式响应进行到一半）时不能再写，只会记录并停止；
// 这与 net/http 的行为一致，客户端会看到流中断。
func recoverPanic(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			v := recover()
			if v == nil {
				return
			}
			// http.ErrAbortHandler 是「主动放弃这次响应」的约定用法，继续上抛。
			if v == http.ErrAbortHandler {
				panic(v)
			}
			log.Printf("panic 恢复：%s %s（request_id=%s agent=%s）: %v\n%s",
				r.Method, r.URL.Path, requestID(r), clientName(r), v, debug.Stack())
			w.WriteHeader(http.StatusInternalServerError)
		}()
		next.ServeHTTP(w, r)
	})
}

// upstreamSessionID 生成可以放进 HTTP 头的会话标识：客户端自带的会话头原样用
// （只接受可见 ASCII，否则哈希）；没有就用会话键的哈希（会话键含 NUL 分隔符）。
func upstreamSessionID(r *http.Request, sessionKey string) string {
	if sid := sessionHeader(r); sid != "" && headerSafe(sid) {
		return sid
	}
	sum := sha256.Sum256([]byte(sessionKey))
	return hex.EncodeToString(sum[:16])
}

func headerSafe(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < 0x21 || s[i] > 0x7e {
			return false
		}
	}
	return len(s) <= 128
}

// sessionHeader 取客户端自带的会话标识：X-GW-Session 优先，其次 X-Conversation-ID。
func sessionHeader(r *http.Request) string {
	if v := strings.TrimSpace(r.Header.Get("X-GW-Session")); v != "" {
		return v
	}
	return strings.TrimSpace(r.Header.Get("X-Conversation-ID"))
}

// sessionHash 返回本次请求会话键的短哈希（16 位十六进制）。
//
// 只用于用量/决策日志按会话汇总成本：不含消息正文，也不暴露客户端自带的
// 会话标识原文（参考 magpie 的会话历史不留消息正文）。
func sessionHash(r *http.Request) string {
	key, _ := r.Context().Value(ctxStickyKey).(string)
	if key == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:8])
}
