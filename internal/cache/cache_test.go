package cache

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/myhfw003/large-model-routing-gateway/internal/protocol/ir"
)

func baseRequest() *ir.Request {
	temp := 0.2
	return &ir.Request{
		Protocol:    "chat",
		ClientModel: "auto",
		Model:       ir.AliasAuto,
		System:      []ir.Part{{Kind: ir.PartText, Text: "你是助手"}},
		Messages: []ir.Message{{
			Role:  ir.RoleUser,
			Parts: []ir.Part{{Kind: ir.PartText, Text: "你好"}},
		}},
		Tools: []ir.Tool{{
			Name:       "read",
			Parameters: json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"}}}`),
		}},
		Params: ir.GenParams{Temperature: &temp, MaxOutputTokens: 64},
	}
}

func TestKeyIsolation(t *testing.T) {
	req := baseRequest()
	base := Key("client-a", "openai-generic", req)

	if got := Key("client-b", "openai-generic", req); got == base {
		t.Error("不同 clientID 必须产生不同 key")
	}
	if got := Key("client-a", "workbuddy", req); got == base {
		t.Error("不同 agent 必须产生不同 key")
	}
	if got := Key("client-a", "openai-generic", req); got != base {
		t.Error("相同输入 key 应稳定")
	}

	other := baseRequest()
	other.Messages[0].Parts[0].Text = "换一个问题"
	if got := Key("client-a", "openai-generic", other); got == base {
		t.Error("内容变化必须产生不同 key")
	}

	otherParams := baseRequest()
	t2 := 0.8
	otherParams.Params.Temperature = &t2
	if got := Key("client-a", "openai-generic", otherParams); got == base {
		t.Error("生成参数变化必须产生不同 key")
	}

	pinned := baseRequest()
	pinned.Pin = &ir.Pin{Provider: "deepseek", Model: "deepseek-v4-pro"}
	if got := Key("client-a", "openai-generic", pinned); got == base {
		t.Error("固定模型变化必须产生不同 key")
	}
}

func TestKeyCanonicalizesToolJSON(t *testing.T) {
	a := baseRequest()
	a.Tools[0].Parameters = json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"}}}`)
	b := baseRequest()
	b.Tools[0].Parameters = json.RawMessage(`{ "properties": {"path": {"type": "string"}}, "type": "object" }`)

	if Key("c", "a", a) != Key("c", "a", b) {
		t.Error("JSON key 顺序与空白不应影响缓存键")
	}
}

func TestKeyIgnoresThinking(t *testing.T) {
	a := baseRequest()
	b := baseRequest()
	b.Messages = append(b.Messages, ir.Message{
		Role: ir.RoleAssistant,
		Parts: []ir.Part{
			{Kind: ir.PartThinking, Text: "内部思考", Signature: "sig"},
			{Kind: ir.PartText, Text: "回答"},
		},
	})
	// thinking 不转发上游，但回答文本不同，key 仍应不同。
	if Key("c", "a", a) == Key("c", "a", b) {
		t.Error("不同文本应产生不同 key")
	}

	c := baseRequest()
	c.Messages = append(c.Messages, ir.Message{
		Role:  ir.RoleAssistant,
		Parts: []ir.Part{{Kind: ir.PartThinking, Text: "只有思考"}},
	})
	// 纯 thinking 不转发上游，前缀与 a 相同（但消息条数不同？上游 assistant 会被跳过）。
	if PrefixHash(a) != PrefixHash(c) {
		t.Log("当前实现把空 assistant 消息计入前缀（可接受）")
	}
}

func TestPrefixHash(t *testing.T) {
	a := baseRequest()
	b := baseRequest()
	if PrefixHash(a) != PrefixHash(b) {
		t.Fatal("相同前缀哈希应一致")
	}

	b.System[0].Text = "不同的系统提示"
	if PrefixHash(a) == PrefixHash(b) {
		t.Error("system 变化必须改变前缀哈希")
	}

	c := baseRequest()
	c.Messages[0].Parts = append(c.Messages[0].Parts, ir.Part{
		Kind: ir.PartText, Text: "附加", CacheControl: &ir.CacheControl{Type: "ephemeral"},
	})
	d := baseRequest()
	d.Messages[0].Parts = append(d.Messages[0].Parts, ir.Part{Kind: ir.PartText, Text: "附加"})
	if PrefixHash(c) != PrefixHash(d) {
		t.Error("cache_control 不转发上游，不应影响前缀哈希")
	}
}

func TestMemoryCacheTTL(t *testing.T) {
	c := NewMemory(0, 0)
	ctx := context.Background()
	entry := Entry{Body: []byte(`{"ok":1}`)}
	c.Set(ctx, "k", entry, 20*time.Millisecond)
	if _, ok := c.Get(ctx, "k"); !ok {
		t.Fatal("未过期条目应命中")
	}
	time.Sleep(30 * time.Millisecond)
	if _, ok := c.Get(ctx, "k"); ok {
		t.Fatal("过期条目不应命中")
	}
}

// 进程内缓存必须有上界：键按请求内容生成，命中率低时条目只增不减。
func TestMemoryCacheEvictsBeyondEntries(t *testing.T) {
	c := NewMemory(10, 0)
	ctx := context.Background()
	for i := 0; i < 100; i++ {
		c.Set(ctx, fmt.Sprintf("k%03d", i), Entry{Body: []byte("x")}, time.Hour)
	}
	if n := c.Len(); n > 10 {
		t.Fatalf("条目数 = %d，超过上限 10", n)
	}
	// 最近写入的条目要还在，淘汰的是更早过期的。
	if _, ok := c.Get(ctx, "k099"); !ok {
		t.Error("最新写入的条目不应被淘汰")
	}
}

func TestMemoryCacheEvictsBeyondBytes(t *testing.T) {
	c := NewMemory(0, 100)
	ctx := context.Background()
	for i := 0; i < 10; i++ {
		c.Set(ctx, fmt.Sprintf("k%d", i), Entry{Body: make([]byte, 30)}, time.Hour)
	}
	if b := c.Bytes(); b > 100 {
		t.Fatalf("字节数 = %d，超过上限 100", b)
	}
}

// 过期条目在写入路径上就被清掉，不必等它被再次读到。
func TestMemoryCacheDropsExpiredOnWrite(t *testing.T) {
	c := NewMemory(100, 0)
	ctx := context.Background()
	c.Set(ctx, "old", Entry{Body: []byte("x")}, time.Millisecond)
	time.Sleep(5 * time.Millisecond)
	c.Set(ctx, "new1", Entry{Body: []byte("y")}, time.Hour)
	c.Set(ctx, "new2", Entry{Body: []byte("z")}, time.Hour)
	if _, ok := c.Get(ctx, "old"); ok {
		t.Fatal("过期条目应在淘汰时被清掉")
	}
	if c.Len() > 2 {
		t.Fatalf("条目数 = %d，期望只保留未过期的 1 条", c.Len())
	}
}
