// Package tasks 提供延迟任务的持久化队列（DESIGN §7.2 分时段调度）。
//
// 高峰期收到的 X-GW-Deferrable 请求先入队，立即返回 202 与任务 ID；
// 空闲时段由后台 worker 取出执行，客户端用任务 ID 轮询结果。
//
// 队列按 client 隔离：任务键含 clientID，轮询只允许归属的 client 读取（§4.14）。
// Redis 后端在多进程与重启时保留任务；未配置 Redis 时退回进程内存储。
package tasks

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"sync"
	"time"
)

// 任务状态。
const (
	StatusQueued  = "queued"
	StatusRunning = "running"
	StatusDone    = "done"
	StatusError   = "error"
)

// Task 是一个被延迟执行的请求。
//
// Body 保存原始请求体（JSON 原文），执行时按 Protocol 重新解码，
// 保证与在线请求走完全相同的生命周期。Authorization 等认证头不入队。
type Task struct {
	ID          string            `json:"id"`
	Client      string            `json:"client"`
	Agent       string            `json:"agent"`
	Protocol    string            `json:"protocol"`
	Path        string            `json:"path"`
	Body        []byte            `json:"body,omitempty"`
	Headers     map[string]string `json:"headers,omitempty"`
	RequestID   string            `json:"request_id"`
	CreatedAt   time.Time         `json:"created_at"`
	ExpiresAt   time.Time         `json:"expires_at"`
	Status      string            `json:"status"`
	HTTPStatus  int               `json:"http_status,omitempty"`
	RespHeaders map[string]string `json:"resp_headers,omitempty"`
	RespBody    []byte            `json:"resp_body,omitempty"`
	Error       string            `json:"error,omitempty"`
	StartedAt   *time.Time        `json:"started_at,omitempty"`
	FinishedAt  *time.Time        `json:"finished_at,omitempty"`
}

// Store 是延迟任务队列的存储抽象。
type Store interface {
	// Enqueue 入队；队列已满时返回 false 且不写入。
	Enqueue(ctx context.Context, t Task, maxQueue int) (bool, error)
	// Dequeue 取最多 n 个最早入队的任务（FIFO），已过期的任务被丢弃。
	Dequeue(ctx context.Context, n int) ([]Task, error)
	// Get 按 client 与任务 ID 读取；过期或不存在时返回 false。
	Get(ctx context.Context, client, id string) (Task, bool, error)
	// Save 覆盖写回任务（更新状态与结果）。
	Save(ctx context.Context, t Task) error
}

// ErrInvalidTask 表示任务缺少必要字段。
var ErrInvalidTask = errors.New("任务缺少 id 或 client")

func taskKey(client, id string) string { return client + "\x00" + id }

func validate(t Task) error {
	if t.ID == "" || t.Client == "" {
		return ErrInvalidTask
	}
	return nil
}

func expired(t Task, now time.Time) bool {
	return !t.ExpiresAt.IsZero() && now.After(t.ExpiresAt)
}

// MemoryStore 是进程内队列。重启即丢，仅适合单进程且不要求跨重启保留的场景。
type MemoryStore struct {
	mu    sync.Mutex
	items map[string]*Task
	queue []string // 任务键，FIFO
	now   func() time.Time
}

// NewMemoryStore 创建进程内队列。
func NewMemoryStore() *MemoryStore {
	return &MemoryStore{items: make(map[string]*Task), now: time.Now}
}

// Enqueue 入队。
func (s *MemoryStore) Enqueue(_ context.Context, t Task, maxQueue int) (bool, error) {
	if err := validate(t); err != nil {
		return false, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sweepLocked(s.now())
	if maxQueue > 0 && len(s.queue) >= maxQueue {
		return false, nil
	}
	key := taskKey(t.Client, t.ID)
	copied := t
	s.items[key] = &copied
	s.queue = append(s.queue, key)
	return true, nil
}

// maxMemoryTasks 是进程内任务表的上限。任务里存着完整请求体与响应体，
// 只靠「读过且已过期」删除，在客户端不来轮询时等于永不释放。
const maxMemoryTasks = 2048

// sweepLocked 清掉过期任务；超过上限时再按过期时间淘汰。调用方必须持有 s.mu。
func (s *MemoryStore) sweepLocked(now time.Time) {
	for key, item := range s.items {
		if expired(*item, now) {
			delete(s.items, key)
		}
	}
	if len(s.items) <= maxMemoryTasks {
		return
	}
	// 还没过期的也超出上限：按过期时间从早到晚丢，最不可能被再读到的先丢。
	keys := make([]string, 0, len(s.items))
	for key := range s.items {
		keys = append(keys, key)
	}
	sort.Slice(keys, func(i, j int) bool {
		return s.items[keys[i]].ExpiresAt.Before(s.items[keys[j]].ExpiresAt)
	})
	for _, key := range keys {
		if len(s.items) <= maxMemoryTasks*9/10 {
			return
		}
		delete(s.items, key)
	}
}

// Dequeue 取出最早的任务。
func (s *MemoryStore) Dequeue(_ context.Context, n int) ([]Task, error) {
	if n < 1 {
		return nil, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	out := make([]Task, 0, n)
	for len(s.queue) > 0 && len(out) < n {
		key := s.queue[0]
		s.queue = s.queue[1:]
		item, ok := s.items[key]
		if !ok {
			continue
		}
		if expired(*item, now) {
			delete(s.items, key)
			continue
		}
		out = append(out, *item)
	}
	return out, nil
}

// Get 按 client 与 ID 读取。
func (s *MemoryStore) Get(_ context.Context, client, id string) (Task, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := taskKey(client, id)
	item, ok := s.items[key]
	if !ok {
		return Task{}, false, nil
	}
	if expired(*item, s.now()) {
		delete(s.items, key)
		return Task{}, false, nil
	}
	return *item, true, nil
}

// Save 写回任务；队列中的任务同样更新。
func (s *MemoryStore) Save(_ context.Context, t Task) error {
	if err := validate(t); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sweepLocked(s.now())
	copied := t
	s.items[taskKey(t.Client, t.ID)] = &copied
	return nil
}

// QueueLen 返回队列长度，供测试与状态展示使用。
func (s *MemoryStore) QueueLen() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.queue)
}

// marshalTask 是两种后端共用的序列化入口。
func marshalTask(t Task) ([]byte, error) {
	data, err := json.Marshal(t)
	if err != nil {
		return nil, fmt.Errorf("序列化任务: %w", err)
	}
	return data, nil
}
