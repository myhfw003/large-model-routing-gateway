package responses

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/redis/go-redis/v9"
)

// RedisStore 用 Redis 保存 Responses 会话，key 含 clientID 以隔离归属（§4.6 / §4.14）。
type RedisStore struct {
	client *redis.Client
}

// NewRedisStore 用已连接的客户端创建会话存储。
func NewRedisStore(client *redis.Client) *RedisStore {
	return &RedisStore{client: client}
}

func sessionKey(clientID, id string) string {
	return "llmgw:resp:" + clientID + ":" + id
}

// Get 读取会话；不存在的会话返回 ok=false，调用方应明确报错（不静默重开）。
func (s *RedisStore) Get(ctx context.Context, clientID, id string) (Session, bool) {
	data, err := s.client.Get(ctx, sessionKey(clientID, id)).Bytes()
	if errors.Is(err, redis.Nil) {
		return Session{}, false
	}
	if err != nil {
		return Session{}, false
	}
	var session Session
	if err := json.Unmarshal(data, &session); err != nil {
		return Session{}, false
	}
	session.ID = id
	return session, true
}

// Put 写入会话并设置 TTL。
func (s *RedisStore) Put(ctx context.Context, clientID string, session Session, ttl time.Duration) {
	if session.CreatedAt.IsZero() {
		session.CreatedAt = time.Now()
	}
	data, err := json.Marshal(session)
	if err != nil {
		return
	}
	_ = s.client.Set(ctx, sessionKey(clientID, session.ID), data, ttl).Err()
}
