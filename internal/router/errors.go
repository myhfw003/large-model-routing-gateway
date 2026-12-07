package router

import "fmt"

// 路由错误的稳定代码，供协议层映射 HTTP 状态与错误体。
const (
	CodeModelNotFound      = "model_not_found"
	CodeCapabilityMismatch = "capability_mismatch"
	CodeNoCandidate        = "no_candidate"
	CodeUnknownModel       = "unknown_model"
	CodeInvalidPin         = "invalid_pin"
	CodeModelUnavailable   = "model_unavailable"
	CodeQuotaExhausted     = "quota_exhausted"
)

// Error 是可分类的路由错误。
type Error struct {
	Code    string
	Message string
}

func (e *Error) Error() string { return fmt.Sprintf("%s: %s", e.Code, e.Message) }

func newError(code, format string, args ...any) *Error {
	return &Error{Code: code, Message: fmt.Sprintf(format, args...)}
}
