package server

import (
	"net/http"
	"sync"
	"time"

	"github.com/myhfw003/large-model-routing-gateway/internal/protocol/ir"
	"github.com/myhfw003/large-model-routing-gateway/internal/router"
)

// 会话粘性（§7）：记住每个会话上一轮实际调用的模型。
//
// 上游的自动前缀缓存按模型存：换模型就要把整段上下文按全价重发一遍。
// 2026-12-15 实测同一段对话里，连续用同一个模型的请求缓存命中率 96.8%，
// 换模型的请求只有 58.8%，未命中输入从每次 3 千 token 涨到 3.3 万。
//
// 粘性只是给上一轮用过的模型一点效用加成，不改档位与付费属性的硬规则：
// 订阅模型跨档位（M4 与 M3.1-Flash）差 10 倍窗口消耗，那不是缓存能换回来的。
type stickyTracker struct {
	mu       sync.Mutex
	sessions map[string]stickyEntry
	order    []string // 按最近使用排序，最旧在前
	max      int
	ttl      time.Duration
	now      func() time.Time
}

type stickyEntry struct {
	model   string // provider/model
	updated time.Time
}

// newStickyTracker 创建粘性跟踪器。ttl 为 0 时用默认 30 分钟。
func newStickyTracker(max int, ttl time.Duration) *stickyTracker {
	if max < 1 {
		max = 256
	}
	if ttl <= 0 {
		ttl = 30 * time.Minute
	}
	return &stickyTracker{
		sessions: make(map[string]stickyEntry, max),
		max:      max,
		ttl:      ttl,
		now:      time.Now,
	}
}

// Get 返回该会话上一轮实际使用的模型；没有或已过期时返回空串。
func (t *stickyTracker) Get(key string) string {
	if t == nil || key == "" {
		return ""
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	e, ok := t.sessions[key]
	if !ok {
		return ""
	}
	if t.ttl > 0 && t.now().Sub(e.updated) > t.ttl {
		delete(t.sessions, key)
		return ""
	}
	return e.model
}

// Put 记住该会话这一轮实际使用的模型。
func (t *stickyTracker) Put(key, model string) {
	if t == nil || key == "" || model == "" {
		return
	}
	now := t.now()
	t.mu.Lock()
	defer t.mu.Unlock()
	if _, exists := t.sessions[key]; !exists {
		t.order = append(t.order, key)
	}
	t.sessions[key] = stickyEntry{model: model, updated: now}
	for len(t.order) > t.max {
		oldest := t.order[0]
		t.order = t.order[1:]
		delete(t.sessions, oldest)
	}
}

// Len 返回当前记住的会话数，供状态展示与测试使用。
func (t *stickyTracker) Len() int {
	if t == nil {
		return 0
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.sessions)
}

// stickyKey 取本次请求的会话键。
func stickyKey(r *http.Request) string {
	if r == nil {
		return ""
	}
	key, _ := r.Context().Value(ctxStickyKey).(string)
	return key
}

// noteModelSwitch 记录本轮是否换了模型，并把实际使用的模型记为会话的下一轮粘性目标。
//
// 换模型要把整段上下文按全价重发一遍（上游的自动前缀缓存按模型存），
// 这件事以前只体现在账单里，现在写进决策日志与用量明细，能直接看见。
func (s *Server) noteModelSwitch(r *http.Request, req *ir.Request, decision *router.Decision) {
	actual := decision.Provider + "/" + decision.Model
	prev := req.StickyModel
	decision.StickyModel = prev
	switch {
	case prev == "":
	case prev == actual:
		decision.Sticky = true
	default:
		decision.Switched = true
		decision.SwitchedFrom = prev
	}
	s.sticky.Put(stickyKey(r), actual)
}
