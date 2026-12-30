package token

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/myhfw003/large-model-routing-gateway/internal/protocol/ir"
)

func TestEstimateText(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want int
	}{
		{"空串", "", 0},
		{"单个 ASCII", "a", 1},
		{"四个 ASCII 算一个 token", "abcd", 1},
		{"五个 ASCII 向上取整", "abcde", 2},
		{"单个汉字", "中", 1},
		// 汉字按 1 字 ≈ 0.6 token 计（实测口径，见 cjkTokenWeight）。
		{"多个汉字按 0.6 字计", "中文测试", 3},
		{"日文假名按 0.6 字计", "ひらがな", 3},
		{"韩文按 0.6 字计", "한국어", 2},
		{"中英混合", "中abcd", 2},
		{"全角标点算 other", "。", 1},
		{"空白也算字符", " ", 1},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := EstimateText(c.in); got != c.want {
				t.Errorf("EstimateText(%q) = %d，期望 %d", c.in, got, c.want)
			}
		})
	}
}

func TestEstimateTextNeverZeroForNonEmpty(t *testing.T) {
	// 只有 1 个 ASCII 字符时也必须至少是 1，否则缓存键与复杂度特征会失真。
	for _, s := range []string{"a", " ", "\n", "\t"} {
		if got := EstimateText(s); got < 1 {
			t.Errorf("EstimateText(%q) = %d，期望至少 1", s, got)
		}
	}
}

func TestEstimatePart(t *testing.T) {
	cases := []struct {
		name string
		in   ir.Part
		want int
	}{
		{"文本段", ir.Part{Kind: ir.PartText, Text: "abcd"}, 1},
		{"思考段与文本同口径", ir.Part{Kind: ir.PartThinking, Text: "abcd"}, 1},
		{"图像用固定视觉预算", ir.Part{Kind: ir.PartImage}, 1024},
		{"未知类型不计入", ir.Part{Kind: "unknown", Text: "abcd"}, 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := EstimatePart(c.in); got != c.want {
				t.Errorf("EstimatePart = %d，期望 %d", got, c.want)
			}
		})
	}
}

func TestEstimatePartToolUse(t *testing.T) {
	p := ir.Part{
		Kind:     ir.PartToolUse,
		ToolName: "read_file",
		Input:    json.RawMessage(`{"path":"a.go"}`),
	}
	// 工具名按 4 字符 1 token 估算，入参按字节数除以 4，另有 8 的固定开销。
	want := EstimateText("read_file") + len(p.Input)/4 + 8
	if got := EstimatePart(p); got != want {
		t.Errorf("EstimatePart = %d，期望 %d", got, want)
	}
}

func TestEstimatePartToolResult(t *testing.T) {
	p := ir.Part{
		Kind:   ir.PartToolResult,
		Output: json.RawMessage(`{"ok":true}`),
	}
	want := len(p.Output)/4 + 8
	if got := EstimatePart(p); got != want {
		t.Errorf("EstimatePart = %d，期望 %d", got, want)
	}
}

// tool_result 内嵌 base64 图片时按图片预算计，不能按 base64 原始字节/4。
func TestEstimatePartToolResultWithImage(t *testing.T) {
	big := strings.Repeat("A", 2<<20) // 2MB base64 图片，按旧口径会算成约 52 万 token
	out := `[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"` + big +
		`"}},{"type":"text","text":"abcd"}]`
	got := EstimatePart(ir.Part{Kind: ir.PartToolResult, Output: json.RawMessage(out)})
	// 8 + 1024 + EstimateText("abcd")=1
	if want := 8 + 1024 + 1; got != want {
		t.Errorf("EstimatePart = %d，期望 %d", got, want)
	}
	// OpenAI 风格的 image_url 块同样按图片预算。
	out2 := `[{"type":"image_url","image_url":{"url":"data:image/png;base64,` + big + `"}}]`
	if got := EstimatePart(ir.Part{Kind: ir.PartToolResult, Output: json.RawMessage(out2)}); got != 8+1024 {
		t.Errorf("image_url 估算 = %d，期望 %d", got, 8+1024)
	}
	// 不含图片的块数组保持旧口径。
	plain := `[{"type":"text","text":"abcd"}]`
	if got, want := EstimatePart(ir.Part{Kind: ir.PartToolResult, Output: json.RawMessage(plain)}), len(plain)/4+8; got != want {
		t.Errorf("无图 tool_result 估算 = %d，期望 %d", got, want)
	}
}

func TestEstimateRequestEmpty(t *testing.T) {
	if got := EstimateRequest(&ir.Request{}); got != 0 {
		t.Errorf("空请求估算 = %d，期望 0", got)
	}
}

func TestEstimateRequestCountsSystemMessagesTools(t *testing.T) {
	req := &ir.Request{
		System: []ir.Part{
			{Kind: ir.PartText, Text: "abcd"}, // 1
		},
		Messages: []ir.Message{
			{Role: ir.RoleUser, Parts: []ir.Part{
				{Kind: ir.PartText, Text: "中文"}, // 2
			}},
			{Role: ir.RoleAssistant, Parts: []ir.Part{
				{Kind: ir.PartText, Text: "abcd"}, // 1
			}},
		},
		Tools: []ir.Tool{
			{Name: "abcd", Description: "abcd", Parameters: json.RawMessage(`{}`)}, // 1+1+0+8
		},
	}
	// system 1 + (4+2) + (4+1) + (1+1+0+8)
	want := 1 + 6 + 5 + 10
	if got := EstimateRequest(req); got != want {
		t.Errorf("EstimateRequest = %d，期望 %d", got, want)
	}
}

func TestEstimateRequestMessageOverhead(t *testing.T) {
	// 每条消息有 4 token 的角色与分隔开销，空消息也要计入。
	req := &ir.Request{Messages: []ir.Message{
		{Role: ir.RoleUser},
		{Role: ir.RoleUser},
	}}
	if got := EstimateRequest(req); got != 8 {
		t.Errorf("EstimateRequest = %d，期望 8（两条消息各 4）", got)
	}
}

func TestEstimateRequestMonotonic(t *testing.T) {
	// 追加内容不能让估算值变小：额度预扣依赖这个单调性。
	base := &ir.Request{Messages: []ir.Message{
		{Role: ir.RoleUser, Parts: []ir.Part{{Kind: ir.PartText, Text: "中文"}}},
	}}
	grown := &ir.Request{Messages: []ir.Message{
		{Role: ir.RoleUser, Parts: []ir.Part{{Kind: ir.PartText, Text: "中文测试内容更多"}}},
	}}
	if EstimateRequest(grown) <= EstimateRequest(base) {
		t.Errorf("内容变多后估算未变大: %d <= %d",
			EstimateRequest(grown), EstimateRequest(base))
	}
}
