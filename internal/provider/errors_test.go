package provider

import (
	"net/http"
	"testing"
	"time"
)

func upstreamErr(status int, body string) *UpstreamError {
	return &UpstreamError{Status: status, Body: []byte(body), RetryAfter: time.Second}
}

func TestIsClientError(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want bool
	}{
		{upstreamErr(http.StatusBadRequest, `{"error":"invalid tool schema"}`), true},
		{upstreamErr(http.StatusUnprocessableEntity, `{}`), true},
		{upstreamErr(http.StatusRequestTimeout, `{}`), false},
		{upstreamErr(http.StatusTooManyRequests, `{}`), false},
		{upstreamErr(http.StatusInternalServerError, `{}`), false},
		{upstreamErr(http.StatusBadGateway, `{}`), false},
	} {
		if got := IsClientError(tc.err); got != tc.want {
			t.Errorf("IsClientError(%v) = %v，期望 %v", tc.err, got, tc.want)
		}
	}
}

func TestIsContextOverflow(t *testing.T) {
	overflow := []*UpstreamError{
		upstreamErr(400, `{"error":{"code":"context_length_exceeded","message":"This model's maximum context length is 131072 tokens"}}`),
		upstreamErr(400, `{"message":"prompt is too long: 210000 tokens > 200000 maximum"}`),
		upstreamErr(413, `{"error":"request_too_large"}`),
		upstreamErr(422, `{"error":"输入过长，请精简后重试"}`),
	}
	for _, e := range overflow {
		if !IsContextOverflow(e) {
			t.Errorf("应识别为上下文超长: %s", e.Body)
		}
		if IsClientError(e) != (e.Status >= 400 && e.Status < 500 && e.Status != 408 && e.Status != 429) {
			t.Errorf("超长错误仍属于客户端错误: %d", e.Status)
		}
	}
	notOverflow := []*UpstreamError{
		upstreamErr(400, `{"error":{"message":"invalid max_tokens: must be positive"}}`),
		upstreamErr(400, `{"error":"tool schema invalid"}`),
		upstreamErr(429, `{"error":"rate limit exceeded"}`),
		upstreamErr(500, `{"error":"context length"}`), // 5xx 不按超长处理
	}
	for _, e := range notOverflow {
		if IsContextOverflow(e) {
			t.Errorf("不应识别为上下文超长: %d %s", e.Status, e.Body)
		}
	}
}
