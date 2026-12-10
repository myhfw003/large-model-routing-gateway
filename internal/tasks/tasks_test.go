package tasks

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
)

func newTestTask(client, id string, expires time.Time) Task {
	return Task{
		ID: id, Client: client, Protocol: "chat", Path: "/v1/chat/completions",
		Body: []byte(`{"model":"auto"}`), CreatedAt: time.Now(), ExpiresAt: expires,
		Status: StatusQueued,
	}
}

func TestMemoryStoreFIFO(t *testing.T) {
	s := NewMemoryStore()
	ctx := context.Background()
	exp := time.Now().Add(time.Hour)

	for _, id := range []string{"t1", "t2", "t3"} {
		ok, err := s.Enqueue(ctx, newTestTask("c1", id, exp), 10)
		if err != nil || !ok {
			t.Fatalf("Enqueue %s: ok=%v err=%v", id, ok, err)
		}
	}
	if s.QueueLen() != 3 {
		t.Fatalf("队列长度 = %d，期望 3", s.QueueLen())
	}

	batch, err := s.Dequeue(ctx, 2)
	if err != nil {
		t.Fatalf("Dequeue: %v", err)
	}
	if len(batch) != 2 || batch[0].ID != "t1" || batch[1].ID != "t2" {
		t.Fatalf("出队顺序 = %+v，期望 t1,t2", batch)
	}
	if s.QueueLen() != 1 {
		t.Errorf("出队后长度 = %d，期望 1", s.QueueLen())
	}
	// 出队的任务仍可按 ID 读取（结果需要回放）。
	if got, ok, _ := s.Get(ctx, "c1", "t1"); !ok || got.ID != "t1" {
		t.Errorf("出队后 Get 失败: ok=%v task=%+v", ok, got)
	}
}

func TestMemoryStoreMaxQueue(t *testing.T) {
	s := NewMemoryStore()
	ctx := context.Background()
	exp := time.Now().Add(time.Hour)
	if ok, _ := s.Enqueue(ctx, newTestTask("c1", "t1", exp), 1); !ok {
		t.Fatal("首个任务应入队")
	}
	ok, err := s.Enqueue(ctx, newTestTask("c1", "t2", exp), 1)
	if err != nil || ok {
		t.Fatalf("超过上限应拒绝: ok=%v err=%v", ok, err)
	}
	if s.QueueLen() != 1 {
		t.Errorf("队列长度 = %d，期望 1", s.QueueLen())
	}
}

func TestMemoryStoreExpiryAndIsolation(t *testing.T) {
	s := NewMemoryStore()
	ctx := context.Background()
	expired := time.Now().Add(-time.Minute)
	if ok, _ := s.Enqueue(ctx, newTestTask("c1", "old", expired), 10); !ok {
		t.Fatal("入队应成功")
	}
	if batch, _ := s.Dequeue(ctx, 1); len(batch) != 0 {
		t.Errorf("过期任务不应出队: %+v", batch)
	}
	if _, ok, _ := s.Get(ctx, "c1", "old"); ok {
		t.Error("过期任务不应可读")
	}

	exp := time.Now().Add(time.Hour)
	if ok, _ := s.Enqueue(ctx, newTestTask("c1", "mine", exp), 10); !ok {
		t.Fatal("入队应成功")
	}
	if _, ok, _ := s.Get(ctx, "c2", "mine"); ok {
		t.Error("其他 client 不应读到任务")
	}
	if _, ok, _ := s.Get(ctx, "c1", "mine"); !ok {
		t.Error("归属 client 应能读到任务")
	}
}

func TestMemoryStoreSave(t *testing.T) {
	s := NewMemoryStore()
	ctx := context.Background()
	task := newTestTask("c1", "t1", time.Now().Add(time.Hour))
	if ok, _ := s.Enqueue(ctx, task, 10); !ok {
		t.Fatal("入队应成功")
	}
	task.Status = StatusDone
	task.HTTPStatus = 200
	task.RespBody = []byte(`{"ok":true}`)
	if err := s.Save(ctx, task); err != nil {
		t.Fatalf("Save: %v", err)
	}
	got, ok, err := s.Get(ctx, "c1", "t1")
	if err != nil || !ok {
		t.Fatalf("Get: ok=%v err=%v", ok, err)
	}
	if got.Status != StatusDone || got.HTTPStatus != 200 || string(got.RespBody) != `{"ok":true}` {
		t.Errorf("任务 = %+v", got)
	}
}

func TestMemoryStoreInvalidTask(t *testing.T) {
	s := NewMemoryStore()
	if _, err := s.Enqueue(context.Background(), Task{ID: "x"}, 10); err == nil {
		t.Error("缺少 client 应报错")
	}
}

// redisTestStore 需要真实 Redis；未设置 REDIS_TEST_ADDR 时跳过。
func redisTestStore(t *testing.T) *RedisStore {
	t.Helper()
	addr := os.Getenv("REDIS_TEST_ADDR")
	if addr == "" {
		t.Skip("未设置 REDIS_TEST_ADDR，跳过 Redis 集成测试")
	}
	client := redis.NewClient(&redis.Options{Addr: addr, DB: 14})
	if err := client.Ping(context.Background()).Err(); err != nil {
		t.Fatalf("连接 Redis 失败: %v", err)
	}
	t.Cleanup(func() {
		_ = client.FlushDB(context.Background()).Err()
		_ = client.Close()
	})
	return NewRedisStore(client)
}

func TestRedisStoreRoundTrip(t *testing.T) {
	s := redisTestStore(t)
	ctx := context.Background()
	exp := time.Now().Add(time.Hour)

	if ok, err := s.Enqueue(ctx, newTestTask("c1", "t1", exp), 1); err != nil || !ok {
		t.Fatalf("Enqueue: ok=%v err=%v", ok, err)
	}
	if ok, _ := s.Enqueue(ctx, newTestTask("c1", "t2", exp), 1); ok {
		t.Fatal("超过上限应拒绝")
	}

	batch, err := s.Dequeue(ctx, 5)
	if err != nil || len(batch) != 1 || batch[0].ID != "t1" {
		t.Fatalf("Dequeue = %+v, err=%v", batch, err)
	}

	batch[0].Status = StatusDone
	batch[0].HTTPStatus = 200
	batch[0].RespBody = []byte(`{"ok":true}`)
	if err := s.Save(ctx, batch[0]); err != nil {
		t.Fatalf("Save: %v", err)
	}
	got, ok, err := s.Get(ctx, "c1", "t1")
	if err != nil || !ok {
		t.Fatalf("Get: ok=%v err=%v", ok, err)
	}
	if got.Status != StatusDone || string(got.RespBody) != `{"ok":true}` {
		t.Errorf("任务 = %+v", got)
	}
	if _, ok, _ := s.Get(ctx, "c2", "t1"); ok {
		t.Error("其他 client 不应读到任务")
	}

	// 过期任务既不应入队，也不应出队，且不应留下永久键。
	if ok, _ := s.Enqueue(ctx, newTestTask("c1", "t3", time.Now().Add(-time.Minute)), 10); !ok {
		t.Fatal("入队应成功")
	}
	if batch, _ := s.Dequeue(ctx, 5); len(batch) != 0 {
		t.Errorf("已过期或已删除的任务不应出队: %+v", batch)
	}
	// 过期任务不应留下永不过期的键（负 TTL 曾被当成「无过期」处理）。
	if _, ok, _ := s.Get(ctx, "c1", "t3"); ok {
		t.Error("过期任务不应可读")
	}
	if exists, err := s.client.Exists(ctx, s.taskKey("c1", "t3")).Result(); err != nil {
		t.Fatalf("Exists: %v", err)
	} else if exists != 0 {
		t.Error("过期任务不应留下残留键")
	}
}

// 进程内任务表不能只增不减：任务里存着完整请求体与响应体，
// 客户端不来轮询时也要能靠过期时间清掉。
func TestMemoryStoreSweepsExpired(t *testing.T) {
	s := NewMemoryStore()
	ctx := context.Background()
	if _, err := s.Enqueue(ctx, Task{ID: "a", Client: "c", ExpiresAt: time.Now().Add(-time.Second)}, 0); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	s.mu.Lock()
	before := len(s.items)
	s.mu.Unlock()
	if before != 1 {
		t.Fatalf("初始条目数 = %d", before)
	}
	if _, err := s.Enqueue(ctx, Task{ID: "b", Client: "c", ExpiresAt: time.Now().Add(time.Hour)}, 0); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	s.mu.Lock()
	after := len(s.items)
	s.mu.Unlock()
	if after != 1 {
		t.Fatalf("过期任务未被清理，条目数 = %d", after)
	}
}
