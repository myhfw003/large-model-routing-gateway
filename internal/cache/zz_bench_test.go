package cache

import (
	"strings"
	"testing"

	"github.com/myhfw003/large-model-routing-gateway/internal/protocol/ir"
)

func bigReq() *ir.Request {
	text := strings.Repeat("这是一段用于压测的中文内容，", 2000) // 约 2.8 万字符
	msgs := make([]ir.Message, 0, 40)
	for i := 0; i < 40; i++ {
		msgs = append(msgs, ir.Message{Role: ir.RoleUser, Parts: []ir.Part{{Kind: ir.PartText, Text: text}}})
	}
	return &ir.Request{
		Protocol: "chat", Model: "auto", ClientModel: "auto",
		System:   []ir.Part{{Kind: ir.PartText, Text: text}},
		Messages: msgs,
		Tools:    []ir.Tool{{Name: "read", Description: text, Parameters: []byte(`{"type":"object"}`)}},
	}
}

func BenchmarkKey(b *testing.B) {
	req := bigReq()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		_ = Key("client", "claude-code", req)
	}
}

func BenchmarkPrefixHash(b *testing.B) {
	req := bigReq()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		_ = PrefixHash(req)
	}
}

func BenchmarkTrackerCheck(b *testing.B) {
	req := bigReq()
	tr := NewTracker()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		_ = tr.Check("client", "claude-code", req, false)
	}
}
