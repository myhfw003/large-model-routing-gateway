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
//
// ARGV[2] 是任务键的剩余生存期（毫秒），三种取值：
//   - 大于 0：带 PX 写入，到期后由 Redis 自动删除。
//   - 等于 0：任务无过期时间（ExpiresAt 为零值），永久保存。
//   - 小于 0：任务已过期，立即丢弃，既不落键也不入队。
//
// 「已过期」必须与「无过期时间」区分开：Redis 的 PX 不接受负值，
// 若把负值当成 0 处理，过期任务会被写成永不过期的键，
// 与 MemoryStore「过期即丢」的行为不一致。
const enqueueScript = `
local n = redis.call('LLEN', KEYS[1])
if tonumber(ARGV[1]) > 0 and n >= tonumber(ARGV[1]) then
  return 0
end
local ttl = tonumber(ARGV[2])
if ttl < 0 then
  redis.call('DEL', KEYS[2])
  return 1
end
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

// ttlMillis 把任务的过期时刻换算成 Redis 的剩余生存期（毫秒）。
//
// 三种取值，含义与 enqueueScript 一致：
//   - 大于 0：剩余生存期，配合 PX 到期自动删除。
//   - 等于 0：任务没有过期时间（ExpiresAt 为零值），永久保存。
//   - 小于 0：任务已经过期，应当立即丢弃。
//
// 「已过期」与「无过期时间」必须区分：Redis 的 PX 不接受负值，
// 若把负值当成 0 处理，过期任务会被写成永不过期的键。
func ttlMillis(expiresAt time.Time) int64 {
	if expiresAt.IsZero() {
		return 0
	}
	remaining := time.Until(expiresAt)
	if remaining <= 0 {
		return -1
	}
	return remaining.Milliseconds()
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
	res, err := s.client.Eval(ctx, enqueueScript,
		[]string{redisQueueKey, s.taskKey(t.Client, t.ID)},
		maxQueue, ttlMillis(t.ExpiresAt), data, taskKey(t.Client, t.ID),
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
		if !found {
			// 键已被 Redis 按 TTL 删除，或已被丢弃。
			continue
		}
		// 键还在但已过期（旧版本写入的残留）：丢弃并清掉键。
		// 与 MemoryStore 的「过期即丢」保持一致。
		if expired(t, s.now()) {
			if err := s.client.Del(ctx, s.taskKey(client, id)).Err(); err != nil {
				return out, fmt.Errorf("删除过期任务失败: %w", err)
			}
			continue
		}
		out = append(out, t)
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
	// 键可能因旧版本残留而未过期即被读出：按业务过期时间判定，
	// 与 MemoryStore 保持一致（§4.14 任务按 client 隔离，过期即不可见）。
	if expired(t, s.now()) {
		return Task{}, false, nil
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
	ttl := ttlMillis(t.ExpiresAt)
	if ttl < 0 {
		// 已过期：删除残留键，不把它写成永不过期。
		if err := s.client.Del(ctx, s.taskKey(t.Client, t.ID)).Err(); err != nil {
			return fmt.Errorf("删除过期任务失败: %w", err)
		}
		return nil
	}
	if ttl == 0 {
		if err := s.client.Set(ctx, s.taskKey(t.Client, t.ID), data, 0).Err(); err != nil {
			return fmt.Errorf("写回任务失败: %w", err)
		}
		return nil
	}
	if err := s.client.Set(ctx, s.taskKey(t.Client, t.ID), data, time.Duration(ttl)*time.Millisecond).Err(); err != nil {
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
