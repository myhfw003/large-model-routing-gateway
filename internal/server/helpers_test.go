package server

import (
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/myhfw003/large-model-routing-gateway/internal/config"
	"github.com/myhfw003/large-model-routing-gateway/internal/protocol/ir"
)

func TestDetectHelperRequest(t *testing.T) {
	req := &ir.Request{
		Protocol: "messages",
		Messages: []ir.Message{{Role: ir.RoleUser, Parts: []ir.Part{{Kind: ir.PartText, Text: "Describe your most recent action in 3-5 words.\nOnly the summary."}}}},
	}
	if got := detectHelperRequest(req); got != "agent_summary" {
		t.Errorf("应识别为 agent_summary，实际 %q", got)
	}
	req.Protocol = "chat"
	if got := detectHelperRequest(req); got != "" {
		t.Errorf("Chat 协议不识别为辅助请求，实际 %q", got)
	}
	plain := &ir.Request{
		Protocol: "messages",
		Messages: []ir.Message{{Role: ir.RoleUser, Parts: []ir.Part{{Kind: ir.PartText, Text: "请解释闭包"}}}},
	}
	if got := detectHelperRequest(plain); got != "" {
		t.Errorf("普通请求不应识别，实际 %q", got)
	}
}

// Claude Code 的 AgentSummary：标注 Kind=agent_summary，不调用意图分类器。
func TestHelperRequestLabeledAndSkipsClassifier(t *testing.T) {
	var calls atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"OK"},"finish_reason":"stop"}],
		  "usage":{"prompt_tokens":20,"completion_tokens":3,"total_tokens":23}}`)
	}))
	defer up.Close()

	cfg := messagesConfig(up.URL)
	cfg.Routing.Complexity.Classifier = config.ClassifierConfig{Enabled: true, Model: "model-a"}
	srv, _, _ := newServer(t, cfg)
	fake := &fakeUsage{}
	srv.usage = fake

	body := `{"model":"auto","max_tokens":64,"messages":[{"role":"user","content":"Describe your most recent action in 3-5 words."}]}`
	rec := postMessages(t, srv.Handler(), body, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d；body=%s", rec.Code, rec.Body.String())
	}
	if calls.Load() != 1 {
		t.Fatalf("辅助请求不应调用分类器模型，上游调用数 = %d", calls.Load())
	}
	recs := fake.snapshot()
	if len(recs) != 1 || recs[0].Kind != "agent_summary" {
		t.Fatalf("决策记录应标注 kind=agent_summary: %+v", recs)
	}
}
