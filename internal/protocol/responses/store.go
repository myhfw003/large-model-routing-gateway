package responses

import (
	"context"
	"sync"
	"time"

	"github.com/myhfw003/large-model-routing-gateway/internal/protocol/ir"
)

// Session 是 Responses API 的会话状态：展开后的 messages 与本次输出（§4.6）。
type Session struct {
	ID        string
	Messages  []ir.Message
	CreatedAt time.Time
}

// Store 按 clientID 隔离保存会话；M4 接入 Redis 实现，M3 先用内存实现。
type Store interface {
	Get(ctx context.Context, clientID, id string) (Session, bool)
	Put(ctx context.Context, clientID string, s Session, ttl time.Duration)
}

// MemoryStore 是带 TTL 的进程内实现，重启后会话丢失。
type MemoryStore struct {
	mu    sync.Mutex
	items map[string]memoryItem
}

type memoryItem struct {
	session Session
	expires time.Time
}

// NewMemoryStore 创建内存会话存储。
func NewMemoryStore() *MemoryStore {
	return &MemoryStore{items: make(map[string]memoryItem)}
}

func storeKey(clientID, id string) string { return clientID + "\x00" + id }

// Get 读取会话并校验归属；过期条目按未找到处理。
func (m *MemoryStore) Get(_ context.Context, clientID, id string) (Session, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	key := storeKey(clientID, id)
	item, ok := m.items[key]
	if !ok {
		return Session{}, false
	}
	if !item.expires.IsZero() && time.Now().After(item.expires) {
		delete(m.items, key)
		return Session{}, false
	}
	return item.session, true
}

// Put 写入会话，ttl<=0 时不过期。
func (m *MemoryStore) Put(_ context.Context, clientID string, s Session, ttl time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if s.CreatedAt.IsZero() {
		s.CreatedAt = time.Now()
	}
	var expires time.Time
	if ttl > 0 {
		expires = time.Now().Add(ttl)
	}
	m.items[storeKey(clientID, s.ID)] = memoryItem{session: s, expires: expires}
}
