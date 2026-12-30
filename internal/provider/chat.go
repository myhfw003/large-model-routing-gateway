package provider

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/myhfw003/large-model-routing-gateway/internal/config"
	"github.com/myhfw003/large-model-routing-gateway/internal/protocol/ir"
	"github.com/myhfw003/large-model-routing-gateway/internal/telemetry"
)

// UpstreamError 是上游返回的非 2xx 响应，保留状态码与原始 body 供错误映射和分类。
type UpstreamError struct {
	Status     int
	Body       []byte
	RetryAfter time.Duration
	// Header 保留上游响应头。限流类错误里往往带着限速维度（剩余额度、
	// 重试等待秒数、每分钟上限），丢掉之后就无法判断触发的是哪一条限制。
	Header http.Header
}

func (e *UpstreamError) Error() string {
	return fmt.Sprintf("上游返回 %d: %s", e.Status, truncate(e.Body, 300))
}

// RateLimitInfo 汇总上游响应里的限速相关头，用于决策日志。
//
// 只挑与限速有关的键，避免把整份响应头写进日志：限流类错误常带着
// 剩余额度、重试等待秒数、每分钟上限这些信息，没有它们就无法判断
// 触发的是速率限制还是额度耗尽。
func (e *UpstreamError) RateLimitInfo() string {
	if e == nil || len(e.Header) == 0 {
		return ""
	}
	keys := []string{
		"Retry-After",
		"X-RateLimit-Limit",
		"X-RateLimit-Remaining",
		"X-RateLimit-Reset",
		"Ratelimit-Limit",
		"Ratelimit-Remaining",
		"Ratelimit-Reset",
		"X-RateLimit-Policy",
	}
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		if v := e.Header.Get(k); v != "" {
			parts = append(parts, k+"="+v)
		}
	}
	return strings.Join(parts, " ")
}

// IsRetryable 判断错误是否值得换渠道重试：只重试未产出输出 token 的失败（§5.6）。
func IsRetryable(err error) bool {
	if err == nil {
		return false
	}
	var ue *UpstreamError
	if errors.As(err, &ue) {
		if ue.Status == http.StatusTooManyRequests || ue.Status == http.StatusRequestTimeout {
			return true
		}
		return ue.Status >= 500
	}
	if errors.Is(err, context.Canceled) {
		return false
	}
	// 连接失败、读超时等网络错误。
	return true
}

// IsQuotaExhausted 判断 429 是否属于套餐额度耗尽（不重试、应标记冷却）。
//
// 只认「额度用尽」的措辞，不认厂商统一的 rate_limit_error 类型字段：
// MiniMax 的额度耗尽错误体里 type 同样是 rate_limit_error，
// 按类型判会把普通限流也当成额度耗尽，白白冷却到窗口重置。
//
// 已知文案：
//   - MiniMax：已达到 Token Plan 用量上限：请升级 Token Plan 套餐或购买积分补充用量。 (2056)
//   - OpenAI 兼容：insufficient_quota / You exceeded your current quota
//   - Anthropic：Your credit balance is too low
func IsQuotaExhausted(err error) bool {
	var ue *UpstreamError
	if !errors.As(err, &ue) || ue.Status != http.StatusTooManyRequests {
		return false
	}
	body := strings.ToLower(string(ue.Body))
	for _, kw := range []string{
		"insufficient_quota",
		"quota_exhausted",
		"exceeded your current quota",
		"exceeded your quota",
		"credit balance is too low",
		"额度不足",
		"余额不足",
		"用量上限",
		"补充用量",
		"token plan",
		"(2056)",
		"usage limit",
	} {
		if strings.Contains(body, kw) {
			return true
		}
	}
	return false
}

// Chat 执行一次非流式上游调用。
func (r *Registry) Chat(ctx context.Context, up *Upstream, req *ir.Request) (*ir.Response, error) {
	body, err := r.post(ctx, up, req, false)
	if err != nil {
		return nil, err
	}
	defer body.Close()

	// 上游异常或被劫持时可能回一个超大响应体，不设上限会把内存打爆。
	// 多读 1 字节用于判断是否真的超限（Json 解码正常结束时不会读到上限）。
	limited := &io.LimitedReader{R: body, N: maxResponseBytes + 1}
	var out responseJSON
	if err := json.NewDecoder(limited).Decode(&out); err != nil {
		return nil, fmt.Errorf("解析上游响应: %w", err)
	}
	if limited.N <= 0 {
		return nil, fmt.Errorf("上游响应超过 %d MiB 上限", maxResponseBytes>>20)
	}
	if len(out.Choices) == 0 {
		return nil, fmt.Errorf("上游响应没有 choices")
	}
	resp := responseFromJSON(&out)
	if converted := convertTextToolCalls(&resp.Messages[0], req.Tools, up.TextToolCall); converted > 0 {
		resp.FinishReason = ir.FinishToolUse
		log.Printf("文本形态工具调用已转换 request_id=%s model=%s calls=%d", req.RequestID, up.Model, converted)
	}
	return resp, nil
}

// writeRawChunk 落盘一行上游原文。
func writeRawChunk(w *telemetry.JSONLWriter, requestID, model, raw string) {
	if w == nil {
		return
	}
	_ = w.Write(map[string]any{
		"ts":         time.Now().Format(time.RFC3339Nano),
		"request_id": requestID,
		"model":      model,
		"raw":        raw,
	})
}

// ChatStream 执行一次流式上游调用，返回 IR 事件通道。
// 通道由后台 goroutine 关闭；调用方取消 ctx 即可中止上游读取。
func (r *Registry) ChatStream(ctx context.Context, up *Upstream, req *ir.Request) (<-chan ir.Event, error) {
	body, err := r.post(ctx, up, req, true)
	if err != nil {
		return nil, err
	}

	// 原始上游流落盘（默认关闭）：排查模型把工具调用吐成正文文本的问题。
	raw := r.rawWriter()

	ch := make(chan ir.Event, 16)
	go func() {
		defer close(ch)
		defer body.Close()

		send := func(ev ir.Event) bool {
			select {
			case ch <- ev:
				return true
			case <-ctx.Done():
				return false
			}
		}

		if !send(ir.Event{Kind: ir.EventStart}) {
			return
		}

		scanner := bufio.NewScanner(body)
		scanner.Buffer(make([]byte, 64*1024), 4<<20)

		var data strings.Builder
		finish := ""
		sniffer := newTextToolSniffer(req.Tools, up.TextToolCall)
		sawToolCalls := false
		// sawDone 记录是否收到过 [DONE]：上一上游在传输中途「正常」关闭连接
		// （HTTP 完整但 SSE 没有结束标记）时，EOF 与正常结束无法区分，
		// 不检查就会把截断的回复当成功交给客户端。
		sawDone := false

		dispatch := func(payload string) bool {
			payload = strings.TrimSpace(payload)
			if payload == "" {
				return true
			}
			if payload == "[DONE]" {
				sawDone = true
				return false
			}
			var chunk streamResponseJSON
			if err := json.Unmarshal([]byte(payload), &chunk); err != nil {
				return send(ir.Event{Kind: ir.EventError, Err: fmt.Errorf("解析上游 SSE: %w", err)})
			}
			if chunk.Error != nil {
				return send(ir.Event{Kind: ir.EventError, Err: fmt.Errorf("上游流式错误: %s", chunk.Error.Message)})
			}
			if chunk.Usage != nil {
				u := chunk.Usage.toIR()
				if !send(ir.Event{Kind: ir.EventUsage, Usage: &u}) {
					return false
				}
			}
			if len(chunk.Choices) == 0 {
				return true
			}
			choice := chunk.Choices[0]
			if choice.Delta.Content != nil && *choice.Delta.Content != "" {
				// 正文先过嗅探器：正常文本原样立刻转发，只有末尾可能是
				// 「标记 + 工具名标签」开头的那一小段会被压住（见 texttool.go）。
				if out := sniffer.feed(*choice.Delta.Content); out != "" {
					if !send(ir.Event{Kind: ir.EventTextDelta, Text: out}) {
						return false
					}
				}
			}
			if choice.Delta.ReasoningContent != nil && *choice.Delta.ReasoningContent != "" {
				if !send(ir.Event{Kind: ir.EventThinkDelta, Text: *choice.Delta.ReasoningContent}) {
					return false
				}
			}
			for _, tc := range choice.Delta.ToolCalls {
				sawToolCalls = true
				if !send(ir.Event{
					Kind:       ir.EventToolDelta,
					ToolIndex:  tc.Index,
					ToolCallID: tc.ID,
					ToolName:   tc.Function.Name,
					ArgsDelta:  tc.Function.Arguments,
				}) {
					return false
				}
			}
			if choice.FinishReason != nil && *choice.FinishReason != "" {
				finish = toIRFinish(*choice.FinishReason)
			}
			return true
		}

		for scanner.Scan() {
			line := scanner.Text()
			if raw != nil {
				writeRawChunk(raw, req.RequestID, up.Model, line)
			}
			switch {
			case line == "":
				if !dispatch(data.String()) {
					data.Reset()
					goto finished
				}
				data.Reset()
			case strings.HasPrefix(line, ":"):
				// 上游注释行就是 ping；必须立即转交，不能缓冲（§4.5）。
				if !send(ir.Event{Kind: ir.EventPing}) {
					return
				}
			case strings.HasPrefix(line, "data:"):
				if data.Len() > 0 {
					data.WriteByte('\n')
				}
				data.WriteString(strings.TrimPrefix(line, "data:"))
			}
		}
		if data.Len() > 0 {
			dispatch(data.String())
		}
		if err := scanner.Err(); err != nil {
			send(ir.Event{Kind: ir.EventError, Err: fmt.Errorf("读取上游流: %w", err)})
			return
		}
	finished:
		// 既没有结束标记也没有 finish_reason，说明流被上游/代理掐断了，
		// 补一个 stop 会把它伪装成完整回复。客户端主动取消时不算异常。
		if !sawDone && finish == "" && ctx.Err() == nil {
			send(ir.Event{Kind: ir.EventError, Err: errors.New("上游流在结束标记 [DONE] 之前中断，回复可能被截断")})
			return
		}
		if finish == "" {
			finish = ir.FinishStop
		}
		// 上游已经给了结构化工具调用时不再转换：正文与工具调用混在一起时，
		// 强行再转一次只会让客户端执行两遍。解析不出来时也原样交还正文。
		calls, converted := sniffer.parse()
		converted = converted && !sawToolCalls
		if tail := sniffer.flush(); tail != "" && !converted {
			send(ir.Event{Kind: ir.EventTextDelta, Text: tail})
		}
		if converted {
			for i, c := range calls {
				args, err := json.Marshal(c.Args)
				if err != nil {
					continue
				}
				if !send(ir.Event{
					Kind:       ir.EventToolDelta,
					ToolIndex:  i,
					ToolCallID: newToolCallID(),
					ToolName:   c.Name,
					ArgsDelta:  string(args),
				}) {
					return
				}
			}
			finish = ir.FinishToolUse
			log.Printf("文本形态工具调用已转换 request_id=%s model=%s calls=%d", req.RequestID, up.Model, len(calls))
		}
		send(ir.Event{Kind: ir.EventDone, FinishReason: finish})
	}()

	return ch, nil
}

func (r *Registry) post(ctx context.Context, up *Upstream, req *ir.Request, stream bool) (io.ReadCloser, error) {
	body, err := buildRequestBody(up, req, stream)
	if err != nil {
		return nil, err
	}

	// 非流式调用整次受 providers.<name>.timeout 约束：这个配置项一直存在，
	// 但此前没有任何代码使用它，上游不回包时请求会一直挂着。
	// 流式的长连接不能设整体超时，只靠 streamClient 的响应头超时兜底。
	var cancel context.CancelFunc
	if !stream && up.Timeout > 0 {
		ctx, cancel = context.WithTimeout(ctx, up.Timeout)
	}
	release := func() {
		if cancel != nil {
			cancel()
		}
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, up.BaseURL+"/chat/completions", bytes.NewReader(body))
	if err != nil {
		release()
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Authorization", "Bearer "+up.APIKey)
	// 上游要求会话标识头时（如 OpenCode 缺 X-Opencode-Session 直接 400）带上会话标识。
	if up.SessionHeader != "" && req.SessionID != "" {
		httpReq.Header.Set(up.SessionHeader, req.SessionID)
	}
	// 把网关请求 ID 透传给上游，方便双方日志对账排查。
	if req.RequestID != "" {
		httpReq.Header.Set("X-Request-Id", req.RequestID)
	}
	httpReq.Header.Set("Accept", "text/event-stream, application/json")
	// 注意：X-GW-* 是网关控制头，绝不转发上游（§5.7）。

	client := r.client
	if stream {
		client = r.streamClient
	}
	resp, err := client.Do(httpReq)
	if err != nil {
		release()
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		defer resp.Body.Close()
		defer release()
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		return nil, &UpstreamError{
			Status:     resp.StatusCode,
			Body:       errBody,
			RetryAfter: parseRetryAfter(resp.Header.Get("Retry-After")),
			Header:     resp.Header.Clone(),
		}
	}
	if cancel != nil {
		// 超时要覆盖到响应体的读取结束（Chat 边读边解），所以把 cancel 挂在 Close 上。
		return &cancelOnClose{ReadCloser: resp.Body, cancel: cancel}, nil
	}
	return resp.Body, nil
}

// cancelOnClose 在 Close 时释放上层 context，避免超时计时器泄漏。
type cancelOnClose struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (c *cancelOnClose) Close() error {
	err := c.ReadCloser.Close()
	c.cancel()
	return err
}

func parseRetryAfter(v string) time.Duration {
	if v == "" {
		return 0
	}
	if secs, err := time.ParseDuration(v + "s"); err == nil {
		return secs
	}
	if t, err := http.ParseTime(v); err == nil {
		if d := time.Until(t); d > 0 {
			return d
		}
	}
	return 0
}

// --- 请求构造 ---

type upstreamRequest struct {
	Model           string            `json:"model"`
	Messages        []upstreamMessage `json:"messages"`
	Tools           []upstreamTool    `json:"tools,omitempty"`
	Temperature     *float64          `json:"temperature,omitempty"`
	TopP            *float64          `json:"top_p,omitempty"`
	MaxTokens       int               `json:"max_tokens,omitempty"`
	Stop            []string          `json:"stop,omitempty"`
	ResponseFormat  *responseFormat   `json:"response_format,omitempty"`
	ReasoningEffort string            `json:"reasoning_effort,omitempty"`
	// Thinking 是上游的思考开关；nil 表示不发这个字段（模型没配 models[].thinking）。
	Thinking      *thinkingParam `json:"thinking,omitempty"`
	Stream        bool           `json:"stream,omitempty"`
	StreamOptions *streamOptions `json:"stream_options,omitempty"`
}

// thinkingParam 是 OpenAI 兼容的思考开关，上游只认 enabled / disabled 两个值。
type thinkingParam struct {
	Type string `json:"type"`
}

type responseFormat struct {
	Type string `json:"type"`
}

type streamOptions struct {
	IncludeUsage bool `json:"include_usage"`
}

type upstreamMessage struct {
	Role string `json:"role"`
	// Content 为 nil 时不输出该字段（assistant 只调工具时 content 可以为空）。
	Content any    `json:"content,omitempty"`
	Name    string `json:"name,omitempty"`
	// ReasoningContent 是 assistant 历史消息里的思考内容。
	//
	// 用指针是为了区分「省略该字段」与「字段为空」：
	//   - 带 tool_calls 的 assistant 消息必须出现该字段，哪怕值是空串。
	//     上游在 thinking 模式下遇到字段缺失会直接 400
	//     「The `reasoning_content` in the thinking mode must be passed back to the API」；
	//     实测空串可以正常通过。
	//   - 没有 tool_calls 的普通消息省略该字段，避免无意义地放大请求体。
	//
	// 只回传思考文本，不转发 Anthropic 的 signature——非 Anthropic 上游无法验证它。
	ReasoningContent *string            `json:"reasoning_content,omitempty"`
	ToolCalls        []upstreamToolCall `json:"tool_calls,omitempty"`
	ToolCallID       string             `json:"tool_call_id,omitempty"`
}

type upstreamToolCall struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

type upstreamTool struct {
	Type     string `json:"type"`
	Function struct {
		Name        string          `json:"name"`
		Description string          `json:"description"`
		Parameters  json.RawMessage `json:"parameters"`
	} `json:"function"`
}

type contentPart struct {
	Type     string          `json:"type"`
	Text     string          `json:"text,omitempty"`
	ImageURL *imageURLObject `json:"image_url,omitempty"`
}

type imageURLObject struct {
	URL string `json:"url"`
}

func buildRequestBody(up *Upstream, req *ir.Request, stream bool) ([]byte, error) {
	out := upstreamRequest{
		Model:    up.Model,
		Messages: upstreamMessages(req),
		Stream:   stream,
	}
	if req.Params.Temperature != nil {
		out.Temperature = req.Params.Temperature
	}
	if req.Params.TopP != nil {
		out.TopP = req.Params.TopP
	}
	out.MaxTokens = req.Params.MaxOutputTokens
	out.Stop = req.Params.StopSequences
	if req.Params.JSONMode {
		out.ResponseFormat = &responseFormat{Type: "json_object"}
	}
	out.ReasoningEffort = upstreamEffort(req)
	// 网关按任务复杂度定的强度优先于客户端给的档位（adaptive 模式）。
	if up.Effort != "" {
		out.ReasoningEffort = up.Effort
	}
	out.Thinking = upstreamThinking(up.Thinking, req)
	// 关掉思考时不要再带 reasoning_effort：两个字段同时出现时上游以 thinking 为准
	// （实测 thinking=disabled + reasoning_effort=high 不会思考），但留着是自相矛盾。
	if out.Thinking != nil && out.Thinking.Type == "disabled" {
		out.ReasoningEffort = ""
	}
	if stream {
		out.StreamOptions = &streamOptions{IncludeUsage: true}
	}
	for _, t := range req.Tools {
		params := t.Parameters
		if !json.Valid(params) {
			params = json.RawMessage(`{"type":"object","properties":{}}`)
		}
		var ut upstreamTool
		ut.Type = "function"
		ut.Function.Name = t.Name
		ut.Function.Description = t.Description
		ut.Function.Parameters = params
		out.Tools = append(out.Tools, ut)
	}
	return json.Marshal(out)
}

// upstreamThinking 按模型配置（models[].thinking）决定上游的思考开关。
//
// 没配（空串）时返回 nil，网关不发这个字段——MiniMax-M4 / M3.1-Flash 强制自适应思考，
// 收到 disabled 会直接 400，所以默认绝不能替客户端做决定。
func upstreamThinking(mode string, req *ir.Request) *thinkingParam {
	switch mode {
	case config.ThinkingEnabled:
		return &thinkingParam{Type: "enabled"}
	case config.ThinkingDisabled:
		return &thinkingParam{Type: "disabled"}
	case config.ThinkingAuto:
		if clientWantsThinking(req) {
			return &thinkingParam{Type: "enabled"}
		}
		return &thinkingParam{Type: "disabled"}
	}
	return nil
}

// clientWantsThinking 判断客户端这一轮有没有要求思考。
func clientWantsThinking(req *ir.Request) bool {
	switch req.Params.ThinkingType {
	case "enabled", "adaptive":
		return true
	}
	return req.Params.ReasoningEffort != ""
}

// upstreamEffort 把 Anthropic thinking 预算映射为 reasoning_effort。
func upstreamEffort(req *ir.Request) string {
	if e := req.Params.ReasoningEffort; e != "" {
		return e
	}
	if req.Params.ThinkingType == "" || req.Params.ThinkingType == "disabled" {
		return ""
	}
	switch b := req.Params.ThinkingBudget; {
	case b >= 32768:
		return "high"
	case b >= 8192:
		return "medium"
	case b > 0:
		return "low"
	default:
		return "medium"
	}
}

func upstreamMessages(req *ir.Request) []upstreamMessage {
	out := make([]upstreamMessage, 0, len(req.System)+len(req.Messages)+1)
	for _, p := range req.System {
		text := p.Text
		if text == "" {
			continue
		}
		// system 数组逐项保留，不合并为单个字符串（§7 稳定前缀 / §4.11）。
		out = append(out, upstreamMessage{Role: "system", Content: text})
	}

	for _, m := range req.Messages {
		switch m.Role {
		case ir.RoleUser, ir.RoleSystem:
			// Anthropic 的 tool_result 是 user 消息里的块，转成上游的 tool 消息；
			// 对话中段的 system（Claude Code 提醒）则转成 user 前缀。
			var others []ir.Part
			for _, p := range m.Parts {
				if p.Kind == ir.PartToolResult {
					out = append(out, upstreamMessage{
						Role:       "tool",
						ToolCallID: p.ToolCallID,
						Content:    rawToText(p.Output),
					})
					continue
				}
				others = append(others, p)
			}
			if len(others) == 0 {
				continue
			}
			out = append(out, upstreamMessage{
				Role:    "user",
				Content: userContent(others),
				Name:    m.Name,
			})
		case ir.RoleAssistant:
			msg := upstreamMessage{Role: "assistant", Name: m.Name}
			var text, reasoning strings.Builder
			for _, p := range m.Parts {
				switch p.Kind {
				case ir.PartText:
					text.WriteString(p.Text)
				case ir.PartThinking:
					// 思考文本回传为 reasoning_content：DeepSeek / MiniMax 的
					// thinking 模式在工具调用后要求上一轮 reasoning_content 原样回传，
					// 否则报 400「must be passed back to the API」。
					// 只回传文本，不转发 signature——非 Anthropic 上游无法验证它。
					reasoning.WriteString(p.Text)
				case ir.PartToolUse:
					var tc upstreamToolCall
					tc.ID = p.ToolCallID
					tc.Type = "function"
					tc.Function.Name = p.ToolName
					tc.Function.Arguments = argumentString(p.Input)
					msg.ToolCalls = append(msg.ToolCalls, tc)
				}
			}
			msg.Content = text.String()
			// 客户端有时拿不到思考文本：它可能把 thinking 存成加密的
			// redacted_thinking，或者网关回包里的 thinking 块没有可验证的签名，
			// 客户端于是不再原样回传。这类历史一到上游就会 400
			// 「reasoning_content must be passed back」，把请求打成 502。
			//
			// 只要有工具调用，就显式给出 reasoning_content，没有文本时给空串：
			// 上游要的是「字段存在」，空串实测可以通过。
			if r := reasoning.String(); r != "" {
				msg.ReasoningContent = &r
			} else if len(msg.ToolCalls) > 0 {
				empty := ""
				msg.ReasoningContent = &empty
			}
			// 三条都为空时这条 assistant 消息没有信息量，跳过。
			if msg.Content == "" && msg.ReasoningContent == nil && len(msg.ToolCalls) == 0 {
				continue
			}
			out = append(out, msg)
		case ir.RoleTool:
			for _, p := range m.Parts {
				if p.Kind != ir.PartToolResult {
					continue
				}
				out = append(out, upstreamMessage{
					Role:       "tool",
					ToolCallID: p.ToolCallID,
					Content:    rawToText(p.Output),
				})
			}
		}
	}
	return out
}

func userContent(parts []ir.Part) any {
	if len(parts) == 0 {
		return ""
	}
	hasImage := false
	for _, p := range parts {
		if p.Kind == ir.PartImage {
			hasImage = true
			break
		}
	}
	if !hasImage {
		var b strings.Builder
		for _, p := range parts {
			b.WriteString(p.Text)
		}
		return b.String()
	}

	out := make([]contentPart, 0, len(parts))
	for _, p := range parts {
		switch p.Kind {
		case ir.PartText:
			out = append(out, contentPart{Type: "text", Text: p.Text})
		case ir.PartImage:
			out = append(out, contentPart{
				Type:     "image_url",
				ImageURL: &imageURLObject{URL: imageSource(p)},
			})
		}
	}
	return out
}

func imageSource(p ir.Part) string {
	if p.URL != "" {
		return p.URL
	}
	media := p.MediaType
	if media == "" {
		media = "image/png"
	}
	return "data:" + media + ";base64," + base64.StdEncoding.EncodeToString(p.Data)
}

func argumentString(raw json.RawMessage) string {
	if len(raw) == 0 {
		return "{}"
	}
	return string(raw)
}

func rawToText(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	switch raw[0] {
	case '"':
		var s string
		if err := json.Unmarshal(raw, &s); err == nil {
			return s
		}
	case '[':
		var parts []contentPart
		if err := json.Unmarshal(raw, &parts); err == nil {
			var b strings.Builder
			for _, p := range parts {
				b.WriteString(p.Text)
			}
			return b.String()
		}
	}
	return string(raw)
}

// --- 响应解析 ---

type responseJSON struct {
	Choices []struct {
		Message struct {
			Content          *string            `json:"content"`
			ReasoningContent string             `json:"reasoning_content"`
			ToolCalls        []upstreamToolCall `json:"tool_calls"`
		} `json:"message"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	Usage usageJSON `json:"usage"`
}

type usageJSON struct {
	PromptTokens         int `json:"prompt_tokens"`
	CompletionTokens     int `json:"completion_tokens"`
	TotalTokens          int `json:"total_tokens"`
	PromptCacheHitTokens int `json:"prompt_cache_hit_tokens"`
	PromptTokensDetails  *struct {
		CachedTokens int `json:"cached_tokens"`
	} `json:"prompt_tokens_details"`
}

func (u usageJSON) toIR() ir.Usage {
	cached := u.PromptCacheHitTokens
	if u.PromptTokensDetails != nil && u.PromptTokensDetails.CachedTokens > cached {
		cached = u.PromptTokensDetails.CachedTokens
	}
	return ir.Usage{
		InputTokens:     u.PromptTokens,
		OutputTokens:    u.CompletionTokens,
		CacheReadTokens: cached,
		TotalTokens:     u.TotalTokens,
	}.Normalize()
}

func responseFromJSON(out *responseJSON) *ir.Response {
	choice := out.Choices[0]
	msg := ir.Message{Role: ir.RoleAssistant}
	if choice.Message.Content != nil && *choice.Message.Content != "" {
		msg.Parts = append(msg.Parts, ir.Part{Kind: ir.PartText, Text: *choice.Message.Content})
	}
	if choice.Message.ReasoningContent != "" {
		msg.Parts = append(msg.Parts, ir.Part{Kind: ir.PartThinking, Text: choice.Message.ReasoningContent})
	}
	for _, tc := range choice.Message.ToolCalls {
		msg.Parts = append(msg.Parts, ir.Part{
			Kind:       ir.PartToolUse,
			ToolCallID: tc.ID,
			ToolName:   tc.Function.Name,
			Input:      normalizeArgs(tc.Function.Arguments),
		})
	}
	return &ir.Response{
		Messages:     []ir.Message{msg},
		Usage:        out.Usage.toIR(),
		FinishReason: toIRFinish(choice.FinishReason),
	}
}

func normalizeArgs(args string) json.RawMessage {
	if json.Valid([]byte(args)) && args != "" {
		return json.RawMessage(args)
	}
	quoted, _ := json.Marshal(args)
	return quoted
}

func toIRFinish(reason string) string {
	switch reason {
	case "tool_calls":
		return ir.FinishToolUse
	case "length":
		return ir.FinishMaxTokens
	case "content_filter":
		return ir.FinishContent
	default:
		return ir.FinishStop
	}
}

type streamResponseJSON struct {
	Choices []struct {
		Delta struct {
			Content          *string `json:"content"`
			ReasoningContent *string `json:"reasoning_content"`
			ToolCalls        []struct {
				Index    int    `json:"index"`
				ID       string `json:"id"`
				Type     string `json:"type"`
				Function struct {
					Name      string `json:"name"`
					Arguments string `json:"arguments"`
				} `json:"function"`
			} `json:"tool_calls"`
		} `json:"delta"`
		FinishReason *string `json:"finish_reason"`
	} `json:"choices"`
	Usage *usageJSON `json:"usage"`
	Error *struct {
		Message string `json:"message"`
		Type    string `json:"type"`
	} `json:"error"`
}

func truncate(b []byte, n int) string {
	if len(b) <= n {
		return string(b)
	}
	return string(b[:n]) + "…"
}
