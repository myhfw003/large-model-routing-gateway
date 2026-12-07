package cache

import (
	"context"
	"sync"
	"time"
)

// Memory 是带 TTL 的进程内 L1 缓存。
type Memory struct {
	mu    sync.Mutex
	items map[string]memoryItem
}

type memoryItem struct {
	entry   Entry
	expires time.Time
}

// NewMemory 创建内存缓存。
func NewMemory() *Memory {
	return &Memory{items: make(map[string]memoryItem)}
}

// Get 读取未过期条目。
func (m *Memory) Get(_ context.Context, key string) (Entry, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	item, ok := m.items[key]
	if !ok {
		return Entry{}, false
	}
	if !item.expires.IsZero() && time.Now().After(item.expires) {
		delete(m.items, key)
		return Entry{}, false
	}
	return item.entry, true
}

// Set 写入条目；ttl<=0 时使用 24 小时。
func (m *Memory) Set(_ context.Context, key string, entry Entry, ttl time.Duration) {
	if ttl <= 0 {
		ttl = 24 * time.Hour
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.items[key] = memoryItem{entry: entry, expires: time.Now().Add(ttl)}
}
