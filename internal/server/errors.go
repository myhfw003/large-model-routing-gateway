package server

import (
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/yourorg/large-model-routing-gateway/internal/provider"
	"github.com/yourorg/large-model-routing-gateway/internal/router"
)

type errorResponse struct {
	Error errorDetail `json:"error"`
}

type errorDetail struct {
	Message string `json:"message"`
	Type    string `json:"type"`
	Code    string `json:"code,omitempty"`
}

func writeErrorJSON(w http.ResponseWriter, status int, typ, msg, code string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(errorResponse{
		Error: errorDetail{Message: msg, Type: typ, Code: code},
	})
}

// writeRouterError 把路由错误映射为 HTTP 状态与错误体。
func writeRouterError(w http.ResponseWriter, err error) {
	var re *router.Error
	if errors.As(err, &re) {
		switch re.Code {
		case router.CodeModelNotFound, router.CodeCapabilityMismatch,
			router.CodeUnknownModel, router.CodeInvalidPin:
			writeErrorJSON(w, http.StatusBadRequest, "invalid_request_error", re.Message, re.Code)
		case router.CodeQuotaExhausted:
			writeErrorJSON(w, http.StatusTooManyRequests, "insufficient_quota", re.Message, re.Code)
		case router.CodeModelUnavailable:
			writeErrorJSON(w, http.StatusServiceUnavailable, "service_unavailable", re.Message, re.Code)
		default:
			writeErrorJSON(w, http.StatusServiceUnavailable, "service_unavailable", re.Message, re.Code)
		}
		return
	}
	writeErrorJSON(w, http.StatusInternalServerError, "server_error", "路由失败", "route_error")
}

// writeUpstreamError 把上游错误映射为客户端可见错误；不泄露上游响应体（§12）。
func writeUpstreamError(w http.ResponseWriter, err error) {
	status := http.StatusBadGateway
	var ue *provider.UpstreamError
	if errors.As(err, &ue) {
		switch {
		case ue.Status == http.StatusTooManyRequests:
			status = http.StatusTooManyRequests
			if ue.RetryAfter > 0 {
				w.Header().Set("Retry-After", strconv.Itoa(int((ue.RetryAfter+time.Second-1)/time.Second)))
			}
		case ue.Status >= 400 && ue.Status < 500:
			status = http.StatusBadGateway
		}
	}
	writeErrorJSON(w, status, "upstream_error", "上游模型服务不可用，请稍后重试", "upstream_error")
}
