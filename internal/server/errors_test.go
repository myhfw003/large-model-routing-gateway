package server

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/myhfw003/large-model-routing-gateway/internal/provider"
)

// 上游明确拒绝（4xx）与上游故障（5xx）要给出不同状态码与提示，
// 否则模型配置写错的用户会一直以为是上游挂了。
func TestWriteUpstreamErrorMapping(t *testing.T) {
	cases := []struct {
		name   string
		err    error
		status int
		hint   string
	}{
		{"上游 400 参数/配置问题", errUpstream(400), http.StatusBadRequest, "capabilities"},
		{"上游 422 语义拒绝", errUpstream(422), http.StatusBadRequest, "capabilities"},
		{"上游 401 密钥问题", errUpstream(401), http.StatusBadGateway, "密钥"},
		{"上游 403 密钥问题", errUpstream(403), http.StatusBadGateway, "密钥"},
		{"上游 429 限流", errUpstream(429), http.StatusTooManyRequests, "限流"},
		{"上游 500 故障", errUpstream(500), http.StatusBadGateway, "不可用"},
		{"上游 504 超时", errUpstream(504), http.StatusGatewayTimeout, "超时"},
	}
	for _, c := range cases {
		rec := httptest.NewRecorder()
		writeUpstreamError(rec, c.err, "chat")
		if rec.Code != c.status {
			t.Errorf("%s: 状态码 = %d，期望 %d", c.name, rec.Code, c.status)
		}
		if !strings.Contains(rec.Body.String(), c.hint) {
			t.Errorf("%s: 响应体缺少提示 %q：%s", c.name, c.hint, rec.Body.String())
		}
	}
}

func errUpstream(status int) error {
	return fmt.Errorf("上游: %w", &provider.UpstreamError{Status: status, Body: []byte("upstream detail")})
}

var _ = errors.As
