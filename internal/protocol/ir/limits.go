package ir

import "fmt"

// 请求字段的硬上限。
//
// 这些限制不是「优化」，是防止明显畸形的请求打穿网关与上游：
//   - max_tokens 传负数或天文数字，会原样发给上游（有的上游 400，有的行为未定义）；
//   - 消息条数与工具数量没有上限时，10 MiB 的请求体限额挡得住总量，
//     挡不住「几十万条极短消息」这种形状，上游的计费与延迟会被打爆。
const (
	// MaxTokensLimit 是单次请求输出 token 的上限（1 048 576）。
	// 远大于任何已声明模型的 max_output（目前最大 262144），
	// 用来兜住「多写了一个零」这类笔误。
	MaxTokensLimit = 1 << 20
	// MaxMessagesLimit 是单次请求的消息条数上限。
	MaxMessagesLimit = 10000
	// MaxToolsLimit 是单次请求的工具数量上限。
	MaxToolsLimit = 256
)

// ValidateMaxTokens 校验输出 token 上限的取值。
func ValidateMaxTokens(n int) error {
	if n < 0 {
		return fmt.Errorf("max_tokens 不能为负数（当前 %d）", n)
	}
	if n > MaxTokensLimit {
		return fmt.Errorf("max_tokens 超过上限 %d（当前 %d）", MaxTokensLimit, n)
	}
	return nil
}

// ValidateCounts 校验消息条数与工具数量。
func ValidateCounts(messages, tools int) error {
	if messages > MaxMessagesLimit {
		return fmt.Errorf("消息条数 %d 超过上限 %d", messages, MaxMessagesLimit)
	}
	if tools > MaxToolsLimit {
		return fmt.Errorf("工具数量 %d 超过上限 %d", tools, MaxToolsLimit)
	}
	return nil
}
