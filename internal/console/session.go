package console

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// sessionStore 是管理端的会话表。cookie 里放随机会话 ID，
// 表在内存里并可选落盘（admin_ui.session_file），重启后登录状态保留。
type sessionStore struct {
	mu     sync.Mutex
	ttl    time.Duration
	path   string
	tokens map[string]time.Time
}

func newSessionStore(ttl time.Duration, path string) *sessionStore {
	s := &sessionStore{ttl: ttl, path: path, tokens: map[string]time.Time{}}
	s.load()
	return s
}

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
		log.Printf("管理端会话存档 %s 解析失败，按无历史会话处理: %v", s.path, err)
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
	log.Printf("管理端会话存档 %s 已恢复 %d 个会话", s.path, len(s.tokens))
}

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
		log.Printf("管理端会话存档目录 %s 不可写: %v", dir, err)
		return
	}
	tmp, err := os.CreateTemp(dir, ".admin-console-sessions-*.json")
	if err != nil {
		log.Printf("管理端会话存档临时文件创建失败: %v", err)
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
		log.Printf("管理端会话存档写入失败: %v", err)
	}
}

func (s *sessionStore) create() string {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return strconv.FormatInt(time.Now().UnixNano(), 16)
	}
	sid := hex.EncodeToString(raw)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.tokens[sid] = time.Now().Add(s.ttl)
	s.persist()
	return sid
}

// valid 判断会话是否有效；剩余时间不足一半时自动续期。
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

func (s *sessionStore) drop(sid string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.tokens[sid]; !ok {
		return
	}
	delete(s.tokens, sid)
	s.persist()
}

// loginGuard 限制同一来源的登录尝试次数，避免密码被暴力猜解。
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

func (g *loginGuard) allow(ip string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	now := time.Now()
	rec, ok := g.records[ip]
	if !ok || now.After(rec.reset) {
		g.records[ip] = &loginRecord{count: 1, reset: now.Add(g.window)}
		return true
	}
	if rec.count >= g.limit {
		return false
	}
	rec.count++
	return true
}

// clientIP 取来源 IP。回环反代（Caddy）场景取 X-Forwarded-For 最右项，
// 非回环来源不信任该头。
func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	if isLoopbackHost(host) {
		if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
			parts := strings.Split(xff, ",")
			if last := strings.TrimSpace(parts[len(parts)-1]); last != "" {
				return last
			}
		}
	}
	if host == "" {
		return "unknown"
	}
	return host
}

func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
