package quota

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/redis/go-redis/v9"
)

// RedisBackend 用 Redis 保存快照、在途预扣与校准值，Lua 保证原子性（§6.4）。
type RedisBackend struct {
	client *redis.Client
}

// NewRedisBackend 用已连接的客户端创建后端。
func NewRedisBackend(client *redis.Client) *RedisBackend {
	return &RedisBackend{client: client}
}

func snapKey(plan string) string           { return "llmgw:quota:snap:" + plan }
func inflightKey(plan string) string       { return "llmgw:quota:inflight:" + plan }
func expiryKey(plan string) string         { return "llmgw:quota:expiry:" + plan }
func cooldownKey(plan string) string       { return "llmgw:quota:cooldown:" + plan }
func consumptionKey(plan, m string) string { return "llmgw:quota:consumption:" + plan + ":" + m }

func (b *RedisBackend) GetSnapshot(ctx context.Context, plan string) (Snapshot, bool, error) {
	data, err := b.client.Get(ctx, snapKey(plan)).Bytes()
	if errors.Is(err, redis.Nil) {
		return Snapshot{}, false, nil
	}
	if err != nil {
		return Snapshot{}, false, err
	}
	var s Snapshot
	if err := json.Unmarshal(data, &s); err != nil {
		return Snapshot{}, false, err
	}
	return s, true, nil
}

func (b *RedisBackend) SetSnapshot(ctx context.Context, plan string, s Snapshot) error {
	data, err := json.Marshal(s)
	if err != nil {
		return err
	}
	return b.client.Set(ctx, snapKey(plan), data, 24*time.Hour).Err()
}

// pruneSumScript 清理过期预扣并返回在途百分比总和。
var pruneSumScript = redis.NewScript(`
local expired = redis.call('ZRANGEBYSCORE', KEYS[2], '-inf', ARGV[1])
for _, token in ipairs(expired) do
  redis.call('HDEL', KEYS[1], token)
  redis.call('ZREM', KEYS[2], token)
end
local vals = redis.call('HVALS', KEYS[1])
local sum = 0
for _, v in ipairs(vals) do
  sum = sum + tonumber(v)
end
return tostring(sum)
`)

// reserveScript 原子检查「远程百分比 - 在途 - 安全余量 >= 本次预扣」并登记。
var reserveScript = redis.NewScript(`
local expired = redis.call('ZRANGEBYSCORE', KEYS[2], '-inf', ARGV[1])
for _, token in ipairs(expired) do
  redis.call('HDEL', KEYS[1], token)
  redis.call('ZREM', KEYS[2], token)
end
local vals = redis.call('HVALS', KEYS[1])
local sum = 0
for _, v in ipairs(vals) do
  sum = sum + tonumber(v)
end
local pct = tonumber(ARGV[2])
local safety = tonumber(ARGV[3])
local est = tonumber(ARGV[4])
if pct - sum - safety < est then
  return 0
end
redis.call('HSET', KEYS[1], ARGV[6], est)
redis.call('ZADD', KEYS[2], tonumber(ARGV[1]) + tonumber(ARGV[5]), ARGV[6])
redis.call('PEXPIRE', KEYS[1], tonumber(ARGV[5]) + 60000)
redis.call('PEXPIRE', KEYS[2], tonumber(ARGV[5]) + 60000)
return 1
`)

func (b *RedisBackend) InflightPct(ctx context.Context, plan string, now time.Time) (float64, error) {
	raw, err := pruneSumScript.Run(ctx, b.client, []string{inflightKey(plan), expiryKey(plan)},
		now.UnixMilli()).Result()
	if err != nil {
		return 0, err
	}
	v, _ := strconv.ParseFloat(fmt.Sprint(raw), 64)
	return v, nil
}

func (b *RedisBackend) Reserve(ctx context.Context, plan, token string, pct, estPct, safetyPct float64, ttl time.Duration, now time.Time) (bool, error) {
	raw, err := reserveScript.Run(ctx, b.client,
		[]string{inflightKey(plan), expiryKey(plan)},
		now.UnixMilli(), pct, safetyPct, estPct, ttl.Milliseconds(), token).Int()
	if err != nil {
		return false, err
	}
	return raw == 1, nil
}

// Settle 结束一个已完成的预扣，释放在途占用。
//
// 消耗不留在在途里：官方余量快照已经反映了它，本地再留一份会被重复扣减。
func (b *RedisBackend) Settle(ctx context.Context, plan, token string) error {
	return b.Release(ctx, plan, token)
}

func (b *RedisBackend) Release(ctx context.Context, plan, token string) error {
	pipe := b.client.TxPipeline()
	pipe.HDel(ctx, inflightKey(plan), token)
	pipe.ZRem(ctx, expiryKey(plan), token)
	_, err := pipe.Exec(ctx)
	return err
}

func (b *RedisBackend) GetCooldown(ctx context.Context, plan string) (time.Time, bool, error) {
	raw, err := b.client.Get(ctx, cooldownKey(plan)).Int64()
	if errors.Is(err, redis.Nil) {
		return time.Time{}, false, nil
	}
	if err != nil {
		return time.Time{}, false, err
	}
	until := time.UnixMilli(raw)
	return until, time.Now().Before(until), nil
}

func (b *RedisBackend) SetCooldown(ctx context.Context, plan string, until time.Time) error {
	ttl := time.Until(until)
	if ttl <= 0 {
		return nil
	}
	return b.client.Set(ctx, cooldownKey(plan), until.UnixMilli(), ttl).Err()
}

func (b *RedisBackend) ClearCooldown(ctx context.Context, plan string) error {
	return b.client.Del(ctx, cooldownKey(plan)).Err()
}

func (b *RedisBackend) GetConsumption(ctx context.Context, plan, model string) (float64, bool, error) {
	raw, err := b.client.Get(ctx, consumptionKey(plan, model)).Float64()
	if errors.Is(err, redis.Nil) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	return raw, true, nil
}

func (b *RedisBackend) SetConsumption(ctx context.Context, plan, model string, v float64) error {
	return b.client.Set(ctx, consumptionKey(plan, model), v, 0).Err()
}

func (b *RedisBackend) Close() error { return b.client.Close() }
