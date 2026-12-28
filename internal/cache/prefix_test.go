package cache

import (
	"encoding/json"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/myhfw003/large-model-routing-gateway/internal/protocol/ir"
)

func textMsg(role ir.Role, text string) ir.Message {
	return ir.Message{Role: role, Parts: []ir.Part{{Kind: ir.PartText, Text: text}}}
}

// turn 按「user → assistant」追加一轮，返回新的请求（原对象不变）。
func turn(base *ir.Request, user, assistant string) *ir.Request {
	out := base.Clone()
	out.Messages = append(out.Messages, textMsg(ir.RoleUser, user), textMsg(ir.RoleAssistant, assistant))
	return out
}

func prefixRequest() *ir.Request {
	return &ir.Request{
		System: []ir.Part{{Kind: ir.PartText, Text: "你是助手"}},
		Tools: []ir.Tool{
			{Name: "read", Description: "读文件", Parameters: json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"}}}`)},
			{Name: "write", Description: "写文件", Parameters: json.RawMessage(`{"type":"object"}`)},
		},
		Messages: []ir.Message{
			textMsg(ir.RoleUser, "第一轮问题"),
			textMsg(ir.RoleAssistant, "第一轮回答"),
		},
	}
}

func TestTrackerFirstThenStable(t *testing.T) {
	tr := NewTracker()
	req := prefixRequest()

	if got := tr.Check("c1", "codex", req, false); got.State != PrefixFirst {
		t.Fatalf("首轮状态 = %+v，期望 first", got)
	}
	second := turn(req, "第二轮问题", "第二轮回答")
	if got := tr.Check("c1", "codex", second, false); got.State != PrefixStable || got.Previous != 2 {
		t.Fatalf("第二轮状态 = %+v，期望 stable 且 previous=2", got)
	}
	third := turn(second, "第三轮问题", "第三轮回答")
	if got := tr.Check("c1", "codex", third, false); got.State != PrefixStable || got.Previous != 4 {
		t.Fatalf("第三轮状态 = %+v，期望 stable 且 previous=4", got)
	}
}

func TestTrackerDetectsChanges(t *testing.T) {
	tests := []struct {
		name       string
		mutate     func(*ir.Request)
		wantReason string
		wantIndex  int
	}{
		{"system 变化", func(r *ir.Request) { r.System[0].Text = "你是另一个助手" }, BreakSystem, 0},
		{"system 增项", func(r *ir.Request) {
			r.System = append(r.System, ir.Part{Kind: ir.PartText, Text: "追加的提示"})
		}, BreakSystem, 0},
		{"工具顺序变化", func(r *ir.Request) { r.Tools[0], r.Tools[1] = r.Tools[1], r.Tools[0] }, BreakTools, 0},
		{"工具描述变化", func(r *ir.Request) { r.Tools[0].Description = "读文本文件" }, BreakTools, 0},
		{"历史被改写", func(r *ir.Request) { r.Messages[1].Parts[0].Text = "被改过的回答" }, BreakHistory, 1},
		{"历史变短", func(r *ir.Request) { r.Messages = r.Messages[:1] }, BreakHistory, 1},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			tr := NewTracker()
			first := prefixRequest()
			tr.Check("c1", "codex", first, false)

			second := turn(first, "第二轮问题", "第二轮回答")
			tc.mutate(second)
			got := tr.Check("c1", "codex", second, false)
			if got.State != PrefixChanged || got.Reason != tc.wantReason {
				t.Fatalf("状态 = %+v，期望 changed/%s", got, tc.wantReason)
			}
			if tc.wantReason == BreakHistory && got.Index != tc.wantIndex {
				t.Errorf("变化位置 = %d，期望 %d", got.Index, tc.wantIndex)
			}

			// 变化后的这一轮成为新基线：同样的请求再发一次应为 stable。
			if again := tr.Check("c1", "codex", second, false); again.State != PrefixStable {
				t.Errorf("变化后重发 = %+v，期望 stable", again)
			}
		})
	}
}

func TestTrackerIgnoresNonForwardedFields(t *testing.T) {
	tr := NewTracker()
	first := prefixRequest()
	tr.Check("c1", "codex", first, false)

	// 以下字段不转发上游，变化不应被算作前缀变化。
	second := turn(first, "第二轮问题", "第二轮回答")
	second.System[0].CacheControl = &ir.CacheControl{Type: "ephemeral"}
	second.Messages[0].Parts = append(second.Messages[0].Parts, ir.Part{Kind: ir.PartThinking, Text: "思考"})
	second.Messages[1].Parts = append(second.Messages[1].Parts, ir.Part{Kind: ir.PartThinking, Text: "思考", Signature: "sig"})
	second.Tools[0].CacheControl = &ir.CacheControl{Type: "ephemeral"}
	// 工具参数只是 key 顺序与空白不同，语义相同。
	second.Tools[0].Parameters = json.RawMessage(`{"properties":{"path":{"type":"string"}},"type":"object"}`)
	second.Params.Temperature = new(float64)

	if got := tr.Check("c1", "codex", second, false); got.State != PrefixStable {
		t.Errorf("状态 = %+v，期望 stable", got)
	}
}

func TestTrackerTrimmed(t *testing.T) {
	tr := NewTracker()
	first := prefixRequest()
	tr.Check("c1", "codex", first, false)

	trimmed := turn(first, "第二轮问题", "第二轮回答")
	trimmed.Messages = trimmed.Messages[1:] // 裁掉最旧一轮
	if got := tr.Check("c1", "codex", trimmed, true); got.State != PrefixChanged || got.Reason != BreakTrimmed {
		t.Fatalf("状态 = %+v，期望 changed/trimmed", got)
	}
}

func TestTrackerSessionIsolation(t *testing.T) {
	tr := NewTracker()
	first := prefixRequest()
	tr.Check("c1", "codex", first, false)

	// 不同虚拟 Key：各自独立的首轮。
	if got := tr.Check("c2", "codex", first, false); got.State != PrefixFirst {
		t.Errorf("其他 client = %+v，期望 first", got)
	}
	// 不同 Agent。
	if got := tr.Check("c1", "claude-code", first, false); got.State != PrefixFirst {
		t.Errorf("其他 agent = %+v，期望 first", got)
	}
	// 另一个对话（首条 user 消息不同）。
	other := prefixRequest()
	other.Messages[0] = textMsg(ir.RoleUser, "另一个问题")
	if got := tr.Check("c1", "codex", other, false); got.State != PrefixFirst {
		t.Errorf("另一个对话 = %+v，期望 first", got)
	}
	// 原对话不受影响。
	if got := tr.Check("c1", "codex", turn(first, "第二轮问题", "第二轮回答"), false); got.State != PrefixStable {
		t.Errorf("原对话 = %+v，期望 stable", got)
	}
}

func TestTrackerExpiryAndEviction(t *testing.T) {
	tr := NewTrackerWith(2, time.Minute)
	now := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)
	tr.now = func() time.Time { return now }

	req := prefixRequest()
	tr.Check("c1", "a", req, false)
	now = now.Add(2 * time.Minute) // 超过 ttl
	if got := tr.Check("c1", "a", req, false); got.State != PrefixFirst {
		t.Errorf("过期后 = %+v，期望 first", got)
	}

	// LRU：最多保留 2 个会话。
	tr.Check("c1", "b", req, false)
	tr.Check("c1", "c", req, false)
	if tr.Len() != 2 {
		t.Fatalf("会话数 = %d，期望 2", tr.Len())
	}
	if got := tr.Check("c1", "a", req, false); got.State != PrefixFirst {
		t.Errorf("被淘汰的会话 = %+v，期望 first", got)
	}
}

func TestTrackerConcurrent(t *testing.T) {
	tr := NewTracker()
	req := prefixRequest()
	var wg sync.WaitGroup
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			tr.Check(fmt.Sprintf("c%d", i%5), "codex", turn(req, fmt.Sprintf("问题 %d", i), "回答"), false)
		}(i)
	}
	wg.Wait()
	if tr.Len() == 0 {
		t.Error("并发写入后会话数不应为 0")
	}
}

// 会话标识头生成的会话键互不相同：两段首句相同的对话不再撞键。
func TestSessionKeyWithIDIsolatesSameFirstMessage(t *testing.T) {
	a := SessionKeyWithID("claude-code", "claude-code", "sess-a")
	b := SessionKeyWithID("claude-code", "claude-code", "sess-b")
	if a == b {
		t.Fatalf("不同会话标识应得到不同键: %q", a)
	}
	if a == SessionKey("claude-code", "claude-code", &ir.Request{}) {
		t.Fatal("带会话标识的键不应与首句指纹键相撞")
	}
}
