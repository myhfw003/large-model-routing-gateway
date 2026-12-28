package server

import (
	"net/http/httptest"
	"testing"
)

// 上游会话头必须是不含 NUL 的可见 ASCII：会话键里有 \x00 分隔符，直接当 HTTP 头值
// 会被 net/http 拒绝（2026-12-28 OpenCode 报 invalid header field value）。
func TestUpstreamSessionIDIsHeaderSafe(t *testing.T) {
	key := "claude-code\x00claude-code\x00fp-abc"
	r := httptest.NewRequest("POST", "/v1/messages", nil)
	got := upstreamSessionID(r, key)
	if !headerSafe(got) || got == "" {
		t.Fatalf("会话键哈希应可作头值，实际 %q", got)
	}
	// 客户端自带会话头：合法就用原值；带控制字符/非 ASCII 时回退到哈希。
	r2 := httptest.NewRequest("POST", "/v1/messages", nil)
	r2.Header.Set("X-GW-Session", "conv-123")
	if got := upstreamSessionID(r2, key); got != "conv-123" {
		t.Errorf("合法会话头应原样使用，实际 %q", got)
	}
	r3 := httptest.NewRequest("POST", "/v1/messages", nil)
	r3.Header.Set("X-GW-Session", "bad\x00value 中文")
	if got := upstreamSessionID(r3, key); !headerSafe(got) {
		t.Errorf("非法会话头应回退到哈希，实际 %q", got)
	}
	// 同一会话键稳定得到同一标识。
	if again := upstreamSessionID(httptest.NewRequest("POST", "/v1/messages", nil), key); again != got {
		t.Errorf("会话标识应稳定: %q != %q", again, got)
	}
}
