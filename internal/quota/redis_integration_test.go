package quota

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
)

// 需要真实 Redis 的集成测试；未设置 REDIS_TEST_ADDR 时跳过。
// 运行示例：
//
//	docker run -d --rm -p 127.0.0.1:16379:6379 redis:7-alpine
//	REDIS_TEST_ADDR=127.0.0.1:16379 go test ./internal/quota -run Redis -v
func redisTestClient(t *testing.T) *redis.Client {
	t.Helper()
	addr := os.Getenv("REDIS_TEST_ADDR")
	if addr == "" {
		t.Skip("未设置 REDIS_TEST_ADDR，跳过 Redis 集成测试")
	}
	client := redis.NewClient(&redis.Options{Addr: addr, DB: 15})
	if err := client.Ping(context.Background()).Err(); err != nil {
		t.Fatalf("连接 Redis 失败: %v", err)
	}
	t.Cleanup(func() {
		_ = client.FlushDB(context.Background()).Err()
		_ = client.Close()
	})
	return client
}

func TestRedisBackendReserveSettleRelease(t *testing.T) {
	client := redisTestClient(t)
	backend := NewRedisBackend(client)
	ctx := context.Background()
	now := time.Now()

	if err := backend.SetSnapshot(ctx, "plan", Snapshot{
		PctRemaining: 50, WindowStart: now.Add(-time.Hour),
		ResetAt: now.Add(time.Hour), SyncedAt: now,
	}); err != nil {
		t.Fatal(err)
	}

	// 50 - 3 安全余量，30% 的预扣只能成功一次。
	ok, err := backend.Reserve(ctx, "plan", "t1", 50, 30, 3, reservationTTL, now)
	if err != nil || !ok {
		t.Fatalf("首次预扣应成功: ok=%v err=%v", ok, err)
	}
	if inflight, _ := backend.InflightPct(ctx, "plan", now); inflight < 29.9 || inflight > 30.1 {
		t.Errorf("在途 = %v，期望 30", inflight)
	}
	ok, err = backend.Reserve(ctx, "plan", "t2", 50, 30, 3, reservationTTL, now)
	if err != nil {
		t.Fatal(err)
	}
	if ok {
		t.Fatal("第二次预扣应被 Lua 拒绝")
	}

	// 结算为 10% 后，应能再预扣 30%。
	if err := backend.Settle(ctx, "plan", "t1", 10); err != nil {
		t.Fatal(err)
	}
	if inflight, _ := backend.InflightPct(ctx, "plan", now); inflight < 9.9 || inflight > 10.1 {
		t.Errorf("结算后在途 = %v，期望 10", inflight)
	}
	ok, err = backend.Reserve(ctx, "plan", "t2", 50, 30, 3, reservationTTL, now)
	if err != nil || !ok {
		t.Fatalf("结算后应能再次预扣: ok=%v err=%v", ok, err)
	}

	if err := backend.Release(ctx, "plan", "t1"); err != nil {
		t.Fatal(err)
	}
	if err := backend.Release(ctx, "plan", "t2"); err != nil {
		t.Fatal(err)
	}
	if inflight, _ := backend.InflightPct(ctx, "plan", now); inflight != 0 {
		t.Errorf("全部回滚后在途 = %v", inflight)
	}
}

func TestRedisBackendCooldownAndConsumption(t *testing.T) {
	client := redisTestClient(t)
	backend := NewRedisBackend(client)
	ctx := context.Background()

	until := time.Now().Add(time.Minute)
	if err := backend.SetCooldown(ctx, "plan", until); err != nil {
		t.Fatal(err)
	}
	got, ok, err := backend.GetCooldown(ctx, "plan")
	if err != nil || !ok || got.Sub(until).Abs() > time.Second {
		t.Fatalf("冷却读取错误: %v %v %v", got, ok, err)
	}
	if err := backend.ClearCooldown(ctx, "plan"); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := backend.GetCooldown(ctx, "plan"); ok {
		t.Error("清除后不应有冷却")
	}

	if err := backend.SetConsumption(ctx, "plan", "m1", 12345); err != nil {
		t.Fatal(err)
	}
	if v, ok, err := backend.GetConsumption(ctx, "plan", "m1"); err != nil || !ok || v != 12345 {
		t.Errorf("校准值读写错误: v=%v ok=%v err=%v", v, ok, err)
	}
}
