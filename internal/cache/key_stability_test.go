// 缓存键与稳定前缀哈希的回归测试（C3）。
//
// 这些测试是哈希实现的安全网：Key / PrefixHash 都基于 digest 流式喂给 sha256
// （长度前缀字段），一旦字段顺序、字段集合或省略语义发生变化，字节级结果就会变，
// 下面的黄金值断言必须失败。
//
// 黄金值由当前实现跑出后写死，属于「锁定现状」而不是「证明现状正确」；
// 任何一次有意的字节级改动，都需要同步更新这里的常量。
package cache

import (
	"encoding/json"
	"testing"

	"github.com/myhfw003/large-model-routing-gateway/internal/protocol/ir"
)

// 黄金值的调用参数，测试里所有 Key 调用都用这一对，便于对照。
const (
	goldenClient = "client-a"
	goldenAgent  = "claude-code"
)

// 黄金哈希值：固定请求在当前实现下的 Key / PrefixHash。
const (
	goldenKey    = "058cdd9937e8fa25a3b5808af13c8e100c314ab502f75801e6d0be33a4d13248"
	goldenPrefix = "431d8a29ecc096e6da88d391d3ee7b97049f53343faec9f550450fb3080bd74a"

	minimalKey    = "a342df2d744e24060ce7942403ff7f7250efe75dfc3b3a6ddc4f5c0ef53753c9"
	minimalPrefix = "08d87f8738bd29c188195f8585fafa2241ac755bf6c15163e0740e41e84eb6a6"
)

// goldenRequest 构造黄金请求：system、user/assistant/tool 消息、thinking 块、
// 工具调用与结果、两个工具定义、全部生成参数都覆盖到。
func goldenRequest() *ir.Request {
	temp := 0.2
	topP := 0.9
	return &ir.Request{
		Protocol:    "messages",
		ClientModel: "claude-sonnet-4",
		Model:       ir.AliasAuto,
		Pin:         &ir.Pin{Provider: "deepseek", Model: "deepseek-v4-pro"},
		System: []ir.Part{
			{Kind: ir.PartText, Text: "你是严谨的代码助手。", CacheControl: &ir.CacheControl{Type: "ephemeral", TTL: "5m"}},
		},
		Messages: []ir.Message{
			{Role: ir.RoleUser, Parts: []ir.Part{
				{Kind: ir.PartText, Text: "读取 /etc/hosts"},
			}},
			{Role: ir.RoleAssistant, Parts: []ir.Part{
				{Kind: ir.PartThinking, Text: "需要先调用 read 工具", Signature: "sig-abc123"},
				{Kind: ir.PartToolUse, ToolCallID: "call_1", ToolName: "read", Input: json.RawMessage(`{"path":"/etc/hosts"}`)},
			}},
			{Role: ir.RoleTool, Parts: []ir.Part{
				{Kind: ir.PartToolResult, ToolCallID: "call_1", ToolName: "read", Output: json.RawMessage(`"127.0.0.1 localhost"`)},
			}},
			{Role: ir.RoleAssistant, Parts: []ir.Part{
				{Kind: ir.PartText, Text: "文件内容如上。"},
			}},
		},
		Tools: []ir.Tool{
			{Name: "read", Description: "读取文件", Parameters: json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"}},"required":["path"]}`)},
			{Name: "grep", Description: "搜索文本", Parameters: json.RawMessage(`{"type":"object","properties":{"pattern":{"type":"string"}}}`)},
		},
		Params: ir.GenParams{
			Temperature:     &temp,
			TopP:            &topP,
			MaxOutputTokens: 512,
			ReasoningEffort: "high",
			ThinkingType:    "enabled",
			ThinkingBudget:  1024,
			StopSequences:   []string{"\n\n"},
			JSONMode:        true,
		},
		Hints: ir.Hints{Quality: "balanced"},
	}
}

// minimalRequest 构造最小请求：没有 system、工具与生成参数，用来锁 omitempty 行为。
func minimalRequest() *ir.Request {
	return &ir.Request{
		Protocol:    "chat",
		ClientModel: "auto",
		Model:       ir.AliasAuto,
		Messages: []ir.Message{{
			Role:  ir.RoleUser,
			Parts: []ir.Part{{Kind: ir.PartText, Text: "你好"}},
		}},
	}
}

// 1. 黄金值锁定：实现一旦改字节级语义，这里必须失败。
func TestKeyStabilityGoldenValues(t *testing.T) {
	req := goldenRequest()
	if got := Key(goldenClient, goldenAgent, req); got != goldenKey {
		t.Errorf("Key 黄金值不符\n got: %s\nwant: %s", got, goldenKey)
	}
	if got := PrefixHash(req); got != goldenPrefix {
		t.Errorf("PrefixHash 黄金值不符\n got: %s\nwant: %s", got, goldenPrefix)
	}

	min := minimalRequest()
	if got := Key(goldenClient, goldenAgent, min); got != minimalKey {
		t.Errorf("最小请求 Key 黄金值不符\n got: %s\nwant: %s", got, minimalKey)
	}
	if got := PrefixHash(min); got != minimalPrefix {
		t.Errorf("最小请求 PrefixHash 黄金值不符\n got: %s\nwant: %s", got, minimalPrefix)
	}
}

// 摘要的字段边界必须无歧义：长度前缀保证「("ab","c")」与「("a","bc")」不会撞在一起。
// 用分隔符拼接的实现会撞，所以这条要单独锁住。
func TestKeyStabilityFramingIsUnambiguous(t *testing.T) {
	a := minimalRequest()
	a.System = []ir.Part{{Kind: ir.PartText, Text: "ab"}}
	a.Messages = []ir.Message{{Role: ir.RoleUser, Parts: []ir.Part{{Kind: ir.PartText, Text: "c"}}}}

	b := minimalRequest()
	b.System = []ir.Part{{Kind: ir.PartText, Text: "a"}}
	b.Messages = []ir.Message{{Role: ir.RoleUser, Parts: []ir.Part{{Kind: ir.PartText, Text: "bc"}}}}

	if Key(goldenClient, goldenAgent, a) == Key(goldenClient, goldenAgent, b) {
		t.Error("不同字段切分得到了同一个摘要，说明缺少长度前缀")
	}
	if PrefixHash(a) == PrefixHash(b) {
		t.Error("不同字段切分得到了同一个前缀哈希，说明缺少长度前缀")
	}
}

// 2. 同一请求重复调用，结果必须相同（同一指针与各自新建的请求都成立）。
func TestKeyStabilityDeterministic(t *testing.T) {
	req := goldenRequest()
	first := Key(goldenClient, goldenAgent, req)
	firstPrefix := PrefixHash(req)

	for i := 0; i < 5; i++ {
		if got := Key(goldenClient, goldenAgent, req); got != first {
			t.Fatalf("第 %d 次 Key 调用不稳定: %s != %s", i, got, first)
		}
		if got := PrefixHash(req); got != firstPrefix {
			t.Fatalf("第 %d 次 PrefixHash 调用不稳定: %s != %s", i, got, firstPrefix)
		}
	}

	// 重新构造一份完全相同的请求，映射遍历顺序不得影响结果。
	for i := 0; i < 5; i++ {
		again := goldenRequest()
		if got := Key(goldenClient, goldenAgent, again); got != first {
			t.Fatalf("重建请求后 Key 不一致: %s != %s", got, first)
		}
		if got := PrefixHash(again); got != firstPrefix {
			t.Fatalf("重建请求后 PrefixHash 不一致: %s != %s", got, firstPrefix)
		}
	}
}

// 3. 生成参数只进 Key，不进 PrefixHash。
func TestKeyStabilityGenParamsChangeKeyOnly(t *testing.T) {
	base := goldenRequest()
	baseKey := Key(goldenClient, goldenAgent, base)
	basePrefix := PrefixHash(base)

	cases := []struct {
		name   string
		mutate func(*ir.Request)
	}{
		{"temperature", func(r *ir.Request) {
			v := 0.8
			r.Params.Temperature = &v
		}},
		{"max_output_tokens", func(r *ir.Request) { r.Params.MaxOutputTokens = 1024 }},
		{"reasoning_effort", func(r *ir.Request) { r.Params.ReasoningEffort = "low" }},
		{"top_p", func(r *ir.Request) {
			v := 0.5
			r.Params.TopP = &v
		}},
		{"thinking_type", func(r *ir.Request) { r.Params.ThinkingType = "adaptive" }},
		{"thinking_budget", func(r *ir.Request) { r.Params.ThinkingBudget = 2048 }},
		{"stop_sequences", func(r *ir.Request) { r.Params.StopSequences = []string{"END"} }},
		{"json_mode", func(r *ir.Request) { r.Params.JSONMode = false }},
		{"temperature 置空", func(r *ir.Request) { r.Params.Temperature = nil }},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			other := base.Clone()
			tc.mutate(other)

			if got := Key(goldenClient, goldenAgent, other); got == baseKey {
				t.Error("生成参数变化后 Key 必须改变")
			}
			if got := PrefixHash(other); got != basePrefix {
				t.Errorf("生成参数变化后 PrefixHash 必须不变: %s != %s", got, basePrefix)
			}
		})
	}
}

// 4. 消息内容与工具定义的变化，Key 与 PrefixHash 都必须改变。
func TestKeyStabilityContentAndToolsChangeBoth(t *testing.T) {
	base := goldenRequest()
	baseKey := Key(goldenClient, goldenAgent, base)
	basePrefix := PrefixHash(base)

	cases := []struct {
		name   string
		mutate func(*ir.Request)
	}{
		{"system 文本", func(r *ir.Request) { r.System[0].Text = "你是另一个助手。" }},
		{"system 新增一段", func(r *ir.Request) {
			r.System = append(r.System, ir.Part{Kind: ir.PartText, Text: "补充约束"})
		}},
		{"user 文本", func(r *ir.Request) { r.Messages[0].Parts[0].Text = "读取 /etc/passwd" }},
		{"assistant 文本", func(r *ir.Request) { r.Messages[3].Parts[0].Text = "文件内容如下。" }},
		{"消息角色", func(r *ir.Request) { r.Messages[0].Role = ir.RoleSystem }},
		{"消息 Name", func(r *ir.Request) { r.Messages[0].Name = "alice" }},
		{"tool_use 入参", func(r *ir.Request) {
			r.Messages[1].Parts[1].Input = json.RawMessage(`{"path":"/etc/passwd"}`)
		}},
		{"tool_result 输出", func(r *ir.Request) {
			r.Messages[2].Parts[0].Output = json.RawMessage(`"root:x:0:0"`)
		}},
		{"消息顺序", func(r *ir.Request) {
			r.Messages[2], r.Messages[3] = r.Messages[3], r.Messages[2]
		}},
		{"删除最后一条消息", func(r *ir.Request) { r.Messages = r.Messages[:3] }},
		{"工具名", func(r *ir.Request) { r.Tools[0].Name = "read_file" }},
		{"工具描述", func(r *ir.Request) { r.Tools[0].Description = "读取一个文件" }},
		{"工具参数语义", func(r *ir.Request) {
			r.Tools[0].Parameters = json.RawMessage(`{"type":"object","properties":{"path":{"type":"integer"}}}`)
		}},
		{"工具顺序", func(r *ir.Request) { r.Tools[0], r.Tools[1] = r.Tools[1], r.Tools[0] }},
		{"删除一个工具", func(r *ir.Request) { r.Tools = r.Tools[:1] }},
		{"新增一个工具", func(r *ir.Request) {
			r.Tools = append(r.Tools, ir.Tool{Name: "write", Parameters: json.RawMessage(`{"type":"object"}`)})
		}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			other := base.Clone()
			tc.mutate(other)

			if got := Key(goldenClient, goldenAgent, other); got == baseKey {
				t.Error("内容或工具变化后 Key 必须改变")
			}
			if got := PrefixHash(other); got == basePrefix {
				t.Error("内容或工具变化后 PrefixHash 必须改变")
			}
		})
	}
}

// 5. Key 含 client / agent；PrefixHash 与两者无关。
func TestKeyStabilityClientAndAgent(t *testing.T) {
	req := goldenRequest()
	base := Key(goldenClient, goldenAgent, req)

	clients := []string{"client-b", "", "CLIENT-A", "client-a "}
	for _, c := range clients {
		if got := Key(c, goldenAgent, req); got == base {
			t.Errorf("clientID=%q 的 Key 必须与 %q 不同", c, goldenClient)
		}
	}

	agents := []string{"workbuddy", "", "claude-code "}
	for _, a := range agents {
		if got := Key(goldenClient, a, req); got == base {
			t.Errorf("agent=%q 的 Key 必须与 %q 不同", a, goldenAgent)
		}
	}

	// client 与 agent 分属两个字段，拼接歧义不得导致撞键。
	if Key("ab", "c", req) == Key("a", "bc", req) {
		t.Error("client/agent 边界必须可区分，不能只按拼接结果算键")
	}

	// PrefixHash 没有 client / agent 入参，且不含生成参数。
	if got := PrefixHash(req); got != goldenPrefix {
		t.Errorf("PrefixHash 必须与 client/agent 无关: %s != %s", got, goldenPrefix)
	}
}

// 7. 隔离性：同一份请求，不同 client 的 Key 必须不同。
func TestKeyStabilityIsolatesClients(t *testing.T) {
	req := goldenRequest()

	seen := map[string]string{goldenClient: Key(goldenClient, goldenAgent, req)}
	for _, c := range []string{"client-b", "client-c", "tenant-1", "tenant-2"} {
		got := Key(c, goldenAgent, req)
		if got == seen[goldenClient] {
			t.Fatalf("client=%q 命中了 %q 的缓存键，隔离失效", c, goldenClient)
		}
		for other, otherKey := range seen {
			if got == otherKey {
				t.Fatalf("client=%q 与 client=%q 的缓存键相同，隔离失效", c, other)
			}
		}
		seen[c] = got
	}

	// 同一个 client 的 Key 必须稳定，否则隔离也失去意义。
	if Key("client-b", goldenAgent, req) != seen["client-b"] {
		t.Error("同一 client 的 Key 必须稳定")
	}
}

// 6. cache_control 与 signature 不转发，不影响 PrefixHash；thinking 内容要回传上游，必须计入。
func TestKeyStabilityNonForwardedFields(t *testing.T) {
	base := goldenRequest()
	basePrefix := PrefixHash(base)

	cases := []struct {
		name   string
		mutate func(*ir.Request)
	}{
		{"system 的 cache_control", func(r *ir.Request) {
			r.System[0].CacheControl = nil
		}},
		{"cache_control 的 TTL", func(r *ir.Request) {
			r.System[0].CacheControl = &ir.CacheControl{Type: "ephemeral", TTL: "1h"}
		}},
		{"消息段的 cache_control", func(r *ir.Request) {
			r.Messages[0].Parts[0].CacheControl = &ir.CacheControl{Type: "ephemeral", TTL: "5m"}
		}},
		{"工具的 cache_control", func(r *ir.Request) {
			r.Tools[0].CacheControl = &ir.CacheControl{Type: "ephemeral", TTL: "5m"}
		}},
		{"thinking 的 signature", func(r *ir.Request) {
			r.Messages[1].Parts[0].Signature = "sig-zzz999"
		}},
		{"thinking 的 signature 置空", func(r *ir.Request) {
			r.Messages[1].Parts[0].Signature = ""
		}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			other := base.Clone()
			tc.mutate(other)
			if got := PrefixHash(other); got != basePrefix {
				t.Errorf("不转发上游的字段不应影响 PrefixHash: %s != %s", got, basePrefix)
			}
		})
	}

	// 只差 cache_control 的两份请求（各自新增同一段内容），前缀哈希必须相同。
	withCC := base.Clone()
	withCC.Messages[0].Parts = append(withCC.Messages[0].Parts, ir.Part{
		Kind: ir.PartText, Text: "补充说明", CacheControl: &ir.CacheControl{Type: "ephemeral", TTL: "1h"},
	})
	withoutCC := base.Clone()
	withoutCC.Messages[0].Parts = append(withoutCC.Messages[0].Parts, ir.Part{
		Kind: ir.PartText, Text: "补充说明",
	})
	if got, want := PrefixHash(withCC), PrefixHash(withoutCC); got != want {
		t.Errorf("只差 cache_control 的两份请求 PrefixHash 必须相同: %s != %s", got, want)
	}

	// thinking 文本会作为 reasoning_content 回传上游，必须计入 PrefixHash。
	thinking := base.Clone()
	thinking.Messages[1].Parts[0].Text = "换个思路：先列目录"
	if got := PrefixHash(thinking); got == basePrefix {
		t.Error("thinking 内容变化必须改变 PrefixHash")
	}

	// 整个 thinking 块被移除同样改变前缀。
	dropped := base.Clone()
	dropped.Messages[1].Parts = dropped.Messages[1].Parts[1:]
	if got := PrefixHash(dropped); got == basePrefix {
		t.Error("移除 thinking 块必须改变 PrefixHash")
	}
}

// 工具参数的 JSON 键顺序与空白不应影响哈希（规范化后的字节要稳定）。
func TestKeyStabilityCanonicalizesToolJSON(t *testing.T) {
	base := goldenRequest()
	baseKey := Key(goldenClient, goldenAgent, base)
	basePrefix := PrefixHash(base)

	other := base.Clone()
	other.Tools[0].Parameters = json.RawMessage(`{ "required": ["path"], "properties": { "path": { "type": "string" } }, "type": "object" }`)
	other.Messages[1].Parts[1].Input = json.RawMessage(`{ "path" : "/etc/hosts" }`)

	if got := Key(goldenClient, goldenAgent, other); got != baseKey {
		t.Errorf("JSON 键顺序与空白不应影响 Key: %s != %s", got, baseKey)
	}
	if got := PrefixHash(other); got != basePrefix {
		t.Errorf("JSON 键顺序与空白不应影响 PrefixHash: %s != %s", got, basePrefix)
	}
}
