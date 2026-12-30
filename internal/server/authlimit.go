package server

import (
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

// authFailLimiter 按客户端 IP 统计认证失败次数，窗口内超限后短暂拒绝，
// 防止虚拟 Key 被暴力枚举。计数只在内存里，重启归零。
type authFailLimiter struct {
	mu      sync.Mutex
	entries map[string]*authFailEntry
}

type authFailEntry struct {
	count   int
	resetAt time.Time
}

func newAuthFailLimiter() *authFailLimiter {
	return &authFailLimiter{entries: make(map[string]*authFailEntry)}
}

// allow 判断该 IP 当前是否还可以尝试认证；被限流时返回 false 与建议的重试等待。
func (l *authFailLimiter) allow(ip string, limit int, window time.Duration, now time.Time) (bool, time.Duration) {
	if limit <= 0 {
		return true, 0
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	e, ok := l.entries[ip]
	if !ok || now.After(e.resetAt) {
		return true, 0
	}
	if e.count >= limit {
		return false, e.resetAt.Sub(now)
	}
	return true, 0
}

// fail 记录一次认证失败。窗口过期则从 1 重新计数。
func (l *authFailLimiter) fail(ip string, window time.Duration, now time.Time) {
	if window <= 0 {
		window = time.Minute
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	e, ok := l.entries[ip]
	if !ok || now.After(e.resetAt) {
		// 顺手清理过期条目，避免大量伪造 IP 撑大内存。
		if len(l.entries) > 4096 {
			for k, v := range l.entries {
				if now.After(v.resetAt) {
					delete(l.entries, k)
				}
			}
		}
		l.entries[ip] = &authFailEntry{count: 1, resetAt: now.Add(window)}
		return
	}
	e.count++
}

// succeed 在认证成功后清掉该 IP 的失败计数（NAT 后的正常客户端不受牵连）。
func (l *authFailLimiter) succeed(ip string) {
	l.mu.Lock()
	delete(l.entries, ip)
	l.mu.Unlock()
}

// clientIP 取用于限流的客户端 IP。
//
// 直连时用 RemoteAddr；当请求来自本机回环（反向代理，如 Caddy 反代到
// 127.0.0.1）时，取 X-Forwarded-For 最右侧一项——那是代理追加的真实对端地址。
// 非回环来源不信任该头，防止客户端伪造 IP 绕过限流。
func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	if isLoopbackIP(host) {
		if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
			parts := strings.Split(xff, ",")
			last := strings.TrimSpace(parts[len(parts)-1])
			if last != "" {
				return last
			}
		}
	}
	if host == "" {
		return "unknown"
	}
	return host
}

func isLoopbackIP(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
