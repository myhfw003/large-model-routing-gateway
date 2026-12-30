// Package token 提供不依赖网络的 token 估算。
//
// 设计文档建议使用 tiktoken-go，但它首次使用会联网下载 BPE 文件，
// 对离线主机与启动确定性都不友好。M1 阶段先用「CJK 按字、ASCII 按 4 字符」
// 的启发式估算：真实用量以响应 usage 为准，估算只用于缓存键、复杂度特征
// 和额度预扣，且必须打上估算标记（§4.5 / §6.2）。
package token

import (
	"bytes"
	"encoding/json"
	"unicode"

	"github.com/myhfw003/large-model-routing-gateway/internal/protocol/ir"
)

// cjkTokenWeight 是中日韩文字的 token 权重：1 字 ≈ 0.6 token。
//
// 口径来自 2026-12-16 的实测：同一份 9 万汉字的请求体，网关估算 85,504，
// 上游 MiniMax 实报 51,074，比例 1.67。原来按「1 字 1 token」算，高估了六成。
// 这个估算同时用于 TPM 闸门、额度预扣与复杂度特征：高估会让网关在真实用量
// 远未到上限时就误拒请求（2026-12-15 在 247 上就因此把正常请求挡在闸门外）。
const cjkTokenWeight = 3 / 5

// EstimateText 估算一段文本的 token 数。
//
// 中日韩文字按 1 字 ≈ 0.6 token；ASCII 与其他文字按 4 字符 ≈ 1 token。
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
	// 向上取整，保证短文本不会被估成 0。
	tokens := (cjk*3+4)/5 + (other+3)/4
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
		return estimateToolResult(p.Output)
	default:
		return 0
	}
}

// estimateToolResult 估算 tool_result 的 token 数。
//
// 不能直接按原始字节数 /4：Anthropic 协议的 tool_result 可以内嵌 base64 图片
// （截图、原型设计类 agent 很常见），一张 2MB 的截图会被算成 60 万 token，
// 而上游实际只按图片预算计。TPM 闸门与额度预扣用它预扣，高估会把正常请求误拒
// （2026-12-30 云端 mac-opendesign 原型设计任务即因此撞 800 万/分钟限额后 429 停止）。
//
// 只有「块数组里含图片」时才逐块估算：图片固定 1024（与 PartImage 同口径），
// 文本按 EstimateText，其他块按字节/4；不含图片时保持原有 len/4 + 8 口径，
// 不改变既有请求的估算结果。
func estimateToolResult(raw json.RawMessage) int {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '[' {
		return len(raw)/4 + 8
	}
	var blocks []struct {
		Type     string          `json:"type"`
		Text     string          `json:"text"`
		ImageURL json.RawMessage `json:"image_url"`
	}
	if err := json.Unmarshal(trimmed, &blocks); err != nil {
		return len(raw)/4 + 8
	}
	hasImage := false
	for _, b := range blocks {
		if b.Type == "image" || len(bytes.TrimSpace(b.ImageURL)) > 0 {
			hasImage = true
			break
		}
	}
	if !hasImage {
		return len(raw)/4 + 8
	}
	n := 8
	for _, b := range blocks {
		switch {
		case b.Type == "image" || len(bytes.TrimSpace(b.ImageURL)) > 0:
			n += 1024
		case b.Text != "":
			n += EstimateText(b.Text)
		default:
			n += 16
		}
	}
	return n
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
