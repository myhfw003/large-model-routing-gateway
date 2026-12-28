package provider

import (
	"errors"
	"net/http"
	"strings"
	"time"
)

// 上游错误分类（参考 magpie 的失败行为约定）：
//
//   - 请求类错误（4xx，除 408/429）：客户端请求本身的问题（参数、工具 schema、
//     上下文超长等），不是渠道故障，不熔断、不重试。
//   - 上下文超长：单独识别出来，路由可以换一个窗口更大的候选；所有候选都装不下
//     才回给客户端「输入过长」。
//   - 额度耗尽：见 IsQuotaExhausted（走额度冷却，不算渠道故障）。
//   - 其余（429 限流、5xx、网络/连接错误）：视为渠道瞬时故障，可换候选重试。

// IsClientError 判断错误是否属于「请求本身有问题」的 4xx。
//
// 408（超时）与 429（限流/额度）是瞬时或配额问题，不算客户端请求错误。
func IsClientError(err error) bool {
	var ue *UpstreamError
	if !errors.As(err, &ue) {
		return false
	}
	if ue.Status < 400 || ue.Status >= 500 {
		return false
	}
	return ue.Status != http.StatusRequestTimeout && ue.Status != http.StatusTooManyRequests
}

// overflowKeywords 是各家上游表示「上下文/输入超长」的常见措辞。
//
// 只认足够明确的片段，避免把「invalid max_tokens」这类无关 400 误判为超长。
var overflowKeywords = []string{
	"context length",
	"context_length_exceeded",
	"context window",
	"context_window",
	"maximum context",
	"prompt is too long",
	"prompt too long",
	"input is too long",
	"input too long",
	"too many tokens",
	"reduce the length",
	"request_too_large",
	"context limit",
	"上下文长度",
	"上下文超",
	"输入过长",
	"内容过长",
	"超出最大长度",
}

// IsContextOverflow 判断错误是否是「输入超过模型上下文窗口」。
//
// 上游对超长的返回并不统一：多数是 400，也有 413 / 422，错误文案里带
// context length / prompt is too long 等字样；有的还会把 400 文案混进 429
// 外壳，因此这里也接受 429 但仅当文案明确是超长时（IsQuotaExhausted 之外）。
func IsContextOverflow(err error) bool {
	var ue *UpstreamError
	if !errors.As(err, &ue) {
		return false
	}
	switch ue.Status {
	case http.StatusBadRequest, http.StatusRequestEntityTooLarge, http.StatusUnprocessableEntity:
	default:
		return false
	}
	body := strings.ToLower(string(ue.Body))
	for _, kw := range overflowKeywords {
		if strings.Contains(body, kw) {
			return true
		}
	}
	return false
}

// RetryAfter 返回上游错误里的 Retry-After（没有则为 0）。
func RetryAfter(err error) time.Duration {
	var ue *UpstreamError
	if errors.As(err, &ue) {
		return ue.RetryAfter
	}
	return 0
}
