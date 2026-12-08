package ir

import (
	"encoding/json"
	"testing"
)

func TestCloneIsIndependent(t *testing.T) {
	temp := 0.2
	orig := &Request{
		RequestID: "req-1",
		Model:     "auto:cheap",
		Pin:       &Pin{Provider: "deepseek", Model: "flash", Source: "header"},
		System:    []Part{{Kind: PartText, Text: "系统提示", CacheControl: &CacheControl{Type: "ephemeral"}}},
		Messages: []Message{
			{Role: RoleUser, Parts: []Part{{Kind: PartText, Text: "你好"}}},
			{Role: RoleAssistant, Parts: []Part{{
				Kind: PartToolUse, ToolCallID: "call_1", ToolName: "read",
				Input: json.RawMessage(`{"path":"a.go"}`),
			}}},
		},
		Tools: []Tool{{
			Name: "read", Parameters: json.RawMessage(`{"type":"object"}`),
			CacheControl: &CacheControl{Type: "ephemeral", TTL: "5m"},
		}},
		Params:   GenParams{Temperature: &temp, TopP: &temp, StopSequences: []string{"STOP"}},
		Absorbed: []string{"thinking.adaptive"},
	}

	clone := orig.Clone()

	// 修改副本的每个层级，原对象都不应受影响。
	clone.Model = "deepseek-v4-pro"
	clone.Pin.Model = "pro"
	clone.System[0].Text = "改过的系统提示"
	clone.System[0].CacheControl.Type = "changed"
	clone.Messages[0].Parts[0].Text = "改过的消息"
	clone.Messages = append(clone.Messages, Message{Role: RoleUser})
	clone.Tools[0].Name = "write"
	clone.Tools[0].CacheControl.TTL = "1h"
	*clone.Params.Temperature = 0.9
	*clone.Params.TopP = 0.8
	clone.Params.StopSequences[0] = "HALT"
	clone.Absorbed[0] = "changed"

	if orig.Model != "auto:cheap" || orig.Pin.Model != "flash" {
		t.Errorf("顶层字段被污染: %s / %s", orig.Model, orig.Pin.Model)
	}
	if orig.System[0].Text != "系统提示" || orig.System[0].CacheControl.Type != "ephemeral" {
		t.Errorf("System 被污染: %+v", orig.System[0])
	}
	if len(orig.Messages) != 2 || orig.Messages[0].Parts[0].Text != "你好" {
		t.Errorf("Messages 被污染: %+v", orig.Messages)
	}
	if orig.Tools[0].Name != "read" || orig.Tools[0].CacheControl.TTL != "5m" {
		t.Errorf("Tools 被污染: %+v", orig.Tools[0])
	}
	if *orig.Params.Temperature != 0.2 || *orig.Params.TopP != 0.2 || orig.Params.StopSequences[0] != "STOP" {
		t.Errorf("Params 被污染: %+v", orig.Params)
	}
	if orig.Absorbed[0] != "thinking.adaptive" {
		t.Errorf("Absorbed 被污染: %v", orig.Absorbed)
	}
}

func TestCloneNil(t *testing.T) {
	var r *Request
	if r.Clone() != nil {
		t.Error("nil 请求的副本应为 nil")
	}
}
