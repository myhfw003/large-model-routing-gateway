package server

import (
	"sync"
	"time"
)

// 会话缓存命中量（§7 / §4.14）：记住每个会话上一轮被上游缓存命中的 token 数。
//
// 为什么 TPM 要按「新增 token」计：Claude Code 每轮把整段对话重发一次，
// 一次请求 30 万输入 token 里 99% 是上一轮已经算过的内容，上游按缓存价计费，
// 也不会产生新的推理成本。把这部分算进每分钟 token 限额，闸门会在真实用量
// 远没到上限时就误拒请求——2026-12-15 在 247 上就是这么把正常请求挡掉的。
//
// 记的是上游 usage 里的 cache_read_tokens（实测口径），不是估算值；
// 只有当前缀稳定（上一轮的 system、工具定义、历史逐字未变）时才拿它抵扣，
// 否则缓存必然失效，整段请求都要按新增算。
type cachedTokens struct {
	mu       sync.Mutex
	sessions map[string]cachedEntry
	order    []string // 按最近使用排序，最旧在前
	max      int
	ttl      time.Duration
	now      func() time.Time
}

type cachedEntry struct {
	cached  int
	updated time.Time
}

// newCachedTokens 创建缓存命中量跟踪器。ttl 为 0 时用默认 30 分钟。
func newCachedTokens(max int, ttl time.Duration) *cachedTokens {
	if max < 1 {
		max = 256
	}
	if ttl <= 0 {
		ttl = 30 * time.Minute
	}
	return &cachedTokens{
		sessions: make(map[string]cachedEntry, max),
		max:      max,
		ttl:      ttl,
		now:      time.Now,
	}
}

// Get 返回该会话上一轮被缓存命中的 token 数；没有或已过期时返回 0。
func (t *cachedTokens) Get(key string) int {
	if t == nil || key == "" {
		return 0
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	e, ok := t.sessions[key]
	if !ok {
		return 0
	}
	if t.ttl > 0 && t.now().Sub(e.updated) > t.ttl {
		delete(t.sessions, key)
		return 0
	}
	return e.cached
}

// Put 记住该会话这一轮被缓存命中的 token 数。
func (t *cachedTokens) Put(key string, cached int) {
	if t == nil || key == "" || cached <= 0 {
		return
	}
	now := t.now()
	t.mu.Lock()
	defer t.mu.Unlock()
	if _, exists := t.sessions[key]; !exists {
		t.order = append(t.order, key)
	}
	t.sessions[key] = cachedEntry{cached: cached, updated: now}
	for len(t.order) > t.max {
		oldest := t.order[0]
		t.order = t.order[1:]
		delete(t.sessions, oldest)
	}
}

// Len 返回当前记住的会话数，供测试与状态展示使用。
func (t *cachedTokens) Len() int {
	if t == nil {
		return 0
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.sessions)
}
