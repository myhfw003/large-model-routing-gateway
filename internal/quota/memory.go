package quota

import (
	"context"
	"sync"
	"time"
)

// MemoryBackend 是进程内额度存储，用于单进程运行与测试；重启后在途预扣丢失。
type MemoryBackend struct {
	mu       sync.Mutex
	snaps    map[string]Snapshot
	inflight map[string]map[string]inflightEntry
	cooldown map[string]time.Time
	cons     map[string]float64
}

type inflightEntry struct {
	pct     float64
	expires time.Time
}

// NewMemoryBackend 创建内存后端。
func NewMemoryBackend() *MemoryBackend {
	return &MemoryBackend{
		snaps:    make(map[string]Snapshot),
		inflight: make(map[string]map[string]inflightEntry),
		cooldown: make(map[string]time.Time),
		cons:     make(map[string]float64),
	}
}

func (b *MemoryBackend) GetSnapshot(_ context.Context, plan string) (Snapshot, bool, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	s, ok := b.snaps[plan]
	return s, ok, nil
}

func (b *MemoryBackend) SetSnapshot(_ context.Context, plan string, s Snapshot) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.snaps[plan] = s
	return nil
}

func (b *MemoryBackend) InflightPct(_ context.Context, plan string, now time.Time) (float64, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.pruneLocked(plan, now), nil
}

func (b *MemoryBackend) Reserve(_ context.Context, plan, token string, pct, estPct, safetyPct float64, ttl time.Duration, now time.Time) (bool, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	sum := b.pruneLocked(plan, now)
	if pct-sum-safetyPct < estPct {
		return false, nil
	}
	if b.inflight[plan] == nil {
		b.inflight[plan] = make(map[string]inflightEntry)
	}
	b.inflight[plan][token] = inflightEntry{pct: estPct, expires: now.Add(ttl)}
	return true, nil
}

func (b *MemoryBackend) Settle(_ context.Context, plan, token string, pct float64) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if entries, ok := b.inflight[plan]; ok {
		if e, exists := entries[token]; exists {
			e.pct = pct
			entries[token] = e
		}
	}
	return nil
}

func (b *MemoryBackend) Release(_ context.Context, plan, token string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.inflight[plan], token)
	return nil
}

func (b *MemoryBackend) GetCooldown(_ context.Context, plan string) (time.Time, bool, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	until, ok := b.cooldown[plan]
	return until, ok && time.Now().Before(until), nil
}

func (b *MemoryBackend) SetCooldown(_ context.Context, plan string, until time.Time) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.cooldown[plan] = until
	return nil
}

func (b *MemoryBackend) ClearCooldown(_ context.Context, plan string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.cooldown, plan)
	return nil
}

func (b *MemoryBackend) GetConsumption(_ context.Context, plan, model string) (float64, bool, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	v, ok := b.cons[plan+"|"+model]
	return v, ok, nil
}

func (b *MemoryBackend) SetConsumption(_ context.Context, plan, model string, v float64) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.cons[plan+"|"+model] = v
	return nil
}

func (b *MemoryBackend) Close() error { return nil }

func (b *MemoryBackend) pruneLocked(plan string, now time.Time) float64 {
	entries, ok := b.inflight[plan]
	if !ok {
		return 0
	}
	var sum float64
	for token, e := range entries {
		if now.After(e.expires) {
			delete(entries, token)
			continue
		}
		sum += e.pct
	}
	return sum
}
