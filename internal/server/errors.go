package server

import (
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/myhfw003/large-model-routing-gateway/internal/provider"
	"github.com/myhfw003/large-model-routing-gateway/internal/router"
)

type errorResponse struct {
	Error errorDetail `json:"error"`
}

type errorDetail struct {
	Message string `json:"message"`
	Type    string `json:"type"`
	Code    string `json:"code,omitempty"`
}

// anthropicErrorResponse 是 Anthropic Messages 的错误形状（§4.11 错误体要求）。
type anthropicErrorResponse struct {
	Type  string `json:"type"`
	Error struct {
		Type    string `json:"type"`
		Message string `json:"message"`
	} `json:"error"`
}

func writeErrorJSON(w http.ResponseWriter, status int, typ, msg, code string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(errorResponse{
		Error: errorDetail{Message: msg, Type: typ, Code: code},
	})
}

// writeErrorFor 按入站协议选择错误体形状。
func writeErrorFor(w http.ResponseWriter, protocol string, status int, typ, msg, code string) {
	if protocol == "messages" {
		var out anthropicErrorResponse
		out.Type = "error"
		out.Error.Type = anthropicErrorType(status)
		out.Error.Message = msg
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(out)
		return
	}
	writeErrorJSON(w, status, typ, msg, code)
}

func anthropicErrorType(status int) string {
	switch {
	case status == http.StatusUnauthorized:
		return "authentication_error"
	case status == http.StatusForbidden:
		return "permission_error"
	case status == http.StatusNotFound:
		return "not_found_error"
	case status == http.StatusTooManyRequests:
		return "rate_limit_error"
	case status == http.StatusServiceUnavailable:
		return "overloaded_error"
	case status >= 400 && status < 500:
		return "invalid_request_error"
	default:
		return "api_error"
	}
}

// writeRouterError 把路由错误映射为 HTTP 状态与错误体。
func writeRouterError(w http.ResponseWriter, err error, protocol string) {
	var re *router.Error
	if errors.As(err, &re) {
		switch re.Code {
		case router.CodeModelNotFound, router.CodeCapabilityMismatch,
			router.CodeUnknownModel, router.CodeInvalidPin:
			writeErrorFor(w, protocol, http.StatusBadRequest, "invalid_request_error", re.Message, re.Code)
		case router.CodeQuotaExhausted:
			writeErrorFor(w, protocol, http.StatusTooManyRequests, "insufficient_quota", re.Message, re.Code)
		case router.CodeModelUnavailable:
			writeErrorFor(w, protocol, http.StatusServiceUnavailable, "service_unavailable", re.Message, re.Code)
		default:
			writeErrorFor(w, protocol, http.StatusServiceUnavailable, "service_unavailable", re.Message, re.Code)
		}
		return
	}
	writeErrorFor(w, protocol, http.StatusInternalServerError, "server_error", "路由失败", "route_error")
}

// writeUpstreamError 把上游错误映射为客户端可见错误；不泄露上游响应体（§12）。
func writeUpstreamError(w http.ResponseWriter, err error, protocol string) {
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
	writeErrorFor(w, protocol, status, "upstream_error", "上游模型服务不可用，请稍后重试", "upstream_error")
}
