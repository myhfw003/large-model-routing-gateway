package cache

import (
	"context"
	"sort"
	"sync"
	"time"
)

// 默认上限。缓存键包含整条规范化请求，几乎每个不同 prompt 都是新键，
// 条目里又是完整响应体；不设上限时低命中率场景下等于只写不删。
const (
	defaultMaxEntries = 1024
	defaultMaxBytes   = 256 << 20 // 256 MiB
)

// Memory 是带 TTL 的进程内 L1 缓存。
//
// 过期条目是惰性删除（Get 命中时才删），所以必须另外设上限：
// 否则每个新请求都占一份内存，直到进程被 OOM 杀掉。
// 淘汰在写入路径上做，不另起后台 goroutine，避免又多一套生命周期管理。
type Memory struct {
	mu         sync.Mutex
	items      map[string]memoryItem
	maxEntries int
	maxBytes   int64
	bytes      int64 // 当前条目 body 的字节总数（近似值，用于字节上限）
}

type memoryItem struct {
	entry   Entry
	expires time.Time
}

// NewMemory 创建内存缓存。maxEntries / maxBytes <= 0 时用默认值。
func NewMemory(maxEntries int, maxBytes int64) *Memory {
	if maxEntries <= 0 {
		maxEntries = defaultMaxEntries
	}
	if maxBytes <= 0 {
		maxBytes = defaultMaxBytes
	}
	return &Memory{
		items:      make(map[string]memoryItem),
		maxEntries: maxEntries,
		maxBytes:   maxBytes,
	}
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
		m.bytes -= int64(len(item.entry.Body))
		delete(m.items, key)
		return Entry{}, false
	}
	return item.entry, true
}

// Set 写入条目；ttl<=0 时使用 24 小时。写入后超出上限则按过期时间淘汰。
func (m *Memory) Set(_ context.Context, key string, entry Entry, ttl time.Duration) {
	if ttl <= 0 {
		ttl = 24 * time.Hour
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if old, ok := m.items[key]; ok {
		m.bytes -= int64(len(old.entry.Body))
	}
	m.items[key] = memoryItem{entry: entry, expires: time.Now().Add(ttl)}
	m.bytes += int64(len(entry.Body))
	if len(m.items) > m.maxEntries || m.bytes > m.maxBytes {
		m.evictLocked()
	}
}

// evictLocked 在超出上限时清理。调用方必须持有 m.mu。
//
// 先删过期条目（反正也读不到），还不够就按过期时间从早到晚淘汰，
// 直到回到上限的 90%，避免每次写入都触发一轮全量排序。
func (m *Memory) evictLocked() {
	now := time.Now()
	keys := make([]string, 0, len(m.items))
	for k, item := range m.items {
		if !item.expires.IsZero() && now.After(item.expires) {
			m.bytes -= int64(len(item.entry.Body))
			delete(m.items, k)
			continue
		}
		keys = append(keys, k)
	}
	targetEntries := m.maxEntries * 9 / 10
	targetBytes := m.maxBytes * 9 / 10
	if len(m.items) <= targetEntries && m.bytes <= targetBytes {
		return
	}
	// 按过期时间升序：先过期的先淘汰。
	sort.Slice(keys, func(i, j int) bool {
		return m.items[keys[i]].expires.Before(m.items[keys[j]].expires)
	})
	for _, k := range keys {
		if len(m.items) <= targetEntries && m.bytes <= targetBytes {
			return
		}
		m.bytes -= int64(len(m.items[k].entry.Body))
		delete(m.items, k)
	}
}

// Len 返回当前条目数（测试与运维观测用）。
func (m *Memory) Len() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.items)
}

// Bytes 返回当前 body 字节总数（测试与运维观测用）。
func (m *Memory) Bytes() int64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.bytes
}
