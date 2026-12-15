package server

import (
	"encoding/json"
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/myhfw003/large-model-routing-gateway/internal/config"
)

// decisionRecords 读出决策日志里的全部记录。
func decisionRecords(t *testing.T, path string) []map[string]any {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读取决策日志: %v", err)
	}
	var out []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		if line == "" {
			continue
		}
		var rec map[string]any
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("解析决策日志: %v", err)
		}
		out = append(out, rec)
	}
	return out
}

// TestSessionStickyRecorded 验证会话粘性的记账：同一段对话连续两次请求，
// 第二轮记为沿用上一轮的模型；把上一轮的模型停用后再来一次，记为换模型。
func TestSessionStickyRecorded(t *testing.T) {
	up := newCountingUpstream(t, func(model string, w http.ResponseWriter) {
		w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"OK"},"finish_reason":"stop"}],
		  "usage":{"prompt_tokens":8,"completion_tokens":2,"total_tokens":10}}`))
	})
	cfg := testConfig(up.server.URL)
	cfg.Routing.Sticky = config.StickyConfig{Enabled: true, Bonus: 0.02}
	srv, logPath := newServerWithEnv(t, cfg, map[string]string{"GW_KEY": "sk-test", "DS_KEY": "ds-key"})

	// 第一轮：没有粘性目标。
	rec := postChat(t, srv.Handler(), basicBody, "sk-test", nil)
	if rec.Code != 200 {
		t.Fatalf("第一轮状态码 = %d，body=%s", rec.Code, rec.Body.String())
	}
	records := decisionRecords(t, logPath)
	if len(records) != 1 {
		t.Fatalf("决策日志条数 = %d，期望 1", len(records))
	}
	first := records[0]["decision"].(map[string]any)
	firstModel := first["provider"].(string) + "/" + first["model"].(string)
	if first["sticky_model"] != nil {
		t.Errorf("第一轮不应有粘性目标: %v", first["sticky_model"])
	}

	// 第二轮：同一段对话（同样的首条 user 消息），应当沿用上一轮的模型。
	rec = postChat(t, srv.Handler(), basicBody, "sk-test", nil)
	if rec.Code != 200 {
		t.Fatalf("第二轮状态码 = %d，body=%s", rec.Code, rec.Body.String())
	}
	records = decisionRecords(t, logPath)
	if len(records) != 2 {
		t.Fatalf("决策日志条数 = %d，期望 2", len(records))
	}
	second := records[1]["decision"].(map[string]any)
	if second["sticky_model"] != firstModel {
		t.Errorf("第二轮粘性目标 = %v，期望 %s", second["sticky_model"], firstModel)
	}
	if second["sticky"] != true {
		t.Errorf("第二轮应标记为沿用上一轮模型: %v", second)
	}
	if second["switched"] == true {
		t.Errorf("第二轮没有换模型，不应标记 switched: %v", second)
	}

	// 第三轮：把上一轮的模型停用，必须换到另一个模型，并记下换模型的事实。
	disabled := false
	models := make([]config.ModelConfig, len(cfg.Models))
	copy(models, cfg.Models)
	for i := range models {
		if models[i].Ref() == firstModel {
			models[i].Enabled = &disabled
		}
	}
	cfg.Models = models
	srv.cfg.Set(cfg)

	rec = postChat(t, srv.Handler(), basicBody, "sk-test", nil)
	if rec.Code != 200 {
		t.Fatalf("第三轮状态码 = %d，body=%s", rec.Code, rec.Body.String())
	}
	records = decisionRecords(t, logPath)
	third := records[len(records)-1]["decision"].(map[string]any)
	if third["switched"] != true {
		t.Errorf("第三轮应标记为换模型: %v", third)
	}
	if third["switched_from"] != firstModel {
		t.Errorf("第三轮 switched_from = %v，期望 %s", third["switched_from"], firstModel)
	}
}
