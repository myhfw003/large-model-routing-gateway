package telemetry

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"strings"
	"time"

	"github.com/myhfw003/large-model-routing-gateway/internal/protocol/ir"
)

// 影子对比日志的字段长度上限（按字符计）。
//
// 影子日志要留存请求与两份输出用于盲评，但单个 Agent 请求可能带十几万 token 的
// 上下文；超过上限的部分截断并打标记，避免日志文件无界膨胀（§8 / §12）。
const (
	MaxPromptChars = 200_000
	MaxOutputChars = 100_000
	MaxToolChars   = 20_000
)

// 影子记录状态。
const (
	ShadowOK           = "ok"              // 两边都成功
	ShadowError        = "shadow_error"    // 影子调用失败，主请求不受影响
	ShadowPrimaryError = "primary_error"   // 主请求失败或被取消
	ShadowPrimaryLate  = "primary_timeout" // 主请求在等待窗口内没有结束
)

// PromptMessage 是渲染后的一条对话消息。
type PromptMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

// ToolSpec 是渲染后的工具定义，供评审判断工具调用是否恰当。
type ToolSpec struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Parameters  string `json:"parameters,omitempty"`
}

// ToolCall 是一次工具调用。
type ToolCall struct {
	ID        string `json:"id,omitempty"`
	Name      string `json:"name"`
	Arguments string `json:"arguments,omitempty"`
}

// Output 是一侧模型的输出：文本 + 工具调用 + 结束原因。
type Output struct {
	Text         string     `json:"text,omitempty"`
	ToolCalls    []ToolCall `json:"tool_calls,omitempty"`
	FinishReason string     `json:"finish_reason,omitempty"`
}

// Side 是对比中的一侧（主路由结果或影子基线）。
type Side struct {
	OK             bool    `json:"ok"`
	Output         *Output `json:"output,omitempty"`
	InputTokens    int     `json:"input_tokens"`
	OutputTokens   int     `json:"output_tokens"`
	CacheRead      int     `json:"cache_read_tokens"`
	TotalTokens    int     `json:"total_tokens"`
	UsageEstimated bool    `json:"usage_estimated"`
	Cost           float64 `json:"cost"`
	WindowPct      float64 `json:"window_pct"`
	LatencyMs      int64   `json:"latency_ms"`
}

// ShadowRecord 是一行影子流量对比日志（§8）。
//
// 与决策日志分文件存放：本文件含完整 prompt 与两份输出，属于敏感内容，
// 需按 §12 的脱敏要求单独设保留期；telemetry.shadow_store_content=false 时
// 只保留元数据与 prompt_hash。
type ShadowRecord struct {
	TS              time.Time       `json:"ts"`
	RequestID       string          `json:"request_id"`
	Client          string          `json:"client"`
	Agent           string          `json:"agent"`
	Protocol        string          `json:"protocol"`
	Mode            string          `json:"mode"`
	Complexity      float64         `json:"complexity"`
	Bucket          string          `json:"bucket,omitempty"`
	PrimaryModel    string          `json:"primary_model"`
	PrimaryProvider string          `json:"primary_provider"`
	PrimaryTier     string          `json:"primary_tier"`
	ShadowModel     string          `json:"shadow_model"`
	ShadowProvider  string          `json:"shadow_provider"`
	Status          string          `json:"status"`
	Error           string          `json:"error,omitempty"`
	PromptHash      string          `json:"prompt_hash"`
	Prompt          []PromptMessage `json:"prompt,omitempty"`
	Tools           []ToolSpec      `json:"tools,omitempty"`
	Primary         Side            `json:"primary"`
	Shadow          Side            `json:"shadow"`
}

// ShadowLogger 串行写入影子对比日志。并发安全。
type ShadowLogger struct {
	*JSONLWriter
}

// NewShadowLogger 打开（必要时创建）影子对比日志文件。
func NewShadowLogger(path string) (*ShadowLogger, error) {
	return NewShadowLoggerWithOptions(path, JSONLOptions{})
}

// NewShadowLoggerWithOptions 按给定策略打开影子日志文件（支持轮转与保留期）。
//
// 影子日志含完整 prompt 与两份输出，是隐私敏感文件，保留期应显式配置。
func NewShadowLoggerWithOptions(path string, opts JSONLOptions) (*ShadowLogger, error) {
	w, err := NewJSONLWriterWithOptions(path, opts)
	if err != nil {
		return nil, err
	}
	return &ShadowLogger{JSONLWriter: w}, nil
}

// Log 追加一条记录。nil logger 是合法的空操作。
func (l *ShadowLogger) Log(rec ShadowRecord) error {
	if l == nil {
		return nil
	}
	if rec.TS.IsZero() {
		rec.TS = time.Now()
	}
	return l.Write(rec)
}

// Close 关闭文件。
func (l *ShadowLogger) Close() error {
	if l == nil {
		return nil
	}
	return l.JSONLWriter.Close()
}

// Path 返回日志文件路径。
func (l *ShadowLogger) Path() string {
	if l == nil {
		return ""
	}
	return l.JSONLWriter.Path()
}

// ShadowSampled 按 request_id 做确定性抽样：同一 request_id 的结论可复现，
// 便于回归脚本重放。ratio<=0 恒为 false，ratio>=1 恒为 true。
func ShadowSampled(requestID string, ratio float64) bool {
	if ratio <= 0 {
		return false
	}
	if ratio >= 1 {
		return true
	}
	h := fnv.New64a()
	_, _ = h.Write([]byte(requestID))
	// 取高 53 位映射到 [0,1)，与 float64 的尾数精度一致。
	return float64(h.Sum64()>>11)/float64(1<<53) < ratio
}

// RenderRequest 把请求渲染成可读的对话与工具定义，并返回内容哈希。
//
// 图像以占位符表示（不落二进制），thinking 块不参与评审。storeContent 为 false
// 时只计算哈希，不返回内容。
func RenderRequest(req *ir.Request, storeContent bool) (prompt []PromptMessage, tools []ToolSpec, hash string) {
	var sb strings.Builder
	if len(req.System) > 0 {
		sb.WriteString("system:\n")
		sb.WriteString(renderParts(req.System))
		sb.WriteByte('\n')
	}
	for _, m := range req.Messages {
		sb.WriteString(string(m.Role))
		sb.WriteString(":\n")
		sb.WriteString(renderParts(m.Parts))
		sb.WriteByte('\n')
	}
	for _, t := range req.Tools {
		sb.WriteString(t.Name)
		sb.WriteByte('\n')
		sb.WriteString(t.Description)
		sb.WriteByte('\n')
		sb.WriteString(string(t.Parameters))
		sb.WriteByte('\n')
	}
	sum := sha256.Sum256([]byte(sb.String()))
	hash = hex.EncodeToString(sum[:16])
	if !storeContent {
		return nil, nil, hash
	}

	prompt = make([]PromptMessage, 0, len(req.Messages)+1)
	if len(req.System) > 0 {
		prompt = append(prompt, PromptMessage{Role: "system", Content: truncate(renderParts(req.System), MaxPromptChars)})
	}
	for _, m := range req.Messages {
		prompt = append(prompt, PromptMessage{Role: string(m.Role), Content: truncate(renderParts(m.Parts), MaxPromptChars)})
	}
	tools = make([]ToolSpec, 0, len(req.Tools))
	for _, t := range req.Tools {
		tools = append(tools, ToolSpec{
			Name:        t.Name,
			Description: truncate(t.Description, MaxToolChars),
			Parameters:  truncate(string(t.Parameters), MaxToolChars),
		})
	}
	return prompt, tools, hash
}

func renderParts(parts []ir.Part) string {
	var sb strings.Builder
	for _, p := range parts {
		switch p.Kind {
		case ir.PartText:
			sb.WriteString(p.Text)
			sb.WriteByte('\n')
		case ir.PartToolUse:
			fmt.Fprintf(&sb, "[tool_call %s] %s\n", p.ToolName, string(p.Input))
		case ir.PartToolResult:
			fmt.Fprintf(&sb, "[tool_result %s] %s\n", p.ToolCallID, string(p.Output))
		case ir.PartImage:
			sb.WriteString("[image]\n")
		}
	}
	return strings.TrimRight(sb.String(), "\n")
}

// OutputFromResponse 把非流式响应转成可评审的输出。
func OutputFromResponse(resp *ir.Response) Output {
	var out Output
	if resp == nil {
		return out
	}
	out.FinishReason = resp.FinishReason
	var text strings.Builder
	for _, m := range resp.Messages {
		for _, p := range m.Parts {
			switch p.Kind {
			case ir.PartText:
				text.WriteString(p.Text)
			case ir.PartToolUse:
				out.ToolCalls = append(out.ToolCalls, ToolCall{
					ID: p.ToolCallID, Name: p.ToolName, Arguments: string(p.Input),
				})
			}
		}
	}
	out.Text = text.String()
	return out
}

// OutputCollector 从流式事件中收集输出，供影子对比使用。
// 只读事件，不影响透传。
type OutputCollector struct {
	text   strings.Builder
	calls  map[int]*ToolCall
	order  []int
	finish string
}

// Write 收集一个流式事件。
func (c *OutputCollector) Write(ev ir.Event) {
	switch ev.Kind {
	case ir.EventTextDelta:
		c.text.WriteString(ev.Text)
	case ir.EventToolDelta:
		if c.calls == nil {
			c.calls = make(map[int]*ToolCall)
		}
		tc, ok := c.calls[ev.ToolIndex]
		if !ok {
			tc = &ToolCall{ID: ev.ToolCallID, Name: ev.ToolName}
			c.calls[ev.ToolIndex] = tc
			c.order = append(c.order, ev.ToolIndex)
		}
		if ev.ToolCallID != "" {
			tc.ID = ev.ToolCallID
		}
		if ev.ToolName != "" {
			tc.Name = ev.ToolName
		}
		tc.Arguments += ev.ArgsDelta
	case ir.EventDone:
		c.finish = ev.FinishReason
	}
}

// Output 返回收集到的输出。
func (c *OutputCollector) Output() Output {
	out := Output{Text: c.text.String(), FinishReason: c.finish}
	for _, idx := range c.order {
		out.ToolCalls = append(out.ToolCalls, *c.calls[idx])
	}
	return out
}

// TruncateOutput 按上限截断输出文本与工具入参。
func TruncateOutput(out Output) Output {
	out.Text = truncate(out.Text, MaxOutputChars)
	for i := range out.ToolCalls {
		out.ToolCalls[i].Arguments = truncate(out.ToolCalls[i].Arguments, MaxOutputChars)
	}
	return out
}

func truncate(s string, max int) string {
	runes := []rune(s)
	if len(runes) <= max {
		return s
	}
	return string(runes[:max]) + fmt.Sprintf("\n…[已截断 %d 字符]", len(runes)-max)
}

// MarshalOutput 便于测试与脚本调试的 JSON 形式。
func MarshalOutput(out Output) string {
	data, err := json.Marshal(out)
	if err != nil {
		return "{}"
	}
	return string(data)
}
