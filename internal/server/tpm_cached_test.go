package server

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// TPM 按「新增 token」计：上一轮被上游缓存命中的部分不再计入限额。
//
// 背景：Claude Code 每轮把整段对话重发一次，一次请求 30 万输入 token 里
// 99% 是上一轮已算过的内容。2026-12-15 在 247 上，网关自己的 TPM 闸门
// 在真实用量远没到上限时就把正常请求挡掉了。
func TestTPMSubtractsCachedTokens(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// 上一轮被缓存命中 500 token。
		w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"OK"},"finish_reason":"stop"}],
		  "usage":{"prompt_tokens":600,"prompt_cache_hit_tokens":500,"completion_tokens":10,"total_tokens":610}}`))
	}))
	defer up.Close()

	cfg := testConfig(up.URL)
	// 第一轮估算约 600 token 能过；第二轮估算约 1000，
	// 扣掉上一轮缓存命中的 500 后本轮新增约 537，
	// 与第一轮相加 1141 在限额内；不扣就是 1641，超限。
	cfg.Isolation.Limits.PerAgent.TPM = 1200
	srv, _, _ := newServer(t, cfg)

	first := chatBody(strings.Repeat("x", 2400))
	if rec := postChat(t, srv.Handler(), first, "sk-test", nil); rec.Code != http.StatusOK {
		t.Fatalf("第一轮状态码 = %d，期望 200；body=%s", rec.Code, rec.Body.String())
	}

	// 第二轮：同一段历史 + 一个新的大消息。
	second := chatBody(strings.Repeat("x", 2400), strings.Repeat("y", 100), strings.Repeat("z", 1600))
	rec := postChat(t, srv.Handler(), second, "sk-test", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("缓存命中的第二轮状态码 = %d，期望 200；body=%s", rec.Code, rec.Body.String())
	}
}

// 前缀变了就不能拿上一轮的缓存命中抵扣：缓存必然失效，整段都要算新增。
func TestTPMDoesNotSubtractWhenPrefixChanged(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"OK"},"finish_reason":"stop"}],
		  "usage":{"prompt_tokens":600,"prompt_cache_hit_tokens":500,"completion_tokens":10,"total_tokens":610}}`))
	}))
	defer up.Close()

	cfg := testConfig(up.URL)
	cfg.Isolation.Limits.PerAgent.TPM = 1200
	srv, _, _ := newServer(t, cfg)

	first := chatBody(strings.Repeat("x", 2400))
	if rec := postChat(t, srv.Handler(), first, "sk-test", nil); rec.Code != http.StatusOK {
		t.Fatalf("第一轮状态码 = %d，期望 200；body=%s", rec.Code, rec.Body.String())
	}

	// 首条用户消息改了：会话键变了，前缀不再是「稳定」。
	changed := chatBody(strings.Repeat("y", 2400), strings.Repeat("z", 1600))
	rec := postChat(t, srv.Handler(), changed, "sk-test", nil)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("前缀变化后状态码 = %d，期望 429；body=%s", rec.Code, rec.Body.String())
	}
}

// chatBody 构造一段 chat 请求：第一个参数是首条用户消息，其余依次是
// 助手消息、用户消息……
func chatBody(parts ...string) string {
	msgs := make([]string, 0, len(parts))
	role := "user"
	for _, p := range parts {
		msgs = append(msgs, fmt.Sprintf(`{"role":%q,"content":%q}`, role, p))
		if role == "user" {
			role = "assistant"
		} else {
			role = "user"
		}
	}
	return `{"model":"auto","messages":[` + strings.Join(msgs, ",") + `]}`
}

func TestCachedTokensTracker(t *testing.T) {
	c := newCachedTokens(2, time.Minute)
	if got := c.Get("k"); got != 0 {
		t.Errorf("没有记录时 Get = %d，期望 0", got)
	}
	c.Put("k", 500)
	if got := c.Get("k"); got != 500 {
		t.Errorf("Get = %d，期望 500", got)
	}
	// 0 与负数不记录：上游没报缓存命中时不能把上一轮的值清成 0 再记回来。
	c.Put("k", 0)
	if got := c.Get("k"); got != 500 {
		t.Errorf("Put(0) 后 Get = %d，期望仍为 500", got)
	}
	// 过期即失效。
	c.now = func() time.Time { return time.Now().Add(2 * time.Minute) }
	if got := c.Get("k"); got != 0 {
		t.Errorf("过期后 Get = %d，期望 0", got)
	}
	// 超出上限时按最旧淘汰。
	c.now = time.Now
	c.Put("a", 1)
	c.Put("b", 2)
	c.Put("d", 4)
	c.Put("e", 5)
	if c.Len() > 2 {
		t.Errorf("记住的会话数 = %d，期望不超过 2", c.Len())
	}
}
