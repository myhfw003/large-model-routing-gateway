package cache

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/redis/go-redis/v9"
)

// Redis 是 L1 缓存的 Redis 实现。
type Redis struct {
	client *redis.Client
}

// NewRedis 用已连接的客户端创建缓存。
func NewRedis(client *redis.Client) *Redis { return &Redis{client: client} }

func cacheKey(key string) string { return "llmgw:cache:" + key }

// Get 读取缓存条目。
func (c *Redis) Get(ctx context.Context, key string) (Entry, bool) {
	data, err := c.client.Get(ctx, cacheKey(key)).Bytes()
	if errors.Is(err, redis.Nil) || err != nil {
		return Entry{}, false
	}
	var entry Entry
	if err := json.Unmarshal(data, &entry); err != nil {
		return Entry{}, false
	}
	return entry, true
}

// Set 写入缓存条目。
func (c *Redis) Set(ctx context.Context, key string, entry Entry, ttl time.Duration) {
	if ttl <= 0 {
		ttl = 24 * time.Hour
	}
	data, err := json.Marshal(entry)
	if err != nil {
		return
	}
	_ = c.client.Set(ctx, cacheKey(key), data, ttl).Err()
}
