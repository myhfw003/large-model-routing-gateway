package server

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/myhfw003/large-model-routing-gateway/internal/config"
	"github.com/myhfw003/large-model-routing-gateway/internal/protocol/ir"
)

func TestParseIntent(t *testing.T) {
	cases := map[string]string{
		"complex":       "complex",
		"simple\n":      "simple",
		"standard task": "standard",
		"":              "",
		"我不知道":          "",
	}
	for out, want := range cases {
		if got := parseIntent(out); got != want {
			t.Errorf("parseIntent(%q) = %q，期望 %q", out, got, want)
		}
	}
}

// 分类器启用时调用小模型判档并按任务文本缓存；指令过期的执行回合不调模型。
func TestClassifyIntent(t *testing.T) {
	var calls atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"complex"},"finish_reason":"stop"}],
		  "usage":{"prompt_tokens":2,"completion_tokens":1,"total_tokens":3}}`)
	}))
	defer up.Close()

	cfg := testConfig(up.URL)
	cfg.Routing.Complexity.Classifier = config.ClassifierConfig{Enabled: true, Model: "model-a"}
	srv, _, _ := newServer(t, cfg)

	req := &ir.Request{
		Protocol: "chat",
		Model:    "auto",
		Messages: []ir.Message{{Role: ir.RoleUser, Parts: []ir.Part{{Kind: ir.PartText, Text: "请设计一个分布式一致性协议"}}}},
	}
	if hint := srv.classifyIntent(context.Background(), req, cfg); hint != "complex" {
		t.Fatalf("分类器应返回 complex，实际 %q", hint)
	}
	if calls.Load() != 1 {
		t.Fatalf("应调用一次分类器模型，实际 %d", calls.Load())
	}
	// 同一任务文本第二次命中缓存，不再调用模型。
	if hint := srv.classifyIntent(context.Background(), req, cfg); hint != "complex" || calls.Load() != 1 {
		t.Fatalf("第二次应命中缓存: hint=%q calls=%d", hint, calls.Load())
	}

	// 指令过期（后面已经跑了 2 个 assistant 回合）：不调模型，直接 standard。
	stale := &ir.Request{
		Protocol: "chat",
		Model:    "auto",
		Messages: []ir.Message{
			{Role: ir.RoleUser, Parts: []ir.Part{{Kind: ir.PartText, Text: "请设计一个分布式一致性协议"}}},
			{Role: ir.RoleAssistant, Parts: []ir.Part{{Kind: ir.PartToolUse, ToolCallID: "t1", ToolName: "read", Input: []byte(`{}`)}}},
			{Role: ir.RoleUser, Parts: []ir.Part{{Kind: ir.PartToolResult, ToolCallID: "t1", Output: []byte(`"ok"`)}}},
			{Role: ir.RoleAssistant, Parts: []ir.Part{{Kind: ir.PartToolUse, ToolCallID: "t2", ToolName: "write", Input: []byte(`{}`)}}},
			{Role: ir.RoleUser, Parts: []ir.Part{{Kind: ir.PartToolResult, ToolCallID: "t2", Output: []byte(`"ok"`)}}},
		},
	}
	before := calls.Load()
	if hint := srv.classifyIntent(context.Background(), stale, cfg); hint != "standard" {
		t.Fatalf("指令过期应返回 standard，实际 %q", hint)
	}
	if calls.Load() != before {
		t.Errorf("指令过期不应调用分类器模型")
	}
}
