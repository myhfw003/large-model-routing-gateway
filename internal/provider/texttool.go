package provider

import (
	"crypto/rand"
	"encoding/json"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/myhfw003/large-model-routing-gateway/internal/protocol/ir"
)

// 上游把工具调用吐成正文文本的适配（MiniMax 文本模式）。
//
// 2026-12-15 实测：MiniMax-M3.1-Flash 在长会话 + 多工具的场景下，有时不返回结构化的
// tool_calls，而是把整个调用写成正文。Claude Code 收到的是普通 assistant 文本，
// 照原样显示给用户，回合以 stop_reason=stop 结束，Agent 循环直接断掉——
// 用户看到的是一串带特殊标记的 XML。
//
// 文本形态（元素之间用 MiniMax 的特殊标记分隔，标记里带零宽空格 U+200B）：
//
//	]<]minimax[>[<invoke name="Edit">]<]minimax[>[<replace_all>false]<]minimax[>[</file_path>/path/to/file.cs]<]minimax[>[</file_path>…
//
// 特征：
//   - 工具名在 <invoke name="X"> 里；
//   - 参数名直接当标签用（<old_string>、<replace_all>…），值紧跟其后；
//   - 收尾标签可能与开标签不配对（模型写得随意），有的参数连开标签都没有，
//     值直接夹在两个收尾标签之间；
//   - 元素之间是形如 "]<]<U+200B>minimax[>[" 的特殊标记，不同位置形态略有出入。
//
// 转换的门槛有意设得很高，缺一不可：
//  1. 正文里必须有 MiniMax 的特殊标记（普通回答里不会出现）；
//  2. 工具名必须在请求的 tools 声明里；
//  3. 至少解析出一个声明过的参数。
//
// 任何一条不满足就原样当文本返回——把普通回答误转成工具调用，代价是客户端会真的
// 去执行一次没打算执行的调用；转不出来只是维持现状（Agent 循环停下，用户重试）。

const (
	toolMarkerLeft  = "[]<\u200b" // 标记左半可能出现的字符（方括号、尖括号、零宽空格）
	toolMarkerRight = "[]>\u200b" // 标记右半可能出现的字符
	toolMarkerWord  = "minimax"
)

// toolTextMarkerRe 匹配 MiniMax 的特殊标记：夹在括号与零宽字符之间的 "minimax"。
//
// 标记的具体形态随位置变化（零宽空格有时在括号之间，有时不在），所以按
// 「词 + 两侧的括号与零宽字符」整体匹配。两侧都要有字符：正文里单独出现的
// "minimax" 只是普通单词，不能当标记。两侧的长度都要设上限：
//   - 左侧要吃掉标记前那个右方括号（它本来就是标记的一部分，不能留在参数值里）；
//   - 右侧不能吃掉下一个标签的 "<"，否则 "<invoke name=..." 就被吃掉了。
var toolTextMarkerRe = regexp.MustCompile(`[\[\]<\x{200B}]{1,5}minimax[\[\]>\x{200B}]{1,4}`)

// stripToolTextMarkers 去掉正文里的特殊标记。
func stripToolTextMarkers(s string) string {
	return toolTextMarkerRe.ReplaceAllString(s, "")
}

// toolCallNameRe 匹配工具名标签。
var toolCallNameRe = regexp.MustCompile(`<(?:invoke|tool_use|tool|function)\s+name="([^"]+)"\s*>`)

// toolCallNames 是工具名标签可能用的名字。
var toolCallNames = []string{"invoke", "tool_use", "tool", "function"}

// wrapperTags 是包裹整个调用（或一组调用）的标签：<function_calls>、</invoke> 之类。
var wrapperTags = map[string]bool{
	"invoke": true, "tool_use": true, "tool": true, "function": true, "function_calls": true,
}

// toolTokenRe 匹配标签或正文片段。
//
// 末尾的 "<" 分支不能省：参数值里可能有 "<RunInstance, Task>" 这种不是标签的
// 尖括号内容，正则匹配不上时若没有兜底分支，那个 "<" 会被整段丢掉。
var toolTokenRe = regexp.MustCompile(`</?[A-Za-z_][A-Za-z0-9_.-]*(\s[^>]*)?>|[^<]+|<`)

// tagNameAttrRe 提取标签里的 name="…" 属性。
var tagNameAttrRe = regexp.MustCompile(`\sname="([^"]*)"`)

// looksLikeToolCallText 判断一段正文里有没有工具名标签。
//
// 它只是「像」，不是「是」：普通回答里也可能出现 <invoke name="X">（比如讨论这个
// 问题本身）。是否转换还要看有没有特殊标记、工具是否声明过。
func looksLikeToolCallText(s string) bool {
	return toolCallNameRe.MatchString(s)
}

// parsedToolCall 是一次解析出来的文本形态工具调用。
type parsedToolCall struct {
	Name string
	Args map[string]any
}

// parseToolCallText 解析单个文本形态的工具调用。
func parseToolCallText(text string, tools []ir.Tool) (string, map[string]any, bool) {
	calls, ok := parseToolCallTexts(text, tools)
	if !ok {
		return "", nil, false
	}
	return calls[0].Name, calls[0].Args, true
}

// parseToolCallTexts 解析文本形态的工具调用（一段正文里可能有好几个）。
//
// 返回的工具调用都带齐了工具名与参数；一个都解析不出来时 ok 为 false，
// 调用方应放弃转换。
func parseToolCallTexts(text string, tools []ir.Tool) ([]parsedToolCall, bool) {
	if len(tools) == 0 || !toolTextMarkerRe.MatchString(text) {
		return nil, false
	}
	clean := stripToolTextMarkers(text)

	locs := toolCallNameRe.FindAllStringSubmatchIndex(clean, -1)
	var out []parsedToolCall
	for n, loc := range locs {
		end := len(clean)
		if n+1 < len(locs) {
			end = locs[n+1][0]
		}
		name := clean[loc[2]:loc[3]]
		schema := toolSchema(tools, name)
		if schema == nil {
			// 工具不在声明里：模型自造的工具名，转出来客户端也不认。
			continue
		}
		if args, ok := parseToolParams(clean[loc[1]:end], schema); ok {
			out = append(out, parsedToolCall{Name: name, Args: args})
		}
	}
	return out, len(out) > 0
}

// parseToolParams 解析工具名标签之后的参数区。
//
// 模型写得很随意：参数名当标签用、收尾标签和开标签对不上、有的参数连开标签都没有
// （值直接夹在两个收尾标签之间）。解析按「标签切段」走：
//   - 开标签给出参数名；
//   - 收尾标签把累积的正文收进参数——有开标签时收给开标签（模型的收尾标签经常写错），
//     没有开标签时由收尾标签自己认领；
//   - 不是声明过的参数名的标签，统统当正文（参数值里的 XML、泛型里的尖括号）。
//
// 参数值按工具声明的类型转换（schema 里有 boolean / number 就转成对应类型），
// 避免把 false 这样的字符串塞给客户端。
func parseToolParams(body string, schema map[string]string) (map[string]any, bool) {
	params := map[string]any{}
	pending := "" // 待认领的名字（开标签）
	buf := ""     // 累积的正文
	flush := func() {
		if pending != "" {
			params[pending] = buf
			pending = ""
		}
		buf = ""
	}

	for _, tok := range toolTokenRe.FindAllString(body, -1) {
		if !strings.HasPrefix(tok, "<") {
			buf += tok
			continue
		}
		name, attr := tagName(tok)
		closing := strings.HasPrefix(tok, "</")

		if _, known := schema[name]; known {
			if !closing {
				// 新的开标签：上一个没等到收尾就先收掉。
				if pending != "" {
					params[pending] = buf
				}
				pending = name
				buf = ""
				continue
			}
			if pending != "" {
				params[pending] = buf
				pending = ""
			} else {
				// 没有开标签时，由收尾标签认领这段正文。
				params[name] = buf
			}
			buf = ""
			continue
		}

		switch {
		case wrapperTags[name]:
			// 包裹标签：收尾时把上一个参数收掉，其余情况（开标签、</function_calls>）跳过。
			if closing {
				flush()
			}
		case name == "parameter":
			// <parameter name="x">值</parameter>：名字在属性里。
			if closing {
				flush()
			} else if _, ok := schema[attr]; ok {
				if pending != "" {
					params[pending] = buf
				}
				pending = attr
				buf = ""
			}
		default:
			// 不是参数名：这是参数值里的 XML（比如代码里的 <RunInstance>），原样留在值里。
			buf += tok
		}
	}
	if pending != "" {
		params[pending] = buf
	}

	// 只保留工具声明里有的参数：模型自造的名字客户端不认。
	known := map[string]any{}
	for k, v := range params {
		typ, ok := schema[k]
		if !ok {
			continue
		}
		s, _ := v.(string)
		// 值不能去空格：old_string / new_string 要与文件逐字相同，
		// 去掉缩进就匹配不上了。
		known[k] = coerceType(typ, s)
	}
	return known, len(known) > 0
}

// tagName 取标签名（去掉开闭标记与属性），并顺带取出 name="…" 属性。
func tagName(tok string) (name, attr string) {
	inner := strings.TrimPrefix(tok, "</")
	inner = strings.TrimPrefix(inner, "<")
	inner = strings.TrimSuffix(inner, ">")
	if m := tagNameAttrRe.FindStringSubmatch(inner); m != nil {
		attr = m[1]
	}
	if sp := strings.IndexAny(inner, " \t\r\n"); sp >= 0 {
		inner = inner[:sp]
	}
	return inner, attr
}

// toolSchema 返回工具声明里各参数的类型表。
func toolSchema(tools []ir.Tool, name string) map[string]string {
	for _, t := range tools {
		if t.Name != name {
			continue
		}
		out := map[string]string{}
		var schema struct {
			Properties map[string]struct {
				Type string `json:"type"`
			} `json:"properties"`
		}
		if json.Unmarshal(t.Parameters, &schema) == nil {
			for k, v := range schema.Properties {
				out[k] = v.Type
			}
		}
		return out
	}
	return nil
}

// coerceType 按声明的类型转换参数值。
//
// 模型给的值都是字符串：replace_all 的 "false" 得转成布尔，
// 否则客户端拿到的参数类型不对。
func coerceType(typ, value string) any {
	switch typ {
	case "boolean":
		if b, err := strconv.ParseBool(value); err == nil {
			return b
		}
	case "number", "integer":
		if f, err := strconv.ParseFloat(value, 64); err == nil {
			return f
		}
	case "array", "object":
		var v any
		if err := json.Unmarshal([]byte(value), &v); err == nil {
			return v
		}
	}
	return value
}

// newToolCallID 生成一个工具调用 ID（上游没给，网关补一个）。
func newToolCallID() string {
	return "call_" + rand.Text()
}

// --- 流式嗅探 ---
//
// 流式响应不能等全文到齐再决定：正常文本要立刻转发，不能因为「也许后面跟着
// 工具调用」就压住开头。这里只压住正文末尾一小段——只要这段还可能是
// 「标记 + 工具名标签」的开头，就先不转发；一旦确认，切换到收集模式，
// 后面的正文全部缓冲，流结束时统一解析。

// textToolSniffer 增量判断流式正文是不是文本形态的工具调用。
type textToolSniffer struct {
	tools   []ir.Tool
	enabled bool
	pending string // 尚未转发的正文（可能是标记的开头）
	collect bool   // 已确认是文本形态工具调用：之后全部缓冲
	text    strings.Builder
}

func newTextToolSniffer(tools []ir.Tool, enabled bool) *textToolSniffer {
	return &textToolSniffer{tools: tools, enabled: enabled && len(tools) > 0}
}

// feed 吃进一段正文增量，返回此刻可以放心转发的部分。
func (s *textToolSniffer) feed(delta string) string {
	if s.collect {
		s.text.WriteString(delta)
		return ""
	}
	if !s.enabled {
		return delta
	}
	s.pending += delta
	start, complete := toolCallTextStart(s.pending)
	if complete {
		out := s.pending[:start]
		s.collect = true
		s.text.WriteString(s.pending[start:])
		s.pending = ""
		return out
	}
	boundary := start
	if start < 0 {
		// 没有可疑的开头：全部转发。
		boundary = len(s.pending)
	}
	boundary = runeBoundary(s.pending, boundary)
	out := s.pending[:boundary]
	s.pending = s.pending[boundary:]
	return out
}

// runeBoundary 把转发边界挪到不会劈开字符的位置。
//
// 末尾不完整的 UTF-8 序列先压住，等后续增量补齐。JSON 增量本来不会把一个字符
// 拆成两半，兜底是为了标记里的零宽空格万一被拆开时仍能认出来。
func runeBoundary(s string, i int) int {
	for i > 0 && i < len(s) && !utf8.RuneStart(s[i]) {
		i--
	}
	if i < len(s) && !utf8.FullRune([]byte(s[i:])) {
		return i
	}
	return i
}

// flush 在流结束时返回还没转发的正文。
//
// 收集模式下返回的是收集到的全文：只有调用方决定不转换时才该用它
// （解析失败，或者上游已经给了结构化工具调用），把正文原样交还。
func (s *textToolSniffer) flush() string {
	out := s.pending
	s.pending = ""
	if s.collect {
		out = s.text.String()
		s.text.Reset()
	}
	return out
}

// parse 在流结束时解析收集到的正文；没进入收集模式或解析不出来时 ok 为 false。
func (s *textToolSniffer) parse() ([]parsedToolCall, bool) {
	if !s.collect {
		return nil, false
	}
	return parseToolCallTexts(s.text.String(), s.tools)
}

// toolCallTextStart 在 s 里找最早的一个位置，从它到末尾要么是
// 「标记 + 工具名标签」的开头（返回位置与 false），要么是完整的工具名标签
// （返回位置与 true）。都不沾边时返回 -1。
func toolCallTextStart(s string) (int, bool) {
	for i := 0; i < len(s); i++ {
		// 标记左半：1~5 个括号 / 零宽字符。
		k := skipRunes(s, i, toolMarkerLeft, 5)
		if k == i {
			continue
		}
		rest := s[k:]
		if !strings.HasPrefix(toolMarkerWord, rest) && !strings.HasPrefix(rest, toolMarkerWord) {
			continue
		}
		if len(rest) < len(toolMarkerWord) {
			return i, false // 标记还没收全
		}
		rest = rest[len(toolMarkerWord):]

		// 标记右半：1~4 个括号 / 零宽字符。
		m := skipRunes(rest, 0, toolMarkerRight, 4)
		if m == len(rest) {
			// 右半还没收全（可能一个字符都还没到）：先压住。
			return i, false
		}
		if m == 0 {
			continue // 后面跟的不是标记右半：这个位置不是标记
		}
		rest = strings.TrimLeft(rest[m:], " \t\r\n")

		// 工具名标签：<(invoke|tool_use|tool|function)\s+name="
		partial := false
		for _, name := range toolCallNames {
			open := "<" + name
			switch {
			case strings.HasPrefix(open, rest):
				partial = true
			case strings.HasPrefix(rest, open):
				tail := strings.TrimLeft(rest[len(open):], " \t\r\n")
				switch {
				case tail == "" || strings.HasPrefix(`name="`, tail):
					partial = true
				case strings.HasPrefix(tail, `name="`):
					return i, true
				}
			}
		}
		if partial {
			return i, false
		}
	}
	return -1, false
}

// skipRunes 从 s[i] 起跳过至多 max 个属于 set 的字符，返回新的下标。
func skipRunes(s string, i int, set string, max int) int {
	for n := 0; n < max && i < len(s); n++ {
		r, size := utf8.DecodeRuneInString(s[i:])
		if !strings.ContainsRune(set, r) {
			break
		}
		i += size
	}
	return i
}

// convertTextToolCalls 把非流式响应正文里的文本形态工具调用换成结构化工具调用，
// 返回转换出来的调用个数。
//
// 只有整条正文都是工具调用时才转换：标记之前的普通正文原样保留，
// 思考块不动。已经有结构化工具调用时也不动。
func convertTextToolCalls(msg *ir.Message, tools []ir.Tool, enabled bool) int {
	if !enabled || len(tools) == 0 {
		return 0
	}
	var text strings.Builder
	for _, p := range msg.Parts {
		if p.Kind == ir.PartToolUse {
			return 0
		}
		if p.Kind == ir.PartText {
			text.WriteString(p.Text)
		}
	}
	raw := text.String()
	calls, ok := parseToolCallTexts(raw, tools)
	if !ok {
		return 0
	}

	// 第一个标记之前的正文是模型的正常说明，保留下来。
	prefix := ""
	if marker := toolTextMarkerRe.FindStringIndex(raw); marker != nil {
		if tag := toolCallNameRe.FindStringIndex(raw); tag != nil && tag[0] >= marker[0] {
			prefix = raw[:marker[0]]
		}
	}

	parts := make([]ir.Part, 0, len(calls)+2)
	for _, p := range msg.Parts {
		if p.Kind == ir.PartThinking {
			parts = append(parts, p)
		}
	}
	if strings.TrimSpace(prefix) != "" {
		parts = append(parts, ir.Part{Kind: ir.PartText, Text: prefix})
	}
	for _, c := range calls {
		args, err := json.Marshal(c.Args)
		if err != nil {
			continue
		}
		parts = append(parts, ir.Part{
			Kind:       ir.PartToolUse,
			ToolCallID: newToolCallID(),
			ToolName:   c.Name,
			Input:      args,
		})
	}
	msg.Parts = parts
	return len(calls)
}
