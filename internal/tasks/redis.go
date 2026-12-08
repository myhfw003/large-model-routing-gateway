package tasks

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/redis/go-redis/v9"
)

// Redis 键布局：
//
//	llmgw:tasks:queue         有序列表，元素是 taskKey(client, id)，FIFO
//	llmgw:tasks:task:<client>:<id>  任务 JSON，带 TTL
const (
	redisQueueKey = "llmgw:tasks:queue"
	redisTaskPfx  = "llmgw:tasks:task:"
)

// enqueueScript 原子地检查队列上限、写入任务、入队，避免并发入队超过 max_queue。
const enqueueScript = `
local n = redis.call('LLEN', KEYS[1])
if tonumber(ARGV[1]) > 0 and n >= tonumber(ARGV[1]) then
  return 0
end
local ttl = tonumber(ARGV[2])
if ttl > 0 then
  redis.call('SET', KEYS[2], ARGV[3], 'PX', ttl)
else
  redis.call('SET', KEYS[2], ARGV[3])
end
redis.call('RPUSH', KEYS[1], ARGV[4])
return 1
`

// RedisStore 是 Redis 后端的延迟任务队列。
type RedisStore struct {
	client *redis.Client
	now    func() time.Time
}

// NewRedisStore 创建 Redis 队列。
func NewRedisStore(client *redis.Client) *RedisStore {
	return &RedisStore{client: client, now: time.Now}
}

func (s *RedisStore) taskKey(client, id string) string {
	return redisTaskPfx + client + ":" + id
}

// Enqueue 入队。
func (s *RedisStore) Enqueue(ctx context.Context, t Task, maxQueue int) (bool, error) {
	if err := validate(t); err != nil {
		return false, err
	}
	data, err := marshalTask(t)
	if err != nil {
		return false, err
	}
	ttl := time.Until(t.ExpiresAt)
	if t.ExpiresAt.IsZero() {
		ttl = 0
	}
	res, err := s.client.Eval(ctx, enqueueScript,
		[]string{redisQueueKey, s.taskKey(t.Client, t.ID)},
		maxQueue, ttl.Milliseconds(), data, taskKey(t.Client, t.ID),
	).Int()
	if err != nil {
		return false, fmt.Errorf("入队失败: %w", err)
	}
	return res == 1, nil
}

// Dequeue 取出最早的任务。队列中已过期的元素直接丢弃。
func (s *RedisStore) Dequeue(ctx context.Context, n int) ([]Task, error) {
	if n < 1 {
		return nil, nil
	}
	out := make([]Task, 0, n)
	for len(out) < n {
		key, err := s.client.LPop(ctx, redisQueueKey).Result()
		if err == redis.Nil {
			break
		}
		if err != nil {
			return out, fmt.Errorf("出队失败: %w", err)
		}
		client, id, ok := splitTaskKey(key)
		if !ok {
			continue
		}
		t, found, err := s.Get(ctx, client, id)
		if err != nil {
			return out, err
		}
		if found {
			out = append(out, t)
		}
	}
	return out, nil
}

// Get 按 client 与 ID 读取。
func (s *RedisStore) Get(ctx context.Context, client, id string) (Task, bool, error) {
	data, err := s.client.Get(ctx, s.taskKey(client, id)).Bytes()
	if err == redis.Nil {
		return Task{}, false, nil
	}
	if err != nil {
		return Task{}, false, fmt.Errorf("读取任务失败: %w", err)
	}
	var t Task
	if err := json.Unmarshal(data, &t); err != nil {
		return Task{}, false, fmt.Errorf("解析任务失败: %w", err)
	}
	return t, true, nil
}

// Save 写回任务，并按 ExpiresAt 续期。
func (s *RedisStore) Save(ctx context.Context, t Task) error {
	if err := validate(t); err != nil {
		return err
	}
	data, err := marshalTask(t)
	if err != nil {
		return err
	}
	ttl := time.Until(t.ExpiresAt)
	if t.ExpiresAt.IsZero() {
		ttl = 0
	}
	if err := s.client.Set(ctx, s.taskKey(t.Client, t.ID), data, ttl).Err(); err != nil {
		return fmt.Errorf("写回任务失败: %w", err)
	}
	return nil
}

func splitTaskKey(key string) (client, id string, ok bool) {
	for i := 0; i < len(key); i++ {
		if key[i] == '\x00' {
			return key[:i], key[i+1:], true
		}
	}
	return "", "", false
}
