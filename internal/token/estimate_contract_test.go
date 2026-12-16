package token

import (
	"encoding/json"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"

	"github.com/myhfw003/large-model-routing-gateway/internal/protocol/ir"
)

// 本文件是 token 估算的「契约测试」（C4 项）。
//
// 估算规则（读 internal/token/estimate.go 得出）：
//  1. 按 rune 遍历文本：r < 0x80 记 other；Han / Hiragana / Katakana / Hangul 记 cjk；
//     其余（含全角标点、emoji、拉丁扩展、西里尔）记 other。
//  2. tokens = ceil(cjk * 3/5) + ceil(other / 4)，即 (cjk*3+4)/5 与 (other+3)/4 的整数除法。
//     汉字按 1 字 ≈ 0.6 token 计（2026-12-16 对着 MiniMax 实测校准）。
//  3. 空串得 0；非空串至少 1（代码里 tokens == 0 && s != "" 的兜底分支）。
//  4. EstimatePart：text / thinking 走 EstimateText；image 固定 1024；
//     tool_use = EstimateText(ToolName) + len(Input)/4 + 8；tool_result = len(Output)/4 + 8；
//     其他 Kind 为 0。
//  5. EstimateRequest = Σ system 各段 + Σ(每条消息 4 + 各段) + Σ(工具 Name + Description + len(Parameters)/4 + 8)。
//
// 期望值全部手算，不调用被测函数自证。

// contractRequest 构造一个覆盖 system / 四种角色 / thinking / 文本 / 工具 / 图像的请求。
//
// 手算各部分：
//
//	system          : "abcd"=1 + "系统提示"=3                       = 4
//	msg[system]     : 4 + thinking "思考"=2                          = 6
//	msg[user]       : 4 + text "你好，世界"=4 + thinking "abcd"=1     = 9
//	msg[assistant]  : 4 + thinking "推理过程"=3 + text "abcdefgh"=2
//	                    + tool_use(read_file, 15 字节入参)=3+3+8=14
//	                    + image=1024                                 = 1047
//	msg[tool]       : 4 + tool_result(11 字节输出)=2+8=10
//	                    + thinking "工具思考"=3                      = 17
//	tools[0]        : read_file=3 + "读取文件内容"=4 + 17/4=4 + 8    = 19
//	tools[1]        : "abcd"=1 + ""=0 + 0/4=0 + 8                    = 9
//
// 合计 = 4 + 6 + 9 + 1047 + 17 + 19 + 9 = 1111
func contractRequest() *ir.Request {
	return &ir.Request{
		System: []ir.Part{
			{Kind: ir.PartText, Text: "abcd"},
			{Kind: ir.PartText, Text: "系统提示"},
		},
		Messages: []ir.Message{
			{Role: ir.RoleSystem, Parts: []ir.Part{
				{Kind: ir.PartThinking, Text: "思考"},
			}},
			{Role: ir.RoleUser, Parts: []ir.Part{
				{Kind: ir.PartText, Text: "你好，世界"},
				{Kind: ir.PartThinking, Text: "abcd"},
			}},
			{Role: ir.RoleAssistant, Parts: []ir.Part{
				{Kind: ir.PartThinking, Text: "推理过程"},
				{Kind: ir.PartText, Text: "abcdefgh"},
				{Kind: ir.PartToolUse, ToolName: "read_file", Input: json.RawMessage(`{"path":"a.go"}`)},
				{Kind: ir.PartImage},
			}},
			{Role: ir.RoleTool, Parts: []ir.Part{
				{Kind: ir.PartToolResult, Output: json.RawMessage(`{"ok":true}`)},
				{Kind: ir.PartThinking, Text: "工具思考"},
			}},
		},
		Tools: []ir.Tool{
			{Name: "read_file", Description: "读取文件内容", Parameters: json.RawMessage(`{"type":"object"}`)},
			{Name: "abcd", Description: "", Parameters: nil},
		},
	}
}

// TestContractFixtureLengths 固定手算所依赖的 JSON 字面量字节长度。
// 长度一旦变化，说明下面的手算期望值需要重算，而不是估算规则变了。
func TestContractFixtureLengths(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want int
	}{
		{"tool_use 入参", `{"path":"a.go"}`, 15},
		{"tool_result 输出", `{"ok":true}`, 11},
		{"工具参数", `{"type":"object"}`, 17},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := len(c.in); got != c.want {
				t.Errorf("len(%s) = %d，期望 %d", c.name, got, c.want)
			}
		})
	}
}

// TestEstimateTextExpectedValues 性质 1：中文、英文、数字、标点、混合文本与手算一致。
func TestEstimateTextExpectedValues(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want int
	}{
		{"空串", "", 0},
		{"单个 ASCII", "a", 1},
		{"四个 ASCII 恰好一个 token", "abcd", 1},
		{"五个 ASCII 进位", "abcde", 2},
		{"八个 ASCII 仍是两个", "abcdefgh", 2},
		{"九个 ASCII 进位到三个", "abcdefghi", 3},
		{"纯汉字按 0.6 字计", "中文测试", 3},
		{"汉字加全角逗号", "你好，世界", 4},
		{"英文句子 13 字符", "Hello, world!", 4},
		{"纯数字 5 字符", "12345", 2},
		{"带千分位的数字 8 字符", "1,000.00", 2},
		{"中英数字混合", "Go语言1.21", 4},
		{"平假名", "ひらがな", 3},
		{"片假名", "カタカナ", 3},
		{"韩文", "한국어", 2},
		{"CJK 扩展 B 汉字", "𠮷野家", 2},
		{"带重音的拉丁字母", "café", 1},
		{"西里尔字母 6 字符", "Привет", 2},
		{"单个 emoji", "😀", 1},
		{"五个 emoji", "😀😀😀😀😀", 2},
		{"汉字加三个 ASCII", "中abc", 2},
		{"汉字加四个 ASCII", "中abcd", 2},
		{"汉字加五个 ASCII", "中abcde", 3},
		{"单个全角句号", "。", 1},
		{"三个全角标点", "。，！", 1},
		{"七个全角标点", "。，！？；：、", 2},
		{"省略号", "……", 1},
		{"破折号", "——", 1},
		{"全角空格", "　", 1},
		{"400 个 ASCII", strings.Repeat("a", 400), 100},
		{"100 个汉字", strings.Repeat("中", 100), 60},
		{"2 个汉字加 400 个 ASCII", "中文" + strings.Repeat("a", 400), 102},
		{"非法 UTF-8 按字节逐个计", "\xff\xfe", 1},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := EstimateText(c.in); got != c.want {
				t.Errorf("EstimateText(%q) = %d，期望 %d", c.in, got, c.want)
			}
		})
	}
}

// TestEstimateTextBoundaries 性质 2：空串、纯空白、纯标点的边界。
func TestEstimateTextBoundaries(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want int
	}{
		{"空串必须为 0", "", 0},
		{"单个空格", " ", 1},
		{"三个空格", "   ", 1},
		{"四个空格", "    ", 1},
		{"五个空格", "     ", 2},
		{"制表换行回车空格", "\t\n\r ", 1},
		{"五个换行", "\n\n\n\n\n", 2},
		{"纯半角标点三个", "...", 1},
		{"纯半角标点五个", ",,,,,", 2},
		{"纯全角标点三个", "。，！", 1},
		{"纯全角标点七个", "。，！？；：、", 2},
		{"纯全角引号括号四个", "“”（）", 1},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := EstimateText(c.in); got != c.want {
				t.Errorf("EstimateText(%q) = %d，期望 %d", c.in, got, c.want)
			}
		})
	}
}

// TestEstimateTextBounds 性质：非空输入的估算落在 [ceil(rune数/4), rune数] 内。
//
// 额度预扣依赖这个区间：既不能为 0，也不能超过字符数。
func TestEstimateTextBounds(t *testing.T) {
	samples := []string{
		"a", "ab", "abc", "abcd", "abcde", " ", "\n", "\t\t",
		"中文", "中a", "Go 语言 1.21：路由网关，中英混合 test!",
		"😀", "café", "Привет", "。，！？；：、", strings.Repeat("x", 37),
		strings.Repeat("字", 23), "\xff\xfe\xfd",
	}
	for _, s := range samples {
		runes := utf8.RuneCountInString(s)
		got := EstimateText(s)
		if got < 1 {
			t.Errorf("EstimateText(%q) = %d，非空输入必须至少 1", s, got)
			continue
		}
		if got > runes {
			t.Errorf("EstimateText(%q) = %d，超过 rune 数 %d", s, got, runes)
		}
		if lower := (runes + 3) / 4; got < lower {
			t.Errorf("EstimateText(%q) = %d，低于下界 ceil(%d/4)=%d", s, got, runes, lower)
		}
	}
	if got := EstimateText(""); got != 0 {
		t.Errorf("EstimateText(\"\") = %d，期望 0", got)
	}
}

// TestEstimateTextMonotonicOnAppend 性质：文本变长时估算单调不减。
func TestEstimateTextMonotonicOnAppend(t *testing.T) {
	full := []rune("Go 语言 1.21：路由网关，中英混合 test!")
	prev := 0
	for i := 1; i <= len(full); i++ {
		got := EstimateText(string(full[:i]))
		if got < prev {
			t.Fatalf("前缀 %q 的估算 %d 小于更短前缀的 %d", string(full[:i]), got, prev)
		}
		prev = got
	}
}

// TestEstimateRequestMatchesHandComputed 性质 3：整请求估算等于手算值。
func TestEstimateRequestMatchesHandComputed(t *testing.T) {
	const want = 4 + 6 + 9 + 1047 + 17 + 19 + 9 // = 1111
	if got := EstimateRequest(contractRequest()); got != want {
		t.Errorf("EstimateRequest = %d，期望 %d", got, want)
	}
}

// TestEstimateRequestIsSumOfParts 性质 3：估算等于 system / messages / tools 三部分之和，
// 且每部分等于其自身各段的估算之和。
func TestEstimateRequestIsSumOfParts(t *testing.T) {
	full := contractRequest()

	sysOnly := &ir.Request{System: full.System}
	msgOnly := &ir.Request{Messages: full.Messages}
	toolOnly := &ir.Request{Tools: full.Tools}

	gotSys := EstimateRequest(sysOnly)
	gotMsg := EstimateRequest(msgOnly)
	gotTool := EstimateRequest(toolOnly)

	if sum := gotSys + gotMsg + gotTool; sum != EstimateRequest(full) {
		t.Errorf("三部分之和 %d+%d+%d = %d，与整请求 %d 不一致",
			gotSys, gotMsg, gotTool, sum, EstimateRequest(full))
	}

	// system：各段之和，没有额外开销。
	wantSys := 0
	for _, p := range full.System {
		wantSys += EstimatePart(p)
	}
	if gotSys != wantSys {
		t.Errorf("system 估算 %d != 各段之和 %d", gotSys, wantSys)
	}

	// messages：每条消息 4 的固定开销 + 各段之和。
	wantMsg := 0
	for _, m := range full.Messages {
		wantMsg += 4
		for _, p := range m.Parts {
			wantMsg += EstimatePart(p)
		}
	}
	if gotMsg != wantMsg {
		t.Errorf("messages 估算 %d != 各消息之和 %d", gotMsg, wantMsg)
	}

	// tools：Name + Description + len(Parameters)/4 + 8。
	wantTool := 0
	for _, tl := range full.Tools {
		wantTool += EstimateText(tl.Name) + EstimateText(tl.Description) + len(tl.Parameters)/4 + 8
	}
	if gotTool != wantTool {
		t.Errorf("tools 估算 %d != 各工具之和 %d", gotTool, wantTool)
	}

	// 手算值也要对得上，防止「用实现自证」。
	if gotSys != 4 || gotMsg != 1079 || gotTool != 28 {
		t.Errorf("分部分手算值不符：system=%d(期望 4) messages=%d(期望 1079) tools=%d(期望 28)",
			gotSys, gotMsg, gotTool)
	}
}

// TestEstimateRequestThinkingPerRole 性质 3：各角色的 thinking 段同口径，
// 且角色名本身不计入估算（只有每条消息 4 的固定开销）。
func TestEstimateRequestThinkingPerRole(t *testing.T) {
	const text = "推理过程 abcd" // 4 cjk + 5 other => 3 + 2 = 5
	const wantPart = 5
	if got := EstimateText(text); got != wantPart {
		t.Fatalf("夹具文本估算 %d，期望 %d", got, wantPart)
	}
	for _, role := range []ir.Role{ir.RoleSystem, ir.RoleUser, ir.RoleAssistant, ir.RoleTool} {
		t.Run(string(role), func(t *testing.T) {
			req := &ir.Request{Messages: []ir.Message{{
				Role:  role,
				Parts: []ir.Part{{Kind: ir.PartThinking, Text: text}},
			}}}
			if got := EstimateRequest(req); got != 4+wantPart {
				t.Errorf("角色 %s 的 thinking 消息估算 %d，期望 %d", role, got, 4+wantPart)
			}
		})
	}
}

// TestEstimateRequestConsistentAcrossCallSites 性质 4：同一请求在各处独立算出的值必须相同。
//
// 这是「入口算一次、随请求传递」改造的安全网：只要估算函数是纯函数、
// 不改请求、对 Clone 副本与并发读取结果一致，各调用点现算与入口传递就等价。
//
// 六个调用点（均为 token.EstimateRequest）：
//   - internal/server/chat.go:86        TPM 预检
//   - internal/server/context_trim.go:44 上下文裁剪
//   - internal/router/engine.go:79       路由估算
//   - internal/server/shadow.go:190      影子选型（请求为 Clone 副本）
//   - internal/server/messages.go:62     count_tokens 端点
//   - internal/server/chat.go:400        messages 流式编码器
func TestEstimateRequestConsistentAcrossCallSites(t *testing.T) {
	req := contractRequest()
	want := EstimateRequest(req)

	sites := []struct {
		name string
		call func() int
	}{
		{"chat.go:86 TPM 预检", func() int { return EstimateRequest(req) }},
		{"context_trim.go:44 上下文裁剪", func() int { return EstimateRequest(req) }},
		{"engine.go:79 路由估算", func() int { return EstimateRequest(req) }},
		{"shadow.go:190 影子选型（Clone 副本）", func() int { return EstimateRequest(req.Clone()) }},
		{"messages.go:62 count_tokens", func() int { return EstimateRequest(req) }},
		{"chat.go:400 流式编码器", func() int { return EstimateRequest(req) }},
	}
	for _, s := range sites {
		t.Run(s.name, func(t *testing.T) {
			if got := s.call(); got != want {
				t.Errorf("%s 估算 %d，与入口值 %d 不一致", s.name, got, want)
			}
		})
	}

	// 重复调用稳定。
	for i := 0; i < 100; i++ {
		if got := EstimateRequest(req); got != want {
			t.Fatalf("第 %d 次重复调用得到 %d，期望 %d", i, got, want)
		}
	}

	// 估算不得修改请求，否则后续调用点会拿到不同的值。
	snapshot := req.Clone()
	_ = EstimateRequest(req)
	if !reflect.DeepEqual(req, snapshot) {
		t.Error("EstimateRequest 修改了请求，调用点之间的估算会因此漂移")
	}
}

// TestEstimateRequestConcurrentReadsAgree 性质 4：并发读取（影子流量后台 goroutine）结果一致。
func TestEstimateRequestConcurrentReadsAgree(t *testing.T) {
	req := contractRequest()
	want := EstimateRequest(req)

	const n = 16
	got := make([]int, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			got[i] = EstimateRequest(req.Clone())
		}(i)
	}
	wg.Wait()
	for i, v := range got {
		if v != want {
			t.Errorf("goroutine %d 得到 %d，期望 %d", i, v, want)
		}
	}
}

// TestEstimateRequestMonotonicWithMoreMessages 性质 5：消息条数增加时估算单调不减。
func TestEstimateRequestMonotonicWithMoreMessages(t *testing.T) {
	// 追加消息。
	req := &ir.Request{}
	prev := EstimateRequest(req)
	for i := 0; i < 12; i++ {
		req.Messages = append(req.Messages, ir.Message{
			Role:  ir.RoleUser,
			Parts: []ir.Part{{Kind: ir.PartText, Text: "第" + strconv.Itoa(i) + "轮"}},
		})
		got := EstimateRequest(req)
		if got < prev {
			t.Fatalf("追加第 %d 条消息后估算 %d 小于之前的 %d", i+1, got, prev)
		}
		if got <= prev {
			t.Fatalf("追加第 %d 条消息后估算 %d 没有增加（之前 %d），每条消息至少应多 4", i+1, got, prev)
		}
		prev = got
	}

	// 空消息也要让估算增加。
	before := EstimateRequest(req)
	req.Messages = append(req.Messages, ir.Message{Role: ir.RoleUser})
	if after := EstimateRequest(req); after != before+4 {
		t.Errorf("追加空消息后估算 %d，期望 %d", after, before+4)
	}

	// 追加段、system、工具同样不减。
	steps := []func(){
		func() {
			req.Messages[0].Parts = append(req.Messages[0].Parts, ir.Part{Kind: ir.PartText, Text: "更多内容"})
		},
		func() {
			req.System = append(req.System, ir.Part{Kind: ir.PartText, Text: "系统提示"})
		},
		func() {
			req.Tools = append(req.Tools, ir.Tool{Name: "read_file", Description: "读取文件"})
		},
		func() {
			req.Messages[0].Parts = append(req.Messages[0].Parts, ir.Part{Kind: ir.PartImage})
		},
	}
	prev = EstimateRequest(req)
	for i, step := range steps {
		step()
		got := EstimateRequest(req)
		if got <= prev {
			t.Errorf("第 %d 步追加内容后估算 %d 未增加（之前 %d）", i+1, got, prev)
		}
		prev = got
	}
}

// TestEstimateRequestIndependentOfMapIterationOrder 性质 6：map 遍历顺序不同，估算不变。
func TestEstimateRequestIndependentOfMapIterationOrder(t *testing.T) {
	systemTexts := map[string]string{
		"sys-a": "第一个系统提示",              // 7 cjk => 5
		"sys-b": "second system prompt", // 20 other => 5
		"sys-c": "第三个系统提示 abcd",         // 7 cjk + 5 other => 7
		"sys-d": "fourth",               // 6 other => 2
	}
	messageTexts := map[ir.Role]string{
		ir.RoleSystem:    "系统消息",       // 4  => 4 + 3 = 7
		ir.RoleUser:      "用户消息 hello", // 4 cjk + 6 other = 5 => 4 + 5 = 9
		ir.RoleAssistant: "助手消息",       // 4  => 4 + 3 = 7
		ir.RoleTool:      "工具消息 12345", // 4 cjk + 6 other = 5 => 4 + 5 = 9
	}
	toolTexts := map[string]string{
		"read_file":  "读取文件内容",      // 3 + 4 + 8 = 15
		"write_file": "写入文件内容 abcd", // 3 + 6 + 8 = 17
		"search":     "搜索",          // 2 + 2 + 8 = 12
	}

	// map 的遍历顺序每次随机；估算只取决于内容之和。
	build := func() *ir.Request {
		req := &ir.Request{}
		for _, s := range systemTexts {
			req.System = append(req.System, ir.Part{Kind: ir.PartText, Text: s})
		}
		for role, s := range messageTexts {
			req.Messages = append(req.Messages, ir.Message{
				Role:  role,
				Parts: []ir.Part{{Kind: ir.PartThinking, Text: s}},
			})
		}
		for name, desc := range toolTexts {
			req.Tools = append(req.Tools, ir.Tool{Name: name, Description: desc})
		}
		return req
	}

	// 手算：system 5+5+7+2=19；messages 7+9+7+9=32；tools 15+17+12=44；合计 95。
	const want = 95
	first := EstimateRequest(build())
	if first != want {
		t.Fatalf("首次构造估算 %d，手算期望 %d", first, want)
	}
	for i := 0; i < 200; i++ {
		if got := EstimateRequest(build()); got != want {
			t.Fatalf("第 %d 次按不同遍历顺序构造得到 %d，期望 %d", i, got, want)
		}
	}
}

// TestEstimateRequestIndependentOfJSONKeyOrder 性质 6：JSON 键顺序不同（字节长度相同），估算不变。
func TestEstimateRequestIndependentOfJSONKeyOrder(t *testing.T) {
	a := &ir.Request{
		Messages: []ir.Message{{Role: ir.RoleAssistant, Parts: []ir.Part{
			{Kind: ir.PartToolUse, ToolName: "t", Input: json.RawMessage(`{"a":1,"b":22}`)},
			{Kind: ir.PartToolResult, Output: json.RawMessage(`{"a":1,"b":22}`)},
		}}},
		Tools: []ir.Tool{{Name: "t", Parameters: json.RawMessage(`{"a":1,"b":22}`)}},
	}
	b := &ir.Request{
		Messages: []ir.Message{{Role: ir.RoleAssistant, Parts: []ir.Part{
			{Kind: ir.PartToolUse, ToolName: "t", Input: json.RawMessage(`{"b":22,"a":1}`)},
			{Kind: ir.PartToolResult, Output: json.RawMessage(`{"b":22,"a":1}`)},
		}}},
		Tools: []ir.Tool{{Name: "t", Parameters: json.RawMessage(`{"b":22,"a":1}`)}},
	}
	if len(a.Tools[0].Parameters) != len(b.Tools[0].Parameters) {
		t.Fatalf("夹具字节长度不一致：%d vs %d", len(a.Tools[0].Parameters), len(b.Tools[0].Parameters))
	}
	if got, want := EstimateRequest(a), EstimateRequest(b); got != want {
		t.Errorf("键顺序不同得到 %d 与 %d，期望相同", got, want)
	}
}

// TestEstimateRequestIndependentOfSliceOrder 性质 6：同一集合内顺序不同，估算不变。
func TestEstimateRequestIndependentOfSliceOrder(t *testing.T) {
	parts := []ir.Part{
		{Kind: ir.PartText, Text: "中文"},
		{Kind: ir.PartThinking, Text: "思考过程"},
		{Kind: ir.PartImage},
		{Kind: ir.PartToolUse, ToolName: "read_file", Input: json.RawMessage(`{"path":"a.go"}`)},
	}
	messages := []ir.Message{
		{Role: ir.RoleUser, Parts: parts[:2]},
		{Role: ir.RoleAssistant, Parts: parts[2:]},
		{Role: ir.RoleTool, Parts: []ir.Part{{Kind: ir.PartToolResult, Output: json.RawMessage(`{"ok":true}`)}}},
	}
	tools := []ir.Tool{
		{Name: "read_file", Description: "读取文件内容", Parameters: json.RawMessage(`{"type":"object"}`)},
		{Name: "write_file", Description: "写入文件内容", Parameters: json.RawMessage(`{}`)},
		{Name: "abcd", Description: "搜索"},
	}

	rotate := func(i, k, n int) int { return (i + k) % n }
	want := EstimateRequest(&ir.Request{System: parts, Messages: messages, Tools: tools})

	for k := 1; k < len(parts); k++ {
		sys := make([]ir.Part, len(parts))
		for i := range parts {
			sys[i] = parts[rotate(i, k, len(parts))]
		}
		if got := EstimateRequest(&ir.Request{System: sys}); got != EstimateRequest(&ir.Request{System: parts}) {
			t.Errorf("system 段轮转 %d 后估算变化：%d", k, got)
		}
	}
	for k := 1; k < len(messages); k++ {
		msgs := make([]ir.Message, len(messages))
		for i := range messages {
			msgs[i] = messages[rotate(i, k, len(messages))]
		}
		got := EstimateRequest(&ir.Request{System: parts, Messages: msgs, Tools: tools})
		if got != want {
			t.Errorf("消息轮转 %d 后估算 %d，期望 %d", k, got, want)
		}
	}
	for k := 1; k < len(tools); k++ {
		tls := make([]ir.Tool, len(tools))
		for i := range tools {
			tls[i] = tools[rotate(i, k, len(tools))]
		}
		got := EstimateRequest(&ir.Request{System: parts, Messages: messages, Tools: tls})
		if got != want {
			t.Errorf("工具轮转 %d 后估算 %d，期望 %d", k, got, want)
		}
	}
}

// TestEstimateRequestIgnoresUnestimatedFields 性质 4 的补强：估算只依赖
// System / Messages[].Parts / Tools[].{Name,Description,Parameters}，
// 其余字段改动不得影响结果（否则「入口算一次」会与现算不一致）。
func TestEstimateRequestIgnoresUnestimatedFields(t *testing.T) {
	base := contractRequest()
	want := EstimateRequest(base)

	mut := base.Clone()
	mut.RequestID = "req-0001"
	mut.Protocol = "messages"
	mut.AgentProfile = "claude-code"
	mut.ClientModel = "claude-sonnet-4-6"
	mut.Model = "auto"
	mut.Pin = &ir.Pin{Provider: "deepseek", Model: "deepseek-v4-pro", Source: "header"}
	temp := 0.5
	mut.Params = ir.GenParams{
		Temperature:     &temp,
		TopP:            &temp,
		MaxOutputTokens: 4096,
		ReasoningEffort: "high",
		ThinkingType:    "enabled",
		ThinkingBudget:  1024,
		StopSequences:   []string{"stop"},
		JSONMode:        true,
	}
	mut.Stream = true
	mut.Beta = true
	mut.StoreResponse = true
	mut.Hints = ir.Hints{
		Quality: "high", MaxCost: 1.5, CacheOff: true,
		Deferrable: true, Trace: true, PinOff: true, ShadowOff: true,
	}
	mut.Absorbed = []string{"tool.strict", "context_trimmed:2"}
	mut.RawProtocol = json.RawMessage(`{"model":"auto"}`)

	for i := range mut.System {
		mut.System[i].MediaType = "text/plain"
		mut.System[i].Data = []byte("0123456789")
		mut.System[i].URL = "https://example.com/a.png"
		mut.System[i].ToolCallID = "call_1"
		mut.System[i].Signature = "sig"
		mut.System[i].CacheControl = &ir.CacheControl{Type: "ephemeral", TTL: "5m"}
	}
	for i := range mut.Messages {
		mut.Messages[i].Name = "name-" + strconv.Itoa(i)
		for j := range mut.Messages[i].Parts {
			p := &mut.Messages[i].Parts[j]
			p.MediaType = "image/png"
			p.Data = []byte("0123456789")
			p.URL = "https://example.com/a.png"
			p.ToolCallID = "call_" + strconv.Itoa(j)
			p.Signature = "sig"
			p.CacheControl = &ir.CacheControl{Type: "ephemeral"}
		}
	}
	for i := range mut.Tools {
		mut.Tools[i].Custom = true
		mut.Tools[i].CacheControl = &ir.CacheControl{Type: "ephemeral", TTL: "5m"}
	}

	if got := EstimateRequest(mut); got != want {
		t.Errorf("改动不参与估算的字段后估算 %d，期望保持 %d", got, want)
	}
}

// TestEstimatePartImageFixedBudget 图像段按固定视觉预算估算，与载荷大小无关。
func TestEstimatePartImageFixedBudget(t *testing.T) {
	small := ir.Part{Kind: ir.PartImage, MediaType: "image/png", Data: []byte{1, 2, 3}}
	large := ir.Part{Kind: ir.PartImage, MediaType: "image/png", Data: make([]byte, 1<<20)}
	if got := EstimatePart(small); got != 1024 {
		t.Errorf("小图像估算 %d，期望 1024", got)
	}
	if got := EstimatePart(large); got != 1024 {
		t.Errorf("1MB 图像估算 %d，期望 1024", got)
	}
}

// TestEstimatePartUnknownKindZero 未知 Kind 不计入估算。
func TestEstimatePartUnknownKindZero(t *testing.T) {
	for _, kind := range []string{"", "unknown", "audio", "document"} {
		p := ir.Part{Kind: kind, Text: "中文", ToolName: "read_file", Input: json.RawMessage(`{}`)}
		if got := EstimatePart(p); got != 0 {
			t.Errorf("Kind=%q 的段估算 %d，期望 0", kind, got)
		}
	}
}
