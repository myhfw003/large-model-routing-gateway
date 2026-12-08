// Package token 提供不依赖网络的 token 估算。
//
// 设计文档建议使用 tiktoken-go，但它首次使用会联网下载 BPE 文件，
// 对离线主机与启动确定性都不友好。M1 阶段先用「CJK 按字、ASCII 按 4 字符」
// 的启发式估算：真实用量以响应 usage 为准，估算只用于缓存键、复杂度特征
// 和额度预扣，且必须打上估算标记（§4.5 / §6.2）。
package token

import (
	"unicode"

	"github.com/myhfw003/large-model-routing-gateway/internal/protocol/ir"
)

// EstimateText 估算一段文本的 token 数。
//
// 中日韩文字与全角标点按 1 字符 ≈ 1 token；ASCII 与其他文字按 4 字符 ≈ 1 token。
func EstimateText(s string) int {
	var cjk, other int
	for _, r := range s {
		switch {
		case r < 0x80:
			other++
		case unicode.Is(unicode.Han, r),
			unicode.Is(unicode.Hiragana, r),
			unicode.Is(unicode.Katakana, r),
			unicode.Is(unicode.Hangul, r):
			cjk++
		default:
			other++
		}
	}
	tokens := cjk + (other+3)/4
	if tokens == 0 && s != "" {
		return 1
	}
	return tokens
}

// EstimatePart 估算单个内容段的 token 数。
func EstimatePart(p ir.Part) int {
	switch p.Kind {
	case ir.PartText, ir.PartThinking:
		return EstimateText(p.Text)
	case ir.PartImage:
		// 图像按固定的视觉 token 预算估算；M0 尚未实测各厂商口径。
		return 1024
	case ir.PartToolUse:
		return EstimateText(p.ToolName) + len(p.Input)/4 + 8
	case ir.PartToolResult:
		return len(p.Output)/4 + 8
	default:
		return 0
	}
}

// EstimateRequest 估算一次请求的输入 token 数（system + messages + tools）。
func EstimateRequest(r *ir.Request) int {
	n := 0
	for _, p := range r.System {
		n += EstimatePart(p)
	}
	for _, m := range r.Messages {
		n += 4 // 每条消息的角色与分隔开销
		for _, p := range m.Parts {
			n += EstimatePart(p)
		}
	}
	for _, t := range r.Tools {
		n += EstimateText(t.Name) + EstimateText(t.Description) + len(t.Parameters)/4 + 8
	}
	return n
}
